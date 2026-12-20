package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/parenttask"
	"banana-async-gateway/internal/queue"
	"banana-async-gateway/internal/security"
	"banana-async-gateway/internal/store"
	"banana-async-gateway/internal/validation"
)

const defaultPayloadTTL = 6 * time.Hour

type submitRepository interface {
	CreateAcceptedTask(ctx context.Context, task *domain.Task, payload *domain.TaskPayload) error
	MarkQueued(ctx context.Context, taskID string) error
	FailSubmission(ctx context.Context, taskID, errorCode, errorMessage string) error
}

type submitQueueItem = queue.TaskItem

type submitQueue interface {
	TryEnqueue(item submitQueueItem) bool
}

type SubmitHandler struct {
	repo              submitRepository
	queue             submitQueue
	ownerHashSecret   string
	authority         *parenttask.Client
	encryptionKey     []byte
	retryAfterSeconds int
	payloadTTL        time.Duration
	now               func() time.Time
	newTaskID         func(time.Time) string
}

func NewSubmitHandler(cfg config.Config, repo submitRepository, taskQueue submitQueue) (*SubmitHandler, error) {
	encryptionKey, err := security.ParseEncryptionKey(cfg.TaskPayloadEncryptionKey)
	if err != nil {
		return nil, err
	}

	return &SubmitHandler{
		repo:              repo,
		queue:             taskQueue,
		ownerHashSecret:   cfg.OwnerHashSecret,
		authority:         parenttask.New(cfg),
		encryptionKey:     encryptionKey,
		retryAfterSeconds: cfg.TaskPollRetryAfterSec,
		payloadTTL:        defaultPayloadTTL,
		now:               time.Now,
		newTaskID:         newTaskID,
	}, nil
}

func (h *SubmitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	model := extractModelFromGenerateContentPath(r.URL.Path)
	validated, err := validation.ValidateGenerateContentRequest(r, model)
	if err != nil {
		h.writeValidationError(w, err)
		return
	}

	h.enqueue(w, r, validated.AuthorizationHeader, validated.Model, validated.RequestBodyJSON, domain.RequestProtocolGeminiGenerateContent)
}

func writeTaskAuthorizationError(w http.ResponseWriter, err error) {
	if errors.Is(err, parenttask.ErrKeyExpired) {
		w.Header().Set("Cache-Control", "private, no-store")
		writeError(w, http.StatusUnauthorized, parenttask.KeyExpiredCode, parenttask.ErrKeyExpired.Error())
		return
	}
	if errors.Is(err, parenttask.ErrDenied) {
		writeError(w, http.StatusUnauthorized, "auth_failed", "task authorization denied")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "authorization_unavailable", "task authorization unavailable")
}

