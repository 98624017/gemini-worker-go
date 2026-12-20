package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banana-async-gateway/internal/security"
)

const testEncryptionKeyBase64 = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

func TestLoadFromEnvRequiresMandatorySettings(t *testing.T) {
	cases := []struct {
		name       string
		missingKey string
	}{
		{name: "missing newapi base url", missingKey: "NEWAPI_BASE_URL"},
		{name: "missing postgres dsn", missingKey: "POSTGRES_DSN"},
		{name: "missing owner hash secret", missingKey: "OWNER_HASH_SECRET"},
		{name: "missing payload encryption key", missingKey: "TASK_PAYLOAD_ENCRYPTION_KEY"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			setValidEnv(t)
			t.Setenv(tc.missingKey, "")

			_, err := LoadFromEnv()
			if err == nil {
				t.Fatalf("expected error for %s", tc.missingKey)
			}
			if !strings.Contains(err.Error(), tc.missingKey) {
				t.Fatalf("expected error to mention %s, got %v", tc.missingKey, err)
			}
		})
	}
}

func TestLoadFromEnvInjectsDefaults(t *testing.T) {
	setValidEnv(t)

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}

	if cfg.ListenAddr != defaultListenAddr {
		t.Fatalf("ListenAddr = %q, want %q", cfg.ListenAddr, defaultListenAddr)
	}
	if cfg.PostgresMaxOpenConns != defaultPostgresMaxOpenConns {
		t.Fatalf("PostgresMaxOpenConns = %d, want %d", cfg.PostgresMaxOpenConns, defaultPostgresMaxOpenConns)
	}
	if cfg.PostgresMaxIdleConns != defaultPostgresMaxIdleConns {
		t.Fatalf("PostgresMaxIdleConns = %d, want %d", cfg.PostgresMaxIdleConns, defaultPostgresMaxIdleConns)
	}
	if cfg.MaxInflightTasks != defaultMaxInflightTasks {
		t.Fatalf("MaxInflightTasks = %d, want %d", cfg.MaxInflightTasks, defaultMaxInflightTasks)
	}
	if cfg.MaxQueueSize != defaultMaxQueueSize {
		t.Fatalf("MaxQueueSize = %d, want %d", cfg.MaxQueueSize, defaultMaxQueueSize)
	}
	if cfg.TaskPollRetryAfterSec != defaultTaskPollRetryAfterSec {
		t.Fatalf("TaskPollRetryAfterSec = %d, want %d", cfg.TaskPollRetryAfterSec, defaultTaskPollRetryAfterSec)
	}
	if cfg.TaskPollBurst != defaultTaskPollBurst {
		t.Fatalf("TaskPollBurst = %d, want %d", cfg.TaskPollBurst, defaultTaskPollBurst)
	}
	if cfg.TaskPollRefillSec != defaultTaskPollRefillSec {
		t.Fatalf("TaskPollRefillSec = %d, want %d", cfg.TaskPollRefillSec, defaultTaskPollRefillSec)
	}
	if cfg.NewAPIRequestTimeout != defaultNewAPIRequestTimeout {
		t.Fatalf("NewAPIRequestTimeout = %s, want %s", cfg.NewAPIRequestTimeout, defaultNewAPIRequestTimeout)
	}
	if cfg.ShutdownGracePeriod != defaultShutdownGracePeriod {
		t.Fatalf("ShutdownGracePeriod = %s, want %s", cfg.ShutdownGracePeriod, defaultShutdownGracePeriod)
	}
}

func TestManagedTasksRequireDedicatedServiceIdentity(t *testing.T) {
	setValidEnv(t)
	t.Setenv("MANAGED_TASKS_ENABLED", "true")
	t.Setenv("NEWAPI_TASK_SECRET", "")
	if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "NEWAPI_TASK_SECRET") {
		t.Fatal("misconfigured authority was accepted")
	}
	t.Setenv("NEWAPI_TASK_SECRET", strings.Repeat("a", 32))
	if cfg, err := LoadFromEnv(); err != nil || !cfg.ManagedTasksEnabled {
		t.Fatalf("cannot enable managed authorizations: %v", err)
	}
}

