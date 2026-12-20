package queue

import (
	"context"
	"errors"
	"testing"
)

func TestMemoryQueueTryEnqueueAndDequeue(t *testing.T) {
	t.Parallel()

	q := NewMemoryQueue(1)

	if !q.TryEnqueue(TaskItem{TaskID: "task-1"}) {
		t.Fatalf("expected enqueue success")
	}
	if q.TryEnqueue(TaskItem{TaskID: "task-2"}) {
		t.Fatalf("expected second enqueue to fail on full queue")
	}

	item, err := q.Dequeue(context.Background())
	if err != nil {
		t.Fatalf("Dequeue() error = %v", err)
	}
	if item.TaskID != "task-1" {
		t.Fatalf("TaskID = %q, want %q", item.TaskID, "task-1")
	}
}

func TestMemoryQueueCloseStopsDequeue(t *testing.T) {
	t.Parallel()

	q := NewMemoryQueue(1)
	q.Close()

	_, err := q.Dequeue(context.Background())
	if !errors.Is(err, ErrQueueClosed) {
		t.Fatalf("expected ErrQueueClosed, got %v", err)
	}
}

func TestRecoverySkipsAlreadyQueuedUntilDequeued(t *testing.T) {
	q := NewMemoryQueue(3)
	item := TaskItem{TaskID: "waiting"}
	if !q.TryEnqueue(item) {
		t.Fatal("initial enqueue failed")
	}
	ok, err := q.TryEnqueueAfter(item, func() (bool, error) {
		t.Fatal("active queue entry must not be claimed")
		return false, nil
	})
	if ok || err != nil || q.Len() != 1 {
		t.Fatalf("duplicate queued: ok=%v err=%v", ok, err)
	}
	if _, err := q.Dequeue(context.Background()); err != nil || !q.TryEnqueue(item) {
		t.Fatal("failed dequeue must not prevent recovery")
	}
}

func TestRecoveryReservesSlotUntilPreparationCompletes(t *testing.T) {
	q := NewMemoryQueue(1)
	preparing := make(chan struct{})
	release := make(chan struct{})
	result := make(chan bool, 1)
	go func() {
		ok, err := q.TryEnqueueAfter(TaskItem{TaskID: "recovery"}, func() (bool, error) {
			close(preparing)
			<-release
			return true, nil
		})
		result <- ok && err == nil
	}()
	<-preparing
	if q.Len() != 0 || q.TryEnqueue(TaskItem{TaskID: "new"}) {
		t.Error("recovery was exposed before preparation, or a submission took its slot")
	}
	close(release)
	if !<-result || q.Len() != 1 {
		t.Fatal("prepared item was not published")
	}
	item, err := q.Dequeue(context.Background())
	if err != nil || item.TaskID != "recovery" {
		t.Fatalf("got %+v, %v", item, err)
	}
}

func TestRecoveryReleasesSlotAfterFailedPreparation(t *testing.T) {
	for _, wantErr := range []error{nil, errors.New("database unavailable")} {
		q := NewMemoryQueue(1)
		ok, err := q.TryEnqueueAfter(TaskItem{}, func() (bool, error) {
			return false, wantErr
		})
		if ok || !errors.Is(err, wantErr) || !q.TryEnqueue(TaskItem{}) {
			t.Fatalf("reservation was not released: ok=%t, err=%v", ok, err)
		}
	}
}

func TestQueueClosedDuringRecovery(t *testing.T) {
	q := NewMemoryQueue(1)
	ok, err := q.TryEnqueueAfter(TaskItem{}, func() (bool, error) {
		q.Close()
		return true, nil
	})
	if ok || err != nil || q.Len() != 0 || q.TryEnqueue(TaskItem{}) {
		t.Fatalf("published to a closed queue: ok=%t, err=%v", ok, err)
	}
}
