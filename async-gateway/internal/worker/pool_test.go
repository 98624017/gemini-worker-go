package worker

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/parenttask"
	"banana-async-gateway/internal/queue"
)

func TestPoolProcessOneMarksRunningAndFinishesSucceeded(t *testing.T) {
	t.Parallel()

	repo := &workerRepositoryStub{
		task: &domain.Task{
			ID:           "task-1",
			Model:        "gemini-3-pro-image-preview",
			RequestPath:  "/v1beta/models/gemini-3-pro-image-preview:generateContent",
			RequestQuery: "output=url",
		},
		payload: &domain.TaskPayload{
			TaskID:          "task-1",
			RequestBodyJSON: []byte(`{"contents":[]}`),
		},
	}
	forwarder := &forwarderStub{
		outcome: ForwardOutcome{
			Summary: &domain.ResultSummary{ImageURLs: []string{"https://example.com/final.png"}},
		},
	}

	pool := &Pool{
		repo:              repo,
		forwarder:         forwarder,
		workerID:          "worker-1",
		heartbeatInterval: time.Hour,
	}

	if err := pool.processTask(context.Background(), queue.TaskItem{TaskID: "task-1"}); err != nil {
		t.Fatalf("processTask() error = %v", err)
	}
	if repo.markRunningID != "task-1" || repo.finishSucceededID != "task-1" {
		t.Fatalf("unexpected repository calls: %#v", repo)
	}
}

func TestPoolProcessOneMarksUncertainWhenForwarderReturnsTransportUncertain(t *testing.T) {
	t.Parallel()

	repo := &workerRepositoryStub{
		task: &domain.Task{
			ID:           "task-1",
			Model:        "gemini-3-pro-image-preview",
			RequestPath:  "/v1beta/models/gemini-3-pro-image-preview:generateContent",
			RequestQuery: "output=url",
		},
		payload: &domain.TaskPayload{
			TaskID:          "task-1",
			RequestBodyJSON: []byte(`{"contents":[]}`),
		},
	}
	forwarder := &forwarderStub{
		outcome: ForwardOutcome{
			ErrorCode:          "upstream_transport_uncertain",
			ErrorMessage:       "connection dropped",
			TransportUncertain: true,
		},
	}

	pool := &Pool{
		repo:              repo,
		forwarder:         forwarder,
		workerID:          "worker-1",
		heartbeatInterval: time.Hour,
	}

	if err := pool.processTask(context.Background(), queue.TaskItem{TaskID: "task-1"}); err != nil {
		t.Fatalf("processTask() error = %v", err)
	}
	if repo.markUncertainID != "task-1" {
		t.Fatalf("expected uncertain mark, got %#v", repo)
	}
}

func TestManagedLocalPayloadFailureReleasesOnlyOwnedGrant(t *testing.T) {
	for _, loseOwnership := range []bool{false, true} {
		repo := &workerRepositoryStub{task: &domain.Task{ID: "img_sample", OwnerHash: "parent:example"}, payload: &domain.TaskPayload{}}
		if loseOwnership {
			repo.finishErr = errors.New("lost ownership")
		}
		var calls atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil || repo.finishFailedID != repo.task.ID || r.URL.Path != "/api/internal/parent-task" || r.Header.Get("X-Banana-Task-ID") != repo.task.ID {
				t.Error("control operation before local failure was confirmed")
			}
			switch calls.Add(1) {
			case 1:
				if !strings.Contains(string(body), `"action":"cancel"`) {
					t.Errorf("expected cancellation, got %s", body)
				}
				io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":2,"version":1,"state":"cancelled"}}`)
			case 2:
				if !strings.Contains(string(body), `"result":"failed"`) {
					t.Errorf("expected terminal report, got %s", body)
				}
				io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":2,"version":1,"state":"failed"}}`)
			}
		}))
		cfg := config.Config{NewAPIBaseURL: api.URL, ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("x", 32), TaskPayloadEncryptionKey: forwarderTestKeyBase64}
		f, err := NewForwarder(cfg)
		if err != nil {
			api.Close()
			t.Fatal(err)
		}
		p := &Pool{repo: repo, forwarder: f, authority: parenttask.New(cfg), logger: log.New(io.Discard, "", 0)}
		err = p.processTask(context.Background(), queue.TaskItem{TaskID: repo.task.ID})
		api.Close()
		if repo.markRequestDispatchedID != "" || err != repo.finishErr || (loseOwnership && calls.Load() != 0) || (!loseOwnership && calls.Load() != 2) {
			t.Fatalf("unexpected grant cleanup after decrypt failure: lost=%t calls=%d err=%v", loseOwnership, calls.Load(), err)
		}
	}
}

