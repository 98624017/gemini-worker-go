package recovery

import (
	"context"
	"encoding/json"
	"io"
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
	"banana-async-gateway/internal/store"
)

func TestScannerRequeuesRecoverableTasks(t *testing.T) {
	t.Parallel()

	now := time.Unix(1773964800, 0).UTC()
	cases := []struct {
		name string
		task *domain.Task
	}{
		{
			name: "accepted",
			task: &domain.Task{ID: "task-1", Status: domain.TaskStatusAccepted},
		},
		{
			name: "queued",
			task: &domain.Task{ID: "task-2", Status: domain.TaskStatusQueued},
		},
		{
			name: "running without dispatch",
			task: &domain.Task{ID: "task-3", Status: domain.TaskStatusRunning},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repo := &recoveryRepositoryStub{
				items: []store.RecoverableTask{{Task: tc.task, HasPayload: true}},
			}
			queueStub := &recoveryQueueStub{}
			scanner := NewScanner(repo, queueStub, Config{
				Now: func() time.Time {
					return now
				},
			})

			if err := scanner.Run(context.Background()); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if len(queueStub.items) != 1 || queueStub.items[0].TaskID != tc.task.ID {
				t.Fatalf("unexpected queue items = %#v", queueStub.items)
			}
			if len(repo.markQueuedIDs) != 1 || repo.markQueuedIDs[0] != tc.task.ID {
				t.Fatalf("unexpected queued ids = %#v", repo.markQueuedIDs)
			}
		})
	}
}

func TestScannerMarksDispatchedRunningTaskUncertain(t *testing.T) {
	t.Parallel()

	dispatchedAt := time.Unix(1773964810, 0).UTC()
	repo := &recoveryRepositoryStub{
		items: []store.RecoverableTask{{
			Task: &domain.Task{
				ID:                  "task-1",
				Status:              domain.TaskStatusRunning,
				RequestDispatchedAt: &dispatchedAt,
			},
			HasPayload: false, // 载荷已清理也不能将已派发任务判为未受理。
		}},
	}
	scanner := NewScanner(repo, &recoveryQueueStub{}, Config{})

	if err := scanner.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if repo.markUncertainID != "task-1" {
		t.Fatalf("expected uncertain mark, got %#v", repo)
	}
}

func TestScannerSkipsFreshDispatchedRunningTask(t *testing.T) {
	t.Parallel()

	now := time.Unix(1773964800, 0).UTC()
	freshHeartbeat := now.Add(-30 * time.Second)
	dispatchedAt := now.Add(-15 * time.Second)
	repo := &recoveryRepositoryStub{
		items: []store.RecoverableTask{{
			Task: &domain.Task{
				ID:                  "task-1",
				Status:              domain.TaskStatusRunning,
				HeartbeatAt:         &freshHeartbeat,
				RequestDispatchedAt: &dispatchedAt,
			},
			HasPayload: true,
		}},
	}
	queueStub := &recoveryQueueStub{}
	scanner := NewScanner(repo, queueStub, Config{
		StaleThreshold: 5 * time.Minute,
		Now: func() time.Time {
			return now
		},
	})

	if err := scanner.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if repo.markUncertainID != "" {
		t.Fatalf("fresh running task should not be marked uncertain, got %#v", repo)
	}
	if len(repo.markQueuedIDs) != 0 {
		t.Fatalf("fresh running task should not be requeued, got %#v", repo.markQueuedIDs)
	}
	if repo.finishFailedID != "" {
		t.Fatalf("fresh running task should not be failed, got %#v", repo)
	}
	if len(queueStub.items) != 0 {
		t.Fatalf("fresh running task should not be enqueued, got %#v", queueStub.items)
	}
}

