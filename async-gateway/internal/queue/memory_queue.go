package queue

import (
	"context"
	"errors"
	"sync"
)

var ErrQueueClosed = errors.New("memory queue is closed")

type TaskItem struct {
	TaskID string
}

type MemoryQueue struct {
	items     chan TaskItem
	closed    chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
	reserved  int
	pending   map[string]struct{}
}

func NewMemoryQueue(capacity int) *MemoryQueue {
	if capacity <= 0 {
		capacity = 1
	}
	return &MemoryQueue{
		items:   make(chan TaskItem, capacity),
		closed:  make(chan struct{}),
		pending: make(map[string]struct{}, capacity),
	}
}

func (q *MemoryQueue) TryEnqueue(item TaskItem) bool {
	ok, _ := q.TryEnqueueAfter(item, nil)
	return ok
}

// 先预留队列位置，再持久化恢复状态。准备期间不持锁，也不让 worker 提前取走任务。
func (q *MemoryQueue) TryEnqueueAfter(item TaskItem, prepare func() (bool, error)) (bool, error) {
	q.mu.Lock()
	select {
	case <-q.closed:
		q.mu.Unlock()
		return false, nil
	default:
	}
	if _, exists := q.pending[item.TaskID]; exists || len(q.items)+q.reserved >= cap(q.items) {
		q.mu.Unlock()
		return false, nil
	}
	q.reserved++
	q.pending[item.TaskID] = struct{}{}
	q.mu.Unlock()

	ready := true
	var err error
	if prepare != nil {
		ready, err = prepare()
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	q.reserved--
	if err != nil || !ready {
		delete(q.pending, item.TaskID)
		return false, err
	}
	select {
	case <-q.closed:
		delete(q.pending, item.TaskID)
		return false, nil
	default:
		q.items <- item
		return true, nil
	}
}

func (q *MemoryQueue) Dequeue(ctx context.Context) (TaskItem, error) {
	select {
	case <-ctx.Done():
		return TaskItem{}, ctx.Err()
	case item, ok := <-q.items:
		if !ok {
			return TaskItem{}, ErrQueueClosed
		}
		q.mu.Lock()
		delete(q.pending, item.TaskID)
		q.mu.Unlock()
		return item, nil
	}
}

func (q *MemoryQueue) Len() int {
	return len(q.items)
}

func (q *MemoryQueue) Close() {
	q.closeOnce.Do(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		close(q.closed)
		close(q.items)
	})
}
