package app

import (
	"context"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	taskcache "banana-async-gateway/internal/cache"
	"banana-async-gateway/internal/cleanup"
	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/httpapi"
	"banana-async-gateway/internal/metrics"
	"banana-async-gateway/internal/parenttask"
	"banana-async-gateway/internal/queue"
	taskratelimit "banana-async-gateway/internal/ratelimit"
	"banana-async-gateway/internal/recovery"
	"banana-async-gateway/internal/store"
	"banana-async-gateway/internal/worker"

	"github.com/jackc/pgx/v5/pgxpool"
)

type taskRecovery interface {
	Run(context.Context) error
	Watch(context.Context)
}

type App struct {
	cfg        config.Config
	logger     *log.Logger
	server     *http.Server
	queue      *queue.MemoryQueue
	workers    *worker.Pool
	submitGate *DrainingSubmitHandler
	imageGate  *DrainingSubmitHandler
	recovery   taskRecovery
	cleaner    *cleanup.Cleaner
	metrics    *metrics.Registry
	bgCtx      context.Context
	bgCancel   context.CancelFunc
	startMu    sync.Mutex
	recoveryWG sync.WaitGroup
	pool       *pgxpool.Pool
	repository *store.Repository
	authority  *parenttask.Client
}

func New(cfg config.Config, logger *log.Logger) (*App, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}

	pool, err := store.NewPostgresPool(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	repository := store.NewRepository(pool)
	taskQueue := queue.NewMemoryQueue(cfg.MaxQueueSize)
	queryCache := taskcache.NewTaskCache(taskcache.Config{})
	queryLimiter := taskratelimit.NewLimiter(taskratelimit.Config{
		RefillInterval: cfg.EffectiveTaskPollRefill(),
		Burst:          cfg.EffectiveTaskPollBurst(),
	})
	submitHandler, err := httpapi.NewSubmitHandler(cfg, repository, taskQueue)
	if err != nil {
		pool.Close()
		return nil, err
	}
	imageSubmitHandler, err := httpapi.NewImageSubmitHandler(cfg, repository, taskQueue)
	if err != nil {
		pool.Close()
		return nil, err
	}
	submitGate := NewDrainingSubmitHandler(submitHandler, cfg.TaskPollRetryAfterSec)
	imageGate := NewDrainingSubmitHandler(imageSubmitHandler, cfg.TaskPollRetryAfterSec)
	queryHandler := httpapi.NewQueryHandler(cfg, repository, queryCache, queryLimiter)
	workerPool, err := worker.NewPool(cfg, logger, repository, taskQueue)
	if err != nil {
		pool.Close()
		return nil, err
	}
	backgroundCtx, backgroundCancel := context.WithCancel(context.Background())
	authority := parenttask.New(cfg)
	recoveryScanner := recovery.NewScanner(repository, taskQueue, recovery.Config{Logger: logger, Authority: authority})
	cleaner := cleanup.NewCleaner(repository, cleanup.Config{})
	metricsRegistry := metrics.Default()

	return &App{
		cfg:        cfg,
		logger:     logger,
		queue:      taskQueue,
		workers:    workerPool,
		submitGate: submitGate,
		imageGate:  imageGate,
		recovery:   recoveryScanner,
		cleaner:    cleaner,
		metrics:    metricsRegistry,
		bgCtx:      backgroundCtx,
		bgCancel:   backgroundCancel,
		pool:       pool,
		repository: repository,
		authority:  authority,
		server: &http.Server{
			Addr: cfg.ListenAddr,
			Handler: httpapi.NewRouter(logger, httpapi.Handlers{
				SubmitTask:    submitGate,
				ImageSubmit:   imageGate,
				BatchGetTasks: http.HandlerFunc(queryHandler.BatchGetTasks),
				GetTask:       http.HandlerFunc(queryHandler.GetTask),
				ListTasks:     http.HandlerFunc(queryHandler.ListTasks),
				TaskContent:   http.HandlerFunc(queryHandler.TaskContent),
			}),
			ReadHeaderTimeout: 5 * time.Second,
		},
	}, nil
}

func (a *App) ListenAndServe() error {
	if err := a.startBackground(); err != nil {
		return err
	}
	a.logger.Printf("async gateway listening on %s", a.cfg.ListenAddr)
	return a.server.ListenAndServe()
}

func (a *App) startBackground() error {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	if a.bgCtx != nil && a.bgCtx.Err() != nil {
		return http.ErrServerClosed
	}
	if a.recovery != nil {
		err := a.recovery.Run(a.bgCtx)
		if a.bgCtx.Err() != nil {
			return http.ErrServerClosed
		}
		if err != nil {
			return err
		}
		a.recoveryWG.Add(1)
		go func() {
			defer a.recoveryWG.Done()
			a.recovery.Watch(a.bgCtx)
		}()
	}
	if a.workers != nil {
		a.workers.Start()
	}
	if a.cleaner != nil && a.bgCtx != nil {
		go a.cleaner.Run(a.bgCtx)
	}
	return nil
}

func (a *App) Shutdown(ctx context.Context) error {
	for _, gate := range []*DrainingSubmitHandler{a.submitGate, a.imageGate} {
		if gate != nil {
			gate.StartDraining()
		}
	}
	if a.logger != nil {
		a.logger.Printf("event=shutdown_drain_started")
	}
	if a.bgCancel != nil {
		a.bgCancel()
		// 启动扫描可能尚未返回。等它退出或登记完后台任务，再关闭队列。
		a.startMu.Lock()
		a.recoveryWG.Wait()
		a.startMu.Unlock()
	}
	err := runShutdown(ctx, a.logger, a.workers, a.repository, a.authority, a.server.Shutdown)
	if a.pool != nil {
		a.pool.Close()
	}
	return err
}