func TestScannerMarksMissingPayloadFailed(t *testing.T) {
	t.Parallel()

	repo := &recoveryRepositoryStub{
		items: []store.RecoverableTask{{
			Task:       &domain.Task{ID: "task-1", Status: domain.TaskStatusAccepted},
			HasPayload: false,
		}},
	}
	scanner := NewScanner(repo, &recoveryQueueStub{}, Config{})

	if err := scanner.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if repo.finishFailedID != "task-1" || repo.finishFailedCode != "recovery_payload_missing" {
		t.Fatalf("expected payload missing failure, got %#v", repo)
	}
}

func TestScannerRevisitsRunningJobsAfterStartupGrace(t *testing.T) {
	start := time.Unix(1773966000, 0).UTC()
	now := start
	repo := &recoveryRepositoryStub{items: []store.RecoverableTask{
		{Task: &domain.Task{ID: "never-sent", Status: domain.TaskStatusRunning, HeartbeatAt: &start}, HasPayload: true},
		{Task: &domain.Task{ID: "already-sent", Status: domain.TaskStatusRunning, HeartbeatAt: &start, RequestDispatchedAt: &start}, HasPayload: true},
	}}
	q := &recoveryQueueStub{}
	scanner := NewScanner(repo, q, Config{Now: func() time.Time { return now }})
	if err := scanner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(q.items) != 0 || repo.markUncertainID != "" {
		t.Fatal("fresh heartbeat was ignored")
	}
	now = now.Add(defaultStaleThreshold + time.Second)
	if err := scanner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(q.items) != 1 || q.items[0].TaskID != "never-sent" || repo.markUncertainID != "already-sent" {
		t.Fatalf("unexpected dispatch recovery: queue=%v uncertain=%s", q.items, repo.markUncertainID)
	}
	if !repo.staleBefore.Equal(now.Add(-defaultStaleThreshold)) {
		t.Fatal("periodic scan did not advance the queue recovery boundary")
	}
}

func TestScannerDefersFreshAdmissionAndRecoversDroppedQueueEntry(t *testing.T) {
	now := time.Unix(1773966000, 0).UTC()
	repo := &recoveryRepositoryStub{items: []store.RecoverableTask{
		{Task: &domain.Task{ID: "submitting", Status: domain.TaskStatusAccepted, UpdatedAt: now.Add(-time.Second)}, HasPayload: true},
		{Task: &domain.Task{ID: "lost-after-dequeue", Status: domain.TaskStatusQueued, UpdatedAt: now.Add(time.Second)}, HasPayload: true},
	}}
	q := queue.NewMemoryQueue(4)
	s := NewScanner(repo, q, Config{Now: func() time.Time { return now }})
	if err := s.Run(context.Background()); err != nil || q.Len() != 0 {
		t.Fatalf("startup claimed fresh task: queue=%d err=%v", q.Len(), err)
	}
	now = now.Add(defaultStaleThreshold + 2*time.Second)
	for range 2 {
		if err := s.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if q.Len() != 2 || len(repo.markQueuedIDs) != 2 {
		t.Fatalf("expected one requeue for each idle task: %+v", repo)
	}
}

func TestScannerRechecksOriginalGrantAfterStorageFailure(t *testing.T) {
	for _, scenario := range []string{"database", "proxy403", "registered", "missing-state"} {
		t.Run(scenario, func(t *testing.T) {
			var recovered, cancelled atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					Action string `json:"action"`
				}
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
					return
				}
				if in.Action == "cancel" {
					cancelled.Store(true)
				}
				if !recovered.Load() {
					if scenario == "missing-state" {
						io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":1,"version":1}}`)
						return
					}
					if scenario == "registered" && in.Action == "status" {
						io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":1,"version":1,"state":"registered"}}`)
						return
					}
					if scenario == "proxy403" {
						http.Error(w, "service unavailable", 403)
						return
					}
					w.WriteHeader(503)
					return
				}
				io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":1,"version":1,"state":"accepted"}}`)
			}))
			defer api.Close()
			client := parenttask.New(config.Config{ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("t", 32), NewAPIBaseURL: api.URL})
			repo := &recoveryRepositoryStub{items: []store.RecoverableTask{
				{Task: &domain.Task{ID: "original", OwnerHash: "parent:123", Status: domain.TaskStatusQueued}, HasPayload: true},
			}}
			q := queue.NewMemoryQueue(2)
			s := NewScanner(repo, q, Config{Authority: client})
			if err := s.Run(context.Background()); err != nil || q.Len() != 0 || cancelled.Load() || repo.finishFailedID != "" {
				t.Fatalf("lost original task during outage: err=%v repo=%+v", err, repo)
			}
			recovered.Store(true)
			if err := s.Run(context.Background()); err != nil || q.Len() != 1 || repo.markQueuedIDs[0] != "original" || cancelled.Load() {
				t.Fatalf("original task did not resume: err=%v repo=%+v", err, repo)
			}
		})
	}
}

