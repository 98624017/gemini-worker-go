package config

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"banana-async-gateway/internal/security"
)

const (
	defaultListenAddr            = ":8080"
	defaultMaxInflightTasks      = 32
	defaultMaxQueueSize          = 256
	defaultTaskPollRetryAfterSec = 3
	defaultTaskPollBurst         = 10
	defaultTaskPollRefillSec     = 1
	defaultPostgresMaxOpenConns  = 20
	defaultPostgresMaxIdleConns  = 10
	defaultNewAPIRequestTimeout  = 20 * time.Minute
	defaultShutdownGracePeriod   = 30 * time.Second
)

type Config struct {
	ListenAddr               string
	NewAPIBaseURL            string
	ManagedTasksEnabled      bool
	NewAPITaskSecret         string
	PostgresDSN              string
	OwnerHashSecret          string
	TaskPayloadEncryptionKey string
	PostgresMaxOpenConns     int
	PostgresMaxIdleConns     int
	MaxInflightTasks         int
	MaxQueueSize             int
	TaskPollRetryAfterSec    int
	TaskPollBurst            int
	TaskPollRefillSec        int
	NewAPIRequestTimeout     time.Duration
	ShutdownGracePeriod      time.Duration
}

func LoadFromEnv() (Config, error) {
	cfg := Config{
		ListenAddr:            defaultListenAddr,
		PostgresMaxOpenConns:  defaultPostgresMaxOpenConns,
		PostgresMaxIdleConns:  defaultPostgresMaxIdleConns,
		MaxInflightTasks:      defaultMaxInflightTasks,
		MaxQueueSize:          defaultMaxQueueSize,
		TaskPollRetryAfterSec: defaultTaskPollRetryAfterSec,
		TaskPollBurst:         defaultTaskPollBurst,
		TaskPollRefillSec:     defaultTaskPollRefillSec,
		NewAPIRequestTimeout:  defaultNewAPIRequestTimeout,
		ShutdownGracePeriod:   defaultShutdownGracePeriod,
	}

	cfg.ListenAddr = getEnvOrDefault("LISTEN_ADDR", defaultListenAddr)
	cfg.NewAPIBaseURL = strings.TrimSpace(os.Getenv("NEWAPI_BASE_URL"))
	if err := cfg.loadTaskAuth("/run/newapi-task"); err != nil {
		return Config{}, err
	}
	cfg.PostgresDSN = strings.TrimSpace(os.Getenv("POSTGRES_DSN"))
	cfg.OwnerHashSecret = strings.TrimSpace(os.Getenv("OWNER_HASH_SECRET"))
	cfg.TaskPayloadEncryptionKey = strings.TrimSpace(os.Getenv("TASK_PAYLOAD_ENCRYPTION_KEY"))

	var missing []string
	if cfg.NewAPIBaseURL == "" {
		missing = append(missing, "NEWAPI_BASE_URL")
	}
	if cfg.PostgresDSN == "" {
		missing = append(missing, "POSTGRES_DSN")
	}
	if cfg.OwnerHashSecret == "" {
		missing = append(missing, "OWNER_HASH_SECRET")
	}
	if cfg.TaskPayloadEncryptionKey == "" {
		missing = append(missing, "TASK_PAYLOAD_ENCRYPTION_KEY")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required env: %s", strings.Join(missing, ", "))
	}

	if err := validateBaseURL(cfg.NewAPIBaseURL); err != nil {
		return Config{}, fmt.Errorf("invalid NEWAPI_BASE_URL: %w", err)
	}
	if _, err := security.ParseEncryptionKey(cfg.TaskPayloadEncryptionKey); err != nil {
		return Config{}, err
	}

	cfg.MaxInflightTasks = getPositiveIntOrDefault("MAX_INFLIGHT_TASKS", defaultMaxInflightTasks)
	cfg.MaxQueueSize = getPositiveIntOrDefault("MAX_QUEUE_SIZE", defaultMaxQueueSize)
	cfg.TaskPollRetryAfterSec = getPositiveIntOrDefault("TASK_POLL_RETRY_AFTER_SEC", defaultTaskPollRetryAfterSec)
	cfg.TaskPollBurst = getPositiveIntOrDefault("TASK_POLL_BURST", defaultTaskPollBurst)
	cfg.TaskPollRefillSec = getPositiveIntOrDefault("TASK_POLL_REFILL_SEC", defaultTaskPollRefillSec)
	cfg.PostgresMaxOpenConns = getPositiveIntOrDefault("POSTGRES_MAX_OPEN_CONNS", defaultPostgresMaxOpenConns)
	cfg.PostgresMaxIdleConns = getPositiveIntOrDefault("POSTGRES_MAX_IDLE_CONNS", defaultPostgresMaxIdleConns)
	cfg.NewAPIRequestTimeout = time.Duration(getPositiveIntOrDefault("NEWAPI_REQUEST_TIMEOUT_MS", int(defaultNewAPIRequestTimeout/time.Millisecond))) * time.Millisecond
	cfg.ShutdownGracePeriod = time.Duration(getPositiveIntOrDefault("SHUTDOWN_GRACE_PERIOD_SEC", int(defaultShutdownGracePeriod/time.Second))) * time.Second

	return cfg, nil
}

func (cfg *Config) loadTaskAuth(dir string) error {
	secret := strings.TrimSpace(os.Getenv("NEWAPI_TASK_SECRET"))
	// 已挂载的配对目录必须有有效密钥，不能因卷挂错或权限异常退回旧模式。
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		raw, err := os.ReadFile(filepath.Join(dir, "secret"))
		if err != nil {
			return fmt.Errorf("read NewAPI task secret: %w", err)
		}
		fileSecret := strings.TrimSpace(string(raw))
		if decoded, err := hex.DecodeString(fileSecret); err != nil || len(decoded) != 32 {
			return fmt.Errorf("invalid shared NewAPI task secret")
		}
		if secret != "" && secret != fileSecret {
			return fmt.Errorf("NEWAPI_TASK_SECRET conflicts with shared task secret")
		}
		secret = fileSecret
	}
	enabled := secret != ""
	if value := strings.TrimSpace(os.Getenv("MANAGED_TASKS_ENABLED")); value != "" {
		var err error
		enabled, err = strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid MANAGED_TASKS_ENABLED")
		}
	}
	if enabled && len(secret) < 32 {
		return fmt.Errorf("NEWAPI_TASK_SECRET must contain at least 32 characters when managed tasks are enabled")
	}
	cfg.ManagedTasksEnabled, cfg.NewAPITaskSecret = enabled, secret
	return nil
}

func (cfg Config) EffectiveTaskPollBurst() int {
	if cfg.TaskPollBurst > 0 {
		return cfg.TaskPollBurst
	}
	return defaultTaskPollBurst
}

func (cfg Config) EffectiveTaskPollRefill() time.Duration {
	if cfg.TaskPollRefillSec > 0 {
		return time.Duration(cfg.TaskPollRefillSec) * time.Second
	}
	return time.Duration(defaultTaskPollRefillSec) * time.Second
}

func getEnvOrDefault(key, fallback string) string {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	return value
}

func getPositiveIntOrDefault(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}

	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func validateBaseURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("scheme and host are required")
	}
	return nil
}