func TestTaskAuthAutoPairing(t *testing.T) {
	setValidEnv(t)
	dir := filepath.Join(t.TempDir(), "newapi-task")
	var cfg Config
	if err := cfg.loadTaskAuth(dir); err != nil || cfg.ManagedTasksEnabled {
		t.Fatalf("legacy deployment without a volume: %v", err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.loadTaskAuth(dir); err == nil {
		t.Fatal("missing shared key accepted")
	}
	key := strings.Repeat("ab", 32)
	for _, invalid := range []string{"", key[:32], strings.Repeat("x", 64)} {
		if err := os.WriteFile(filepath.Join(dir, "secret"), []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if err := cfg.loadTaskAuth(dir); err == nil {
			t.Fatal("corrupt shared key accepted")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte(key+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.loadTaskAuth(dir); err != nil || !cfg.ManagedTasksEnabled || cfg.NewAPITaskSecret != key {
		t.Fatalf("shared key did not enable task authorization: %v", err)
	}
	t.Setenv("NEWAPI_TASK_SECRET", strings.Repeat("e", 32))
	if err := cfg.loadTaskAuth(dir); err == nil {
		t.Fatal("conflicting key accepted")
	}
}

func TestTaskAuthExistingDeployments(t *testing.T) {
	setValidEnv(t)
	t.Setenv("NEWAPI_TASK_SECRET", strings.Repeat("a", 32))
	if cfg, err := LoadFromEnv(); err != nil || !cfg.ManagedTasksEnabled {
		t.Fatalf("dedicated secret should enable task authorization: %v", err)
	}
	t.Setenv("MANAGED_TASKS_ENABLED", "false")
	if cfg, err := LoadFromEnv(); err != nil || cfg.ManagedTasksEnabled {
		t.Fatalf("explicit opt-out ignored: %v", err)
	}
	t.Setenv("MANAGED_TASKS_ENABLED", "invalid")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("invalid switch accepted")
	}
}

func TestDefaultNewAPIRequestTimeoutIsTwentyMinutes(t *testing.T) {
	if defaultNewAPIRequestTimeout != 20*time.Minute {
		t.Fatalf("defaultNewAPIRequestTimeout = %s, want %s", defaultNewAPIRequestTimeout, 20*time.Minute)
	}
}

func TestDefaultTaskPollRetryAfterIsThreeSeconds(t *testing.T) {
	if defaultTaskPollRetryAfterSec != 3 {
		t.Fatalf("defaultTaskPollRetryAfterSec = %d, want %d", defaultTaskPollRetryAfterSec, 3)
	}
}

func TestDefaultTaskPollBurstIsTen(t *testing.T) {
	if defaultTaskPollBurst != 10 {
		t.Fatalf("defaultTaskPollBurst = %d, want %d", defaultTaskPollBurst, 10)
	}
}

func TestDefaultTaskPollRefillIsOneSecond(t *testing.T) {
	if defaultTaskPollRefillSec != 1 {
		t.Fatalf("defaultTaskPollRefillSec = %d, want %d", defaultTaskPollRefillSec, 1)
	}
}

func TestLoadFromEnvFallsBackToDefaultsForInvalidNumbers(t *testing.T) {
	setValidEnv(t)
	t.Setenv("MAX_INFLIGHT_TASKS", "bad")
	t.Setenv("MAX_QUEUE_SIZE", "-1")
	t.Setenv("TASK_POLL_RETRY_AFTER_SEC", "0")
	t.Setenv("TASK_POLL_BURST", "0")
	t.Setenv("TASK_POLL_REFILL_SEC", "0")
	t.Setenv("POSTGRES_MAX_OPEN_CONNS", "invalid")
	t.Setenv("POSTGRES_MAX_IDLE_CONNS", "-5")
	t.Setenv("NEWAPI_REQUEST_TIMEOUT_MS", "oops")
	t.Setenv("SHUTDOWN_GRACE_PERIOD_SEC", "invalid")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}

	assertDuration(t, "NewAPIRequestTimeout", cfg.NewAPIRequestTimeout, defaultNewAPIRequestTimeout)
	assertDuration(t, "ShutdownGracePeriod", cfg.ShutdownGracePeriod, defaultShutdownGracePeriod)

	if cfg.MaxInflightTasks != defaultMaxInflightTasks {
		t.Fatalf("MaxInflightTasks = %d, want %d", cfg.MaxInflightTasks, defaultMaxInflightTasks)
	}
	if cfg.PostgresMaxOpenConns != defaultPostgresMaxOpenConns {
		t.Fatalf("PostgresMaxOpenConns = %d, want %d", cfg.PostgresMaxOpenConns, defaultPostgresMaxOpenConns)
	}
	if cfg.PostgresMaxIdleConns != defaultPostgresMaxIdleConns {
		t.Fatalf("PostgresMaxIdleConns = %d, want %d", cfg.PostgresMaxIdleConns, defaultPostgresMaxIdleConns)
	}
	if cfg.MaxQueueSize != defaultMaxQueueSize {
		t.Fatalf("MaxQueueSize = %d, want %d", cfg.MaxQueueSize, defaultMaxQueueSize)
	}
	if cfg.TaskPollRetryAfterSec != defaultTaskPollRetryAfterSec {
		t.Fatalf("TaskPollRetryAfterSec = %d, want %d", cfg.TaskPollRetryAfterSec, defaultTaskPollRetryAfterSec)
	}
	if cfg.TaskPollBurst != defaultTaskPollBurst {
		t.Fatalf("TaskPollBurst = %d, want %d", cfg.TaskPollBurst, defaultTaskPollBurst)
	}
	if cfg.TaskPollRefillSec != defaultTaskPollRefillSec {
		t.Fatalf("TaskPollRefillSec = %d, want %d", cfg.TaskPollRefillSec, defaultTaskPollRefillSec)
	}
}

func TestLoadFromEnvReadsTaskPollBurst(t *testing.T) {
	setValidEnv(t)
	t.Setenv("TASK_POLL_BURST", "5")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}

	if cfg.TaskPollBurst != 5 {
		t.Fatalf("TaskPollBurst = %d, want %d", cfg.TaskPollBurst, 5)
	}
}

func TestLoadFromEnvReadsTaskPollRefill(t *testing.T) {
	setValidEnv(t)
	t.Setenv("TASK_POLL_REFILL_SEC", "2")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}

	if cfg.TaskPollRefillSec != 2 {
		t.Fatalf("TaskPollRefillSec = %d, want %d", cfg.TaskPollRefillSec, 2)
	}
	if cfg.EffectiveTaskPollRefill() != 2*time.Second {
		t.Fatalf("EffectiveTaskPollRefill() = %v, want %v", cfg.EffectiveTaskPollRefill(), 2*time.Second)
	}
}

func setValidEnv(t *testing.T) {
	t.Helper()
	t.Setenv("MANAGED_TASKS_ENABLED", "")
	t.Setenv("NEWAPI_TASK_SECRET", "")
	t.Setenv("NEWAPI_BASE_URL", "http://newapi.internal")
	t.Setenv("POSTGRES_DSN", "postgres://user:pass@localhost:5432/dbname?sslmode=disable")
	t.Setenv("OWNER_HASH_SECRET", "owner-secret")
	t.Setenv("TASK_PAYLOAD_ENCRYPTION_KEY", testEncryptionKeyBase64)
	t.Setenv("LISTEN_ADDR", "")
	t.Setenv("MAX_INFLIGHT_TASKS", "")
	t.Setenv("MAX_QUEUE_SIZE", "")
	t.Setenv("TASK_POLL_RETRY_AFTER_SEC", "")
	t.Setenv("TASK_POLL_BURST", "")
	t.Setenv("POSTGRES_MAX_OPEN_CONNS", "")
	t.Setenv("POSTGRES_MAX_IDLE_CONNS", "")
	t.Setenv("NEWAPI_REQUEST_TIMEOUT_MS", "")
	t.Setenv("SHUTDOWN_GRACE_PERIOD_SEC", "")
}

func TestLoadFromEnvRejectsInvalidPayloadEncryptionKey(t *testing.T) {
	setValidEnv(t)
	t.Setenv("TASK_PAYLOAD_ENCRYPTION_KEY", "invalid-key")

	_, err := LoadFromEnv()
	if err == nil {
		t.Fatalf("expected invalid encryption key error")
	}
	if !strings.Contains(err.Error(), "TASK_PAYLOAD_ENCRYPTION_KEY") {
		t.Fatalf("expected TASK_PAYLOAD_ENCRYPTION_KEY error, got %v", err)
	}
}

func TestTestEncryptionKeyBase64IsValid(t *testing.T) {
	if _, err := security.ParseEncryptionKey(testEncryptionKeyBase64); err != nil {
		t.Fatalf("test key must stay valid: %v", err)
	}
}

func assertDuration(t *testing.T, field string, got, want time.Duration) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %s, want %s", field, got, want)
	}
}