func TestScannerIgnoresSnapshotClaimedByAnotherWorker(t *testing.T) {
	repo := &recoveryRepositoryStub{lostClaim: true, items: []store.RecoverableTask{
		{Task: &domain.Task{ID: "claimed", Status: domain.TaskStatusQueued}, HasPayload: true},
	}}
	q := &recoveryQueueStub{}
	if err := NewScanner(repo, q, Config{}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(q.items) != 0 || len(repo.markQueuedIDs) != 0 || repo.finishFailedID != "" {
		t.Fatal("stale snapshot changed a claimed job")
	}
}

func TestScannerDefersAcceptedTasksWhileQueueIsFull(t *testing.T) {
	ctx := context.Background()
	q := queue.NewMemoryQueue(1)
	if !q.TryEnqueue(queue.TaskItem{TaskID: "occupant"}) {
		t.Fatal("could not fill queue")
	}
	dispatchedAt := time.Unix(1773964800, 0).UTC()
	repo := &recoveryRepositoryStub{items: []store.RecoverableTask{
		{Task: &domain.Task{ID: "waiting", Status: domain.TaskStatusQueued}, HasPayload: true},
		{Task: &domain.Task{ID: "already-sent", Status: domain.TaskStatusRunning, RequestDispatchedAt: &dispatchedAt}},
	}}
	scanner := NewScanner(repo, q, Config{})
	if err := scanner.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if repo.finishFailedID != "" || len(repo.markQueuedIDs) != 0 || repo.markUncertainID != "already-sent" {
		t.Fatalf("full queue changed admitted task or blocked reconciliation: %+v", repo)
	}
	if _, err := q.Dequeue(ctx); err != nil {
		t.Fatal(err)
	}
	if err := scanner.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if q.Len() != 1 || len(repo.markQueuedIDs) != 1 || repo.markQueuedIDs[0] != "waiting" {
		t.Fatalf("missing deferred job: %+v", repo)
	}
}

func TestScannerDefersUnavailableManagedGrantWithoutBlockingOrdinary(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer api.Close()
	client := parenttask.New(config.Config{ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("t", 32), NewAPIBaseURL: api.URL})
	for _, authority := range []*parenttask.Client{client, nil} {
		repo := &recoveryRepositoryStub{items: []store.RecoverableTask{
			{Task: &domain.Task{ID: "managed", OwnerHash: "parent:123", Status: domain.TaskStatusQueued}, HasPayload: true},
			{Task: &domain.Task{ID: "normal", Status: domain.TaskStatusQueued}, HasPayload: true},
		}}
		q := &recoveryQueueStub{}
		if err := NewScanner(repo, q, Config{Authority: authority}).Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(q.items) != 1 || q.items[0].TaskID != "normal" || repo.finishFailedID != "" {
			t.Fatal("unavailable managed authorization must not consume or block other work")
		}
	}
}

func TestScannerFillsDeferredSlotsBeyondFirstPage(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer api.Close()
	client := parenttask.New(config.Config{ManagedTasksEnabled: true, NewAPITaskSecret: strings.Repeat("t", 32), NewAPIBaseURL: api.URL})
	for _, authority := range []*parenttask.Client{client, nil} {
		at := time.Unix(1773964800, 0).UTC()
		repo := &recoveryRepositoryStub{items: []store.RecoverableTask{
			{Task: &domain.Task{ID: "a", CreatedAt: at, OwnerHash: "parent:1", Status: domain.TaskStatusQueued}, HasPayload: true},
			{Task: &domain.Task{ID: "b", CreatedAt: at, OwnerHash: "parent:2", Status: domain.TaskStatusQueued}, HasPayload: true},
			{Task: &domain.Task{ID: "c", CreatedAt: at, OwnerHash: "parent:3", Status: domain.TaskStatusQueued}, HasPayload: true},
			{Task: &domain.Task{ID: "d", CreatedAt: at, Status: domain.TaskStatusQueued}, HasPayload: true},
			{Task: &domain.Task{ID: "e", CreatedAt: at, OwnerHash: "parent:1", Status: domain.TaskStatusRunning, RequestDispatchedAt: &at}},
			{Task: &domain.Task{ID: "f", CreatedAt: at, Status: domain.TaskStatusQueued}, HasPayload: true},
		}}
		q := &recoveryQueueStub{}
		s := NewScanner(repo, q, Config{Authority: authority, ScanLimit: 2, Now: func() time.Time { return at.Add(time.Hour) }})
		if err := s.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(q.items) != 1 || q.items[0].TaskID != "d" || repo.markUncertainID != "e" || repo.finishFailedID != "" {
			t.Fatalf("expected ordinary requeue and dispatched reconciliation within budget: %+v, %+v", q, repo)
		}
	}
}

type recoveryRepositoryStub struct {
	staleBefore      time.Time
	lostClaim        bool
	items            []store.RecoverableTask
	markQueuedIDs    []string
	finishFailedID   string
	finishFailedCode string
	markUncertainID  string
}

func (s *recoveryRepositoryStub) FindRecoverableTasks(_ context.Context, staleBefore time.Time, limit int) ([]store.RecoverableTask, error) {
	s.staleBefore = staleBefore
	return s.items[:min(len(s.items), limit)], nil
}

func (s *recoveryRepositoryStub) FindRecoveryWithoutGrant(_ context.Context, _ time.Time, after *domain.Task, limit int) ([]store.RecoverableTask, error) {
	var items []store.RecoverableTask
	for _, item := range s.items {
		task := item.Task
		if task.CreatedAt.Before(after.CreatedAt) || task.CreatedAt.Equal(after.CreatedAt) && task.ID <= after.ID ||
			parenttask.IsManaged(task) && task.RequestDispatchedAt == nil {
			continue
		}
		items = append(items, item)
		if len(items) == limit {
			break
		}
	}
	return items, nil
}

func (s *recoveryRepositoryStub) ClaimRecovery(context.Context, *domain.Task) (bool, error) {
	return !s.lostClaim, nil
}

func (s *recoveryRepositoryStub) RequeueClaimed(_ context.Context, taskID string) error {
	s.markQueuedIDs = append(s.markQueuedIDs, taskID)
	return nil
}

func (s *recoveryRepositoryStub) FinishFailed(_ context.Context, taskID, _, errorCode, _ string) error {
	s.finishFailedID = taskID
	s.finishFailedCode = errorCode
	return nil
}

func (s *recoveryRepositoryStub) MarkUncertain(_ context.Context, taskID, _, _, _ string) error {
	s.markUncertainID = taskID
	return nil
}

type recoveryQueueStub struct {
	items []queue.TaskItem
}

func (s *recoveryQueueStub) TryEnqueueAfter(item queue.TaskItem, prepare func() (bool, error)) (bool, error) {
	if ready, err := prepare(); err != nil || !ready {
		return false, err
	}
	s.items = append(s.items, item)
	return true, nil
}
