package app

import (
	"bytes"
	"context"
	"encoding/json"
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
	"banana-async-gateway/internal/parenttask"
)

func TestDrainingSubmitHandlerRejectsNewSubmissions(t *testing.T) {
	t.Parallel()

	handler := NewDrainingSubmitHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}), 3)
	handler.StartDraining()

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3-pro-image-preview:generateContent", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if rec.Header().Get("Retry-After") != "3" {
		t.Fatalf("Retry-After = %q, want %q", rec.Header().Get("Retry-After"), "3")
	}
}

func TestRunShutdownForcesUncertainWhenGracePeriodExpires(t *testing.T) {
	t.Parallel()

	workers := &lifecycleWorkersStub{}
	repo := &lifecycleRepositoryStub{ids: []string{"img_first", "img_second"}}
	server := &lifecycleServerStub{}
	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	var first, second atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path != "/api/internal/parent-task" || r.Header.Get("X-Banana-Signature") == "" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("X-Banana-Task-ID") != body["task_id"] ||
			len(body) != 4 || body["action"] != "result" || body["result"] != "uncertain" || body["failure_reason"] != "transport_unknown" {
			t.Error("unexpected shutdown report")
		}
		switch body["task_id"] {
		case "img_first":
			first.Add(1)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case "img_second":
			second.Add(1)
			io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":2,"version":1,"state":"uncertain"}}`)
		default:
			t.Error("reported a task outside the forced set")
		}
	}))
	defer api.Close()
	authority := parenttask.New(config.Config{ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("x", 32), NewAPIBaseURL: api.URL})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()

	if err := runShutdown(ctx, logger, workers, repo, authority, server.Shutdown); err != nil {
		t.Fatalf("runShutdown() error = %v", err)
	}
	if !workers.closeQueueCalled {
		t.Fatalf("expected queue to be closed")
	}
	if repo.forceCode != "gateway_shutdown_uncertain" {
		t.Fatalf("force code = %q, want %q", repo.forceCode, "gateway_shutdown_uncertain")
	}
	if !server.shutdownCalled {
		t.Fatalf("expected server shutdown")
	}
	if first.Load() != 2 || second.Load() != 1 ||
		!strings.Contains(logs.String(), "managed_task_report_unavailable task_id=img_first") ||
		strings.Contains(logs.String(), "managed_task_report_unavailable task_id=img_second") {
		t.Fatalf("unexpected reports: first=%d second=%d logs=%s", first.Load(), second.Load(), logs.String())
	}
}

func TestFailedShutdownWriteSkipsReport(t *testing.T) {
	writeErr := errors.New("failed to commit shutdown")
	repo := &lifecycleRepositoryStub{ids: []string{"img_partial"}, err: writeErr}
	var logs bytes.Buffer
	if err := forceUncertain(repo, nil, log.New(&logs, "", 0)); !errors.Is(err, writeErr) || strings.Contains(logs.String(), "img_partial") {
		t.Fatalf("reported an unconfirmed transition: err=%v logs=%s", err, logs.String())
	}
}

func TestShutdownDrainsBothSubmitGatesBeforeRecoveryStops(t *testing.T) {
	t.Parallel()

	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	bg, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &App{
		bgCtx: bg, bgCancel: cancel, server: &http.Server{},
		submitGate: NewDrainingSubmitHandler(next, 3),
		imageGate:  NewDrainingSubmitHandler(next, 3),
	}
	a.recoveryWG.Add(1)
	done := make(chan error, 1)
	go func() { done <- a.Shutdown(context.Background()) }()
	<-bg.Done()
	for _, gate := range []*DrainingSubmitHandler{a.submitGate, a.imageGate} {
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "3" || !strings.Contains(rec.Body.String(), "service_draining") {
			t.Errorf("submission during recovery shutdown: status=%d headers=%v body=%s", rec.Code, rec.Header(), rec.Body)
		}
	}
	a.recoveryWG.Done()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type interruptedRecovery struct {
	started  chan struct{}
	watching chan struct{}
}

func (s *interruptedRecovery) Run(ctx context.Context) error {
	close(s.started)
	<-ctx.Done()
	return ctx.Err()
}

func (s *interruptedRecovery) Watch(context.Context) {
	close(s.watching)
}

func TestShutdownInterruptsStartupScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recovery := &interruptedRecovery{started: make(chan struct{}), watching: make(chan struct{})}
	a := &App{bgCtx: ctx, bgCancel: cancel, server: &http.Server{}, recovery: recovery}
	served := make(chan error, 1)
	go func() { served <- a.ListenAndServe() }()
	<-recovery.started
	if err := a.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != http.ErrServerClosed {
		t.Fatalf("interrupted startup returned %v", err)
	}
	select {
	case <-recovery.watching:
		t.Fatal("started a background scanner after shutdown")
	default:
	}
}

type lifecycleWorkersStub struct {
	closeQueueCalled bool
}

func (s *lifecycleWorkersStub) CloseQueue() {
	s.closeQueueCalled = true
}

func (s *lifecycleWorkersStub) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

type lifecycleRepositoryStub struct {
	forceCode string
	ids       []string
	err       error
}

func (s *lifecycleRepositoryStub) MarkDispatchedRunningUncertain(ctx context.Context, code, _ string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.forceCode = code
	return s.ids, s.err
}

type lifecycleServerStub struct {
	shutdownCalled bool
}

func (s *lifecycleServerStub) Shutdown(context.Context) error {
	s.shutdownCalled = true
	return nil
}
