package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/parenttask"
	"banana-async-gateway/internal/security"
	"banana-async-gateway/internal/store"
)

func TestManagedAdmissionAndRevocationBeforeCache(t *testing.T) {
	for _, openAI := range []bool{false, true} {
		t.Run(fmt.Sprintf("openai=%v", openAI), func(t *testing.T) {
			var accepted, revoked atomic.Bool
			var registeredHash atomic.Value
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input struct {
					Action   string `json:"action"`
					BodyHash string `json:"body_hash"`
				}
				if r.URL.Path != "/api/internal/parent-task" || r.Header.Get("X-Banana-Signature") == "" || json.NewDecoder(r.Body).Decode(&input) != nil {
					t.Error("invalid control call")
					w.WriteHeader(401)
					return
				}
				state := ""
				version := 1
				switch input.Action {
				case "register":
					registeredHash.Store(input.BodyHash)
					state = "registered"
				case "accept":
					accepted.Store(true)
					w.WriteHeader(502)
					return
				case "status":
					state = "accepted"
				case "resolve":
					if r.Header.Get("Authorization") == "Bearer sk-replaced" {
						version = 2
					} else if revoked.Load() {
						w.WriteHeader(403)
						fmt.Fprint(w, `{"success":false,"code":"grant_denied"}`)
						return
					}
				default:
					t.Error("unexpected action " + input.Action)
				}
				fmt.Fprintf(w, `{"success":true,"data":{"kind":"managed","token_id":42,"version":%d,"state":"%s"}}`, version, state)
			}))
			defer api.Close()
			cfg := config.Config{OwnerHashSecret: "test-only", TaskPayloadEncryptionKey: submitTestKeyBase64, ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("x", 32), NewAPIBaseURL: api.URL}
			repo := &submitRepositoryStub{}
			q := &submitQueueStub{allowEnqueue: true}
			h, err := NewSubmitHandler(cfg, repo, q)
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			if openAI {
				image := ImageSubmitHandler{h}
				image.ServeHTTP(rec, newImageSubmitRequest(t, map[string]any{"model": "sample", "prompt": "example"}, "Bearer sk-initial"))
			} else {
				h.ServeHTTP(rec, newSubmitRequest(t, makeSubmitBody("draw"), "Bearer sk-initial", ""))
			}
			if rec.Code != 202 || !accepted.Load() || q.enqueued.TaskID != repo.createdTask.ID || !parenttask.IsManaged(repo.createdTask) {
				t.Fatalf("admission %d %s", rec.Code, rec.Body.String())
			}
			payload := repo.createdPayload
			auth, err := security.DecryptAuthorization(payload.AuthorizationCrypt, h.encryptionKey)
			if err != nil || auth != parenttask.GrantAuthorization {
				t.Fatal("managed payload retained user credential")
			}
			if fmt.Sprintf("%x", sha256.Sum256(payload.RequestBodyJSON)) != registeredHash.Load() {
				t.Fatal("request hash mismatch")
			}
			task := repo.createdTask
			task.Status = domain.TaskStatusSucceeded
			task.ResultSummary = &domain.ResultSummary{ImageURLs: []string{"https://example.com/private"}}
			query := NewQueryHandler(cfg, &queryRepositoryStub{task: task}, nil, nil)
			call := func(key string, method http.HandlerFunc, path string) int {
				r := httptest.NewRequest("GET", path, nil)
				r.Header.Set("Authorization", "Bearer "+key)
				rec := httptest.NewRecorder()
				method(rec, r)
				return rec.Code
			}
			path := "/v1/tasks/" + task.ID
			if call("sk-initial", query.GetTask, path) != 200 {
				t.Fatal("old key did not warm cache")
			}
			revoked.Store(true)
			for _, tc := range []struct {
				f    http.HandlerFunc
				path string
			}{{query.GetTask, path}, {query.TaskContent, path + "/content"}, {query.ListTasks, "/v1/tasks"}, {query.BatchGetTasks, "/v1/tasks/batch-get"}} {
				if got := call("sk-initial", tc.f, tc.path); got != 401 {
					t.Fatalf("revoked key %s got %d", tc.path, got)
				}
			}
			if call("sk-replaced", query.GetTask, path) != 200 {
				t.Error("new credential lost history")
			}
			api.Close()
			if call("sk-replaced", query.GetTask, path) != 503 {
				t.Error("authority outage did not fail closed")
			}
		})
	}
}

