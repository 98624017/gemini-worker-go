package app

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/parenttask"
)

const forcedUncertainMessage = "gateway shutdown grace period elapsed before task completion"

type shutdownWorkers interface {
	CloseQueue()
	Shutdown(ctx context.Context) error
}

type shutdownRepository interface {
	MarkDispatchedRunningUncertain(ctx context.Context, errorCode, errorMessage string) ([]string, error)
}

type DrainingSubmitHandler struct {
	next              http.Handler
	retryAfterSeconds int
	draining          atomic.Bool
}

func NewDrainingSubmitHandler(next http.Handler, retryAfterSeconds int) *DrainingSubmitHandler {
	return &DrainingSubmitHandler{
		next:              next,
		retryAfterSeconds: retryAfterSeconds,
	}
}

func (h *DrainingSubmitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.draining.Load() {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", strconv.Itoa(h.retryAfterSeconds))
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{
				"code":    "service_draining",
				"message": "service is draining",
			},
		})
		return
	}
	h.next.ServeHTTP(w, r)
}

func (h *DrainingSubmitHandler) StartDraining() {
	h.draining.Store(true)
}

func runShutdown(
	ctx context.Context,
	logger *log.Logger,
	workers shutdownWorkers,
	repo shutdownRepository,
	authority *parenttask.Client,
	shutdownServer func(context.Context) error,
) error {
	if workers != nil {
		workers.CloseQueue()
		if err := workers.Shutdown(ctx); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				return err
			}
			if repo != nil {
				if err := forceUncertain(repo, authority, logger); err != nil {
					return err
				}
			}
		}
	}

	if shutdownServer == nil {
		return nil
	}

	serverCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		serverCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	if err := shutdownServer(serverCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func forceUncertain(repo shutdownRepository, authority *parenttask.Client, logger *log.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if logger != nil {
		logger.Printf("event=shutdown_force_uncertain")
	}
	ids, err := repo.MarkDispatchedRunningUncertain(ctx, "gateway_shutdown_uncertain", forcedUncertainMessage)
	if err != nil {
		return err
	}
	// 宽限期已过，所有回执共享剩余时间，避免一条慢请求挡住其他任务。
	var reports sync.WaitGroup
	for _, id := range ids {
		reports.Go(func() {
			if err := authority.Report(ctx, id, domain.TaskStatusUncertain, ""); err != nil && logger != nil {
				logger.Printf("event=managed_task_report_unavailable task_id=%s", id)
			}
		})
	}
	reports.Wait()
	return nil
}