func (h *SubmitHandler) enqueue(w http.ResponseWriter, r *http.Request, auth, model string, body []byte, protocol domain.RequestProtocol) {
	ownerHash, err := security.DeriveOwnerHash(h.ownerHashSecret, auth)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "missing_api_key", err.Error())
		return
	}
	now := h.now().UTC()
	taskID := h.newTaskID(now)
	task := &domain.Task{ID: taskID, Status: domain.TaskStatusAccepted, Model: model, RequestProtocol: protocol, OwnerHash: ownerHash,
		RequestPath: r.URL.Path, RequestQuery: r.URL.RawQuery}
	payload := &domain.TaskPayload{TaskID: taskID, RequestBodyJSON: body, ForwardHeaders: extractForwardHeaders(r.Header), ExpiresAt: now.Add(h.payloadTTL)}

	if h.authority != nil {
		task.OwnerHash, err = h.authority.Register(r.Context(), auth, task, payload)
		if err != nil {
			writeTaskAuthorizationError(w, err)
			return
		}
	}
	cancelGrant := true
	if parenttask.IsManaged(task) {
		auth = parenttask.GrantAuthorization
		defer func() {
			if cancelGrant {
				if err := h.authority.Cancel(r.Context(), taskID); err != nil {
					log.Printf("event=grant_cancellation_pending task_id=%s", taskID)
				}
			}
		}()
	}
	payload.AuthorizationCrypt, err = security.EncryptAuthorization(auth, h.encryptionKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "unknown_error", "cannot protect task authorization")
		return
	}
	if err := h.repo.CreateAcceptedTask(r.Context(), task, payload); err != nil {
		if errors.Is(err, store.ErrAdmissionUnknown) {
			cancelGrant = h.failBeforeDispatch(w, r.Context(), taskID, "persist_failed", "cannot confirm task admission")
			if !cancelGrant {
				return
			}
		}
		writeError(w, http.StatusInternalServerError, "persist_failed", "cannot persist accepted task")
		return
	}
	// 任务已持久化。只有确认本次清理生效，才可撤销可能被恢复器接手的授权。
	cancelGrant = false
	if parenttask.IsManaged(task) {
		if err := h.authority.Accept(r.Context(), taskID); err != nil {
			cancelGrant = h.failBeforeDispatch(w, r.Context(), taskID, "authorization_unavailable", "task was not queued")
			if cancelGrant {
				writeTaskAuthorizationError(w, err)
			}
			return
		}
	}
	if err := h.repo.MarkQueued(r.Context(), taskID); err != nil {
		cancelGrant = h.failBeforeDispatch(w, r.Context(), taskID, "persist_failed", "cannot mark task queued")
		if cancelGrant {
			writeError(w, http.StatusInternalServerError, "persist_failed", "cannot mark task queued")
		}
		return
	}
	if !h.queue.TryEnqueue(submitQueueItem{TaskID: taskID}) {
		cancelGrant = h.failBeforeDispatch(w, r.Context(), taskID, "queue_full", "local task queue is full")
		if cancelGrant {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", h.retryAfterSeconds))
			writeError(w, http.StatusServiceUnavailable, "queue_full", "local task queue is full")
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id":          taskID,
		"object":      "image.task",
		"model":       model,
		"created_at":  now.Unix(),
		"status":      string(domain.TaskStatusAccepted),
		"polling_url": "/v1/tasks/" + taskID,
		"content_url": "/v1/tasks/" + taskID + "/content",
	})
}

func (h *SubmitHandler) failBeforeDispatch(w http.ResponseWriter, ctx context.Context, id, code, message string) bool {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := h.repo.FailSubmission(cleanup, id, code, message)
	if err == nil {
		return true
	}
	if !errors.Is(err, store.ErrTaskNotFound) {
		log.Printf("event=failed_task_cleanup_pending task_id=%s code=%s err=%v", id, code, err)
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"id": id, "polling_url": "/v1/tasks/" + id,
		"error": map[string]string{"code": "admission_unknown", "message": "check the original task before resubmitting"},
	})
	return false
}

func (h *SubmitHandler) writeValidationError(w http.ResponseWriter, err error) {
	var requestErr *validation.RequestError
	if !errors.As(err, &requestErr) {
		writeError(w, http.StatusInternalServerError, "unknown_error", err.Error())
		return
	}

	code := requestErr.Code
	if requestErr.StatusCode == http.StatusUnauthorized {
		code = "missing_api_key"
	}
	if requestErr.StatusCode == http.StatusRequestEntityTooLarge {
		code = "request_too_large"
	}
	writeError(w, requestErr.StatusCode, code, requestErr.Message)
}

func extractForwardHeaders(header http.Header) map[string]string {
	result := map[string]string{}
	for _, key := range []string{
		"Content-Type",
		"Accept",
		"X-Request-ID",
		"X-Forwarded-For",
		"X-Real-IP",
		"X-Forwarded-Proto",
		"Forwarded",
	} {
		if value := strings.TrimSpace(strings.Join(header.Values(key), ", ")); value != "" {
			result[key] = value
		}
	}
	return result
}

func newTaskID(now time.Time) string {
	var buf [10]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("img_%d", now.UnixNano())
	}
	encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf[:])
	return "img_" + strings.ToLower(encoded)
}