func TestManagedResultSyncOnlyRetriesRedactedMetadata(t *testing.T) {
	repo := &workerRepositoryStub{task: &domain.Task{ID: "img_sample", OwnerHash: "parent:example"}, payload: &domain.TaskPayload{}}
	var reports atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || repo.finishFailedID != "img_sample" {
			t.Error("reported before durable terminal result")
		}
		if strings.Contains(string(body), "private") || !strings.Contains(string(body), "upstream_error") || r.Header.Get("Authorization") != "" {
			t.Fatal("report should only contain approved metadata")
		}
		if reports.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":2,"version":1,"state":"failed"}}`)
	}))
	defer api.Close()
	f := &forwarderStub{outcome: ForwardOutcome{ErrorCode: "private_code", ErrorMessage: "private_message"}}
	p := &Pool{repo: repo, forwarder: f, authority: parenttask.New(config.Config{ManagedTasksEnabled: true, NewAPIBaseURL: api.URL, NewAPITaskSecret: strings.Repeat("x", 32)})}
	if err := p.processTask(context.Background(), queue.TaskItem{TaskID: "img_sample"}); err != nil {
		t.Fatal(err)
	}
	if reports.Load() != 2 || f.calls != 1 {
		t.Fatalf("reports=%d forwards=%d", reports.Load(), f.calls)
	}
}

type workerRepositoryStub struct {
	task                    *domain.Task
	payload                 *domain.TaskPayload
	markRunningID           string
	finishSucceededID       string
	finishFailedID          string
	finishErr               error
	markUncertainID         string
	markRequestDispatchedID string
}

func (s *workerRepositoryStub) GetTaskByID(context.Context, string) (*domain.Task, error) {
	return s.task, nil
}

func (s *workerRepositoryStub) GetTaskPayload(context.Context, string) (*domain.TaskPayload, error) {
	return s.payload, nil
}

func (s *workerRepositoryStub) MarkRunning(_ context.Context, taskID, _ string, _ time.Time) error {
	s.markRunningID = taskID
	return nil
}

func (s *workerRepositoryStub) UpdateHeartbeat(context.Context, string, string, time.Time) error {
	return nil
}

func (s *workerRepositoryStub) MarkRequestDispatched(_ context.Context, taskID, _ string, _ time.Time) error {
	s.markRequestDispatchedID = taskID
	return nil
}

func (s *workerRepositoryStub) FinishSucceeded(_ context.Context, taskID, _ string, _ *domain.ResultSummary) error {
	s.finishSucceededID = taskID
	return nil
}

func (s *workerRepositoryStub) FinishFailed(_ context.Context, taskID, _, _, _ string) error {
	s.finishFailedID = taskID
	return s.finishErr
}

func (s *workerRepositoryStub) MarkUncertain(_ context.Context, taskID, _, _, _ string) error {
	s.markUncertainID = taskID
	return nil
}

type forwarderStub struct {
	calls   int
	outcome ForwardOutcome
	err     error
}

func (s *forwarderStub) Forward(ctx context.Context, task *domain.Task, payload *domain.TaskPayload, onDispatched func(context.Context) error) (ForwardOutcome, error) {
	s.calls++
	if onDispatched != nil {
		if err := onDispatched(ctx); err != nil {
			return ForwardOutcome{}, err
		}
	}
	return s.outcome, s.err
}