func TestExpiredManagedKeyDeniesContentWithRenewalGuidance(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"success":false,"code":"managed_key_expired","message":"sensitive details"}`)
	}))
	defer api.Close()
	cfg := config.Config{OwnerHashSecret: "test-only", TaskPayloadEncryptionKey: submitTestKeyBase64, ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("x", 32), NewAPIBaseURL: api.URL}
	query := NewQueryHandler(cfg, &queryRepositoryStub{}, nil, nil)
	repo := &submitRepositoryStub{}
	submit, err := NewSubmitHandler(cfg, repo, &submitQueueStub{allowEnqueue: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*http.Request{httptest.NewRequest("GET", "/v1/tasks", nil), newSubmitRequest(t, makeSubmitBody("draw"), "Bearer sk-expired", "")} {
		r.Header.Set("Authorization", "Bearer sk-expired")
		w := httptest.NewRecorder()
		if r.Method == http.MethodGet {
			query.ListTasks(w, r)
		} else {
			submit.ServeHTTP(w, r)
		}
		body := w.Body.String()
		if w.Code != 401 || !strings.Contains(body, "managed_key_expired") || !strings.Contains(body, "续期") || strings.Contains(body, "sensitive details") || repo.createdTask != nil {
			t.Fatalf("invalid expiry response: %d %s", w.Code, body)
		}
	}
}

func TestManagedQueueFullCancelsOriginalGrant(t *testing.T) {
	var cancelled atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Action string `json:"action"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		state := map[string]string{"register": "registered", "accept": "accepted", "cancel": "cancelled"}[input.Action]
		if state == "cancelled" {
			cancelled.Store(true)
		}
		fmt.Fprintf(w, `{"success":true,"data":{"kind":"managed","token_id":42,"version":1,"state":"%s"}}`, state)
	}))
	defer api.Close()
	h := newSubmitHandlerForTest(t, &submitRepositoryStub{}, &submitQueueStub{})
	h.authority = parenttask.New(config.Config{OwnerHashSecret: "test", ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("x", 32), NewAPIBaseURL: api.URL})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newSubmitRequest(t, makeSubmitBody("draw"), "Bearer sk-initial", ""))
	if rec.Code != 503 || !cancelled.Load() {
		t.Fatalf("queue full status %d cancelled %t", rec.Code, cancelled.Load())
	}
	cancelled.Store(false)
	repo := &submitRepositoryStub{markQueuedErr: store.ErrTaskNotFound, cleanupErr: store.ErrTaskNotFound}
	h.repo = repo
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, newSubmitRequest(t, makeSubmitBody("draw"), "Bearer sk-initial", ""))
	if rec.Code != 503 || cancelled.Load() || !strings.Contains(rec.Body.String(), "admission_unknown") || !strings.Contains(rec.Body.String(), repo.createdTask.ID) {
		t.Fatalf("late submitter cancelled a recovered task or lost its ID: %d %s", rec.Code, rec.Body)
	}
	for _, managed := range []bool{true, false} {
		if !managed {
			h.authority = nil
		}
		cancelled.Store(false)
		repo = &submitRepositoryStub{createErr: store.ErrAdmissionUnknown, cleanupErr: store.ErrTaskNotFound}
		h.repo = repo
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, newSubmitRequest(t, makeSubmitBody("draw"), "Bearer sk-initial", ""))
		if rec.Code != 503 || cancelled.Load() || !strings.Contains(rec.Body.String(), "admission_unknown") || !strings.Contains(rec.Body.String(), "/v1/tasks/img_testtask123") {
			t.Fatalf("unconfirmed commit lost original task: managed=%t status=%d body=%s", managed, rec.Code, rec.Body)
		}
		repo.cleanupErr = nil
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, newSubmitRequest(t, makeSubmitBody("draw"), "Bearer sk-initial", ""))
		if rec.Code != 500 || cancelled.Load() != managed || repo.finishFailedID != "img_testtask123" {
			t.Fatalf("confirmed rollback did not clean up original task: managed=%t status=%d cancelled=%t", managed, rec.Code, cancelled.Load())
		}
	}
}
