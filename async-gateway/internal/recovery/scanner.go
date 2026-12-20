package recovery

import (
	"context"
	"errors"
	"io"
	"log"
	"time"

	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/parenttask"
	"banana-async-gateway/internal/queue"
	"banana-async-gateway/internal/store"
)

const (
	defaultStaleThreshold = 5 * time.Minute
	defaultScanLimit      = 1000
	recoveryInterval      = time.Minute

	recoveryPayloadMissingMessage = "recovery scan could not replay task because task payload is missing"
	recoveryUncertainMessage      = "connection to newapi broke after request dispatch; task result may be uncertain"
)

type Config struct {
	Authority      *parenttask.Client
	StaleThreshold time.Duration
	ScanLimit      int
	Now            func() time.Time
	Logger         *log.Logger
}

type repository interface {
	FindRecoverableTasks(ctx context.Context, staleBefore time.Time, limit int) ([]store.RecoverableTask, error)
	FindRecoveryWithoutGrant(ctx context.Context, staleBefore time.Time, after *domain.Task, limit int) ([]store.RecoverableTask, error)
	ClaimRecovery(context.Context, *domain.Task) (bool, error)
	RequeueClaimed(ctx context.Context, taskID string) error
	FinishFailed(ctx context.Context, taskID, workerID, errorCode, errorMessage string) error
	MarkUncertain(ctx context.Context, taskID, workerID, errorCode, errorMessage string) error
}

type taskQueue interface {
	TryEnqueueAfter(item queue.TaskItem, prepare func() (bool, error)) (bool, error)
}

type Scanner struct {
	authority      *parenttask.Client
	repo           repository
	queue          taskQueue
	staleThreshold time.Duration
	scanLimit      int
	now            func() time.Time
	logger         *log.Logger
}

func NewScanner(repo repository, taskQueue taskQueue, cfg Config) *Scanner {
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}

	now := nowOrDefault(cfg.Now)
	return &Scanner{
		authority:      cfg.Authority,
		repo:           repo,
		queue:          taskQueue,
		staleThreshold: durationOrDefault(cfg.StaleThreshold, defaultStaleThreshold),
		scanLimit:      intOrDefault(cfg.ScanLimit, defaultScanLimit),
		now:            now,
		logger:         logger,
	}
}

func (s *Scanner) Run(ctx context.Context) error {
	staleBefore := s.now().UTC().Add(-s.staleThreshold)
	items, err := s.repo.FindRecoverableTasks(ctx, staleBefore, s.scanLimit)
	if err != nil {
		return err
	}

	deferred, err := s.recoverPage(ctx, items)
	if err != nil || deferred == 0 || len(items) < s.scanLimit {
		return err
	}
	// 仅补足首批暂缓的名额，不让暂时无法核权的积压挡住其他任务。
	items, err = s.repo.FindRecoveryWithoutGrant(ctx, staleBefore, items[len(items)-1].Task, deferred)
	if err != nil {
		return err
	}
	_, err = s.recoverPage(ctx, items)
	return err
}

func (s *Scanner) recoverPage(ctx context.Context, items []store.RecoverableTask) (int, error) {
	deferred := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if deferred > 0 && item.Task != nil && parenttask.IsManaged(item.Task) && item.Task.RequestDispatchedAt == nil {
			deferred++
			continue
		}
		if err := s.handleTask(ctx, item); err != nil {
			if errors.Is(err, store.ErrTaskNotFound) {
				continue // 恢复执行权已转移。
			}
			if errors.Is(err, parenttask.ErrUnavailable) {
				// 服务中断不能导致普通任务无法恢复，也不能降级受管单的授权。
				s.logger.Printf("event=recovery_waiting_for_authority task_id=%s", item.Task.ID)
				deferred++
				continue
			}
			return 0, err
		}
	}
	return deferred, nil
}

func (s *Scanner) Watch(ctx context.Context) {
	ticker := time.NewTicker(recoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Run(ctx); err != nil && ctx.Err() == nil {
				s.logger.Printf("event=recovery_scan_failed err=%v", err)
			}
		}
	}
}

func (s *Scanner) handleTask(ctx context.Context, item store.RecoverableTask) error {
	if item.Task == nil {
		return nil
	}
	if !s.isStale(item.Task) {
		return nil
	}
	if parenttask.IsManaged(item.Task) && s.authority == nil && item.Task.RequestDispatchedAt == nil {
		return parenttask.ErrUnavailable
	}
	if item.Task.RequestDispatchedAt == nil && item.HasPayload {
		enqueued, err := s.queue.TryEnqueueAfter(queue.TaskItem{TaskID: item.Task.ID}, func() (bool, error) {
			return s.prepareRequeue(ctx, item.Task)
		})
		if enqueued {
			s.logger.Printf("event=recovery_requeued task_id=%s status=%s", item.Task.ID, item.Task.Status)
		}
		return err
	}
	claimed, err := s.repo.ClaimRecovery(ctx, item.Task)
	if err != nil || !claimed {
		return err
	}
	if item.Task.RequestDispatchedAt != nil {
		s.logger.Printf("event=recovery_marked_uncertain task_id=%s status=%s", item.Task.ID, item.Task.Status)
		if err := s.repo.MarkUncertain(ctx, item.Task.ID, store.RecoveryWorkerID, "upstream_transport_uncertain", recoveryUncertainMessage); err != nil {
			return err
		}
		if parenttask.IsManaged(item.Task) {
			if err := s.authority.Report(ctx, item.Task.ID, domain.TaskStatusUncertain, ""); err != nil {
				s.logger.Printf("event=managed_task_report_unavailable task_id=%s", item.Task.ID)
			}
		}
		return nil
	}
	return s.failUnsent(ctx, item.Task, "recovery_payload_missing", recoveryPayloadMissingMessage)
}

func (s *Scanner) prepareRequeue(ctx context.Context, task *domain.Task) (bool, error) {
	claimed, err := s.repo.ClaimRecovery(ctx, task)
	if err != nil || !claimed {
		return false, err
	}
	if parenttask.IsManaged(task) {
		if err := s.authority.Accept(ctx, task.ID); err != nil {
			if !errors.Is(err, parenttask.ErrDenied) {
				return false, err
			}
			return false, s.failUnsent(ctx, task, "grant_denied", "original task authorization is unavailable")
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := s.repo.RequeueClaimed(ctx, task.ID); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Scanner) failUnsent(ctx context.Context, task *domain.Task, code, message string) error {
	if err := s.repo.FinishFailed(ctx, task.ID, store.RecoveryWorkerID, code, message); err != nil {
		return err
	}
	if parenttask.IsManaged(task) {
		if err := s.authority.Cancel(ctx, task.ID); err != nil {
			s.logger.Printf("event=grant_cancellation_pending task_id=%s", task.ID)
		}
	}
	return nil
}

func (s *Scanner) isStale(task *domain.Task) bool {
	cutoff := s.now().UTC().Add(-s.staleThreshold)
	if task.Status == domain.TaskStatusAccepted || task.Status == domain.TaskStatusQueued {
		return task.UpdatedAt.Before(cutoff)
	}
	if task.Status != domain.TaskStatusRunning {
		return false
	}
	if task.HeartbeatAt == nil {
		return true
	}
	return task.HeartbeatAt.Before(cutoff)
}

func durationOrDefault(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}

func intOrDefault(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	return value
}

func nowOrDefault(fn func() time.Time) func() time.Time {
	if fn != nil {
		return fn
	}
	return time.Now
}
