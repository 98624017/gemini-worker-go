package store

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"testing"
	"time"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Only run against a dedicated local fixture. Keep the schema and both
// repository instances in a rollback-only transaction.
func TestRecoveryOwnershipPostgres(t *testing.T) {
	dsn := os.Getenv("GATEWAY_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set GATEWAY_TEST_POSTGRES_DSN for the local PostgreSQL fixture")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || cfg.ConnConfig.Host != "127.0.0.1" || len(cfg.ConnConfig.Fallbacks) != 0 {
		t.Fatal("use a dedicated loopback test database with sslmode=disable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := NewPostgresPool(ctx, config.Config{PostgresDSN: dsn, PostgresMaxOpenConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	schema := "gateway_test_" + rand.Text()
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+schema+"; SET LOCAL search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"0001_init", "0002_request_protocol"} {
		sql, err := os.ReadFile("../../migrations/" + name + ".up.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
	}

	first, second := NewRepository(tx), NewRepository(tx)
	task, payload := makeAcceptedFixture(t)
	if err := first.CreateAcceptedTask(ctx, task, payload); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if items, err := second.FindRecoverableTasks(ctx, now.Add(-5*time.Minute), 10); err != nil || len(items) != 0 {
		t.Fatalf("fresh admission was recoverable: items=%v err=%v", items, err)
	}
	stale := now.Add(time.Minute)
	items, err := second.FindRecoverableTasks(ctx, stale, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("missing stale admission: items=%v err=%v", items, err)
	}
	if won, err := second.ClaimRecovery(ctx, items[0].Task); err != nil || !won {
		t.Fatalf("second instance did not recover: won=%t err=%v", won, err)
	}
	if won, err := first.ClaimRecovery(ctx, items[0].Task); err != nil || won {
		t.Fatalf("same snapshot was claimed twice: won=%t err=%v", won, err)
	}
	if err := first.MarkQueued(ctx, task.ID); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("late submitter requeued a claimed task: %v", err)
	}
	if err := second.RequeueClaimed(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := first.FailSubmission(ctx, task.ID, "queue_full", "late"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("late cleanup killed a recovered queue entry: %v", err)
	}
	const worker = "same-host-worker-1"
	if err := first.MarkRunning(ctx, task.ID, worker, now); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("stale queue stole the new worker's lease: %v", err)
	}
	if err := second.MarkRunning(ctx, task.ID, worker, now); err != nil {
		t.Fatal(err)
	}
	if err := first.MarkRequestDispatched(ctx, task.ID, worker, now); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("stale worker could dispatch: %v", err)
	}
	if err := second.MarkRequestDispatched(ctx, task.ID, worker, now); err != nil {
		t.Fatal(err)
	}
	if err := second.MarkRequestDispatched(ctx, task.ID, worker, now); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("second dispatch was permitted: %v", err)
	}
	if err := first.FailSubmission(ctx, task.ID, "queue_full", "late"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("late cleanup overwrote dispatched work: %v", err)
	}
	if err := first.FinishFailed(ctx, task.ID, worker, "stale", "late"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("stale worker stole the terminal result: %v", err)
	}
	if ids, err := first.MarkDispatchedRunningUncertain(ctx, "shutdown", "late"); err != nil || len(ids) != 0 {
		t.Fatalf("shutdown stole another replica's work: ids=%v err=%v", ids, err)
	}
	if err := second.FinishSucceeded(ctx, task.ID, worker, &domain.ResultSummary{FinishReason: "STOP"}); err != nil {
		t.Fatal(err)
	}
	result, err := first.GetTaskByID(ctx, task.ID)
	if err != nil || result.Status != domain.TaskStatusSucceeded || result.ResultSummary == nil || result.ResultSummary.FinishReason != "STOP" {
		t.Fatalf("paid result missing: result=%v err=%v", result, err)
	}
	// 同一时间的授权积压后，普通任务和派发未决都必须可见，活跃任务仍须排除。
	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks (task_id,status,model,owner_hash,request_path,created_at,updated_at,heartbeat_at,request_dispatched_at)
		VALUES ('a','accepted','demo','parent:1','/',now(),now(),NULL,NULL),
		       ('b','queued','demo','parent:2','/',now(),now(),NULL,NULL),
		       ('c','running','demo','parent:3','/',now(),now(),NULL,NULL),
		       ('d','running','demo','parent:4','/',now(),now(),now() + interval '2 hours',now()),
		       ('e','running','demo','parent:5','/',now(),now(),NULL,now()),
		       ('f','queued','demo','ordinary','/',now(),now(),NULL,NULL)`); err != nil {
		t.Fatal(err)
	}
	page, err := first.FindRecoverableTasks(ctx, stale, 2)
	if err != nil || len(page) != 2 || page[1].Task.ID != "b" {
		t.Fatalf("unexpected oldest page: %+v err=%v", page, err)
	}
	extra, err := first.FindRecoveryWithoutGrant(ctx, stale, page[1].Task, 2)
	if err != nil || len(extra) != 2 || extra[0].Task.ID != "e" || extra[1].Task.ID != "f" {
		t.Fatalf("unexpected supplementary page: %+v err=%v", extra, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks (task_id,status,model,owner_hash,request_path,worker_id,request_dispatched_at)
		VALUES ('managed','running','demo','parent:1','/',$1,now()),
		       ('ordinary','running','demo','plain','/',$1,now()),
		       ('unsent','running','demo','parent:2','/',$1,NULL),
		       ('other','running','demo','parent:3','/',$2,now()),
		       ('done','succeeded','demo','parent:4','/',$1,now())`, first.instance+worker, second.instance+worker); err != nil {
		t.Fatal(err)
	}
	ids, err := first.MarkDispatchedRunningUncertain(ctx, "gateway_shutdown_uncertain", "late")
	if err != nil || len(ids) != 1 || ids[0] != "managed" {
		t.Fatalf("shutdown report IDs=%v err=%v", ids, err)
	}
	for id, expected := range map[string]domain.TaskStatus{
		"managed": domain.TaskStatusUncertain, "ordinary": domain.TaskStatusUncertain,
		"unsent": domain.TaskStatusRunning, "other": domain.TaskStatusRunning, "done": domain.TaskStatusSucceeded,
	} {
		row, err := first.GetTaskByID(ctx, id)
		if err != nil || row.Status != expected {
			t.Fatalf("unexpected shutdown state for %s: task=%v err=%v", id, row, err)
		}
	}
	if err := first.FinishSucceeded(ctx, "managed", worker, &domain.ResultSummary{}); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("late completion overwrote shutdown: %v", err)
	}
	if ids, err := first.MarkDispatchedRunningUncertain(ctx, "gateway_shutdown_uncertain", "late"); err != nil || len(ids) != 0 {
		t.Fatalf("duplicate shutdown report IDs=%v err=%v", ids, err)
	}
}
