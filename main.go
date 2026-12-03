package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go-microservice/handlers"
	"go-microservice/metrics"
	"go-microservice/services"
	"go-microservice/utils"
)

func main() {
	cfg, err := utils.LoadConfig(os.Getenv)
	if err != nil {
		// Уровень журнала берётся из конфигурации, а она не
		// прочиталась, поэтому здесь логгер с уровнем info.
		utils.NewLogger("info", os.Stderr).Error("invalid configuration", "error", err)
		os.Exit(2)
	}
	log := utils.NewLogger(cfg.LogLevel, os.Stdout)
	log.Info("service starting", "config", cfg)

	m := metrics.New()

	// Контекст отменяется по SIGINT и SIGTERM. Он же останавливает
	// цикл создания бакета, если MinIO так и не поднялся.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := services.NewMinioStore(cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Bucket, cfg.S3UseSSL)
	if err != nil {
		log.Error("object storage client", "endpoint", cfg.S3Endpoint, "error", err)
		os.Exit(1)
	}
	// disp создаётся ниже. Колбэк срабатывает только после Start,
	// и к этому моменту замыкание уже видит присвоенное значение.
	var disp *services.Dispatcher
	integ := services.NewIntegrationService(store, cfg.S3Bucket, log,
		services.WithObserve(m.S3Op),
		services.WithOnError(func(op string, err error) {
			disp.Publish(services.Event{
				Kind:   services.KindError,
				Action: op,
				Code:   http.StatusServiceUnavailable,
				Err:    err.Error(),
				At:     time.Now().UTC(),
			})
		}),
	)

	disp = services.NewDispatcher(services.DispatcherConfig{
		AuditBuffer:   4096,
		NotifyBuffer:  1024,
		ErrorsBuffer:  1024,
		AuditMode:     cfg.AuditMode,
		BatchSize:     cfg.AuditBatchSize,
		FlushInterval: cfg.AuditFlushInterval,
	}, log, integ, m)
	disp.Start()
	integ.Start(ctx)
	for _, w := range []string{services.WorkerAudit, services.WorkerNotify, services.WorkerErrors} {
		if err := m.RegisterQueueLength(w, func() int { return disp.QueueLen(w) }); err != nil {
			log.Error("register queue gauge", "worker", w, "error", err)
			os.Exit(1)
		}
	}

	users := services.NewUserService()
	router := handlers.NewRouter(handlers.Deps{Users: users, Events: disp, Integration: integ, Log: log})
	router.Handle("/metrics", m.Handler()).Methods(http.MethodGet)

	// Лимит общий на все запросы к API, GET тоже. RATE_LIMIT и RATE_BURST
	// задаются в docker-compose.yml: 1000000 для прогона 1, 1000 для прогона 2.
	lim := utils.NewRateLimiter(cfg.RateLimit, cfg.RateBurst, time.Now)
	lim.OnLimited = m.RateLimited

	// Порядок снаружи внутрь: metrics, recover, limiter, router. Метрики
	// стоят снаружи всего, поэтому видят 404, 405, 429 от лимитера и 500,
	// в который Recover превращает панику: http_requests_total{status="500"}.
	recovered := utils.Recover(log, func(r *http.Request, v any, stack []byte) {
		disp.Publish(services.Event{
			Kind:      services.KindError,
			Action:    utils.CodeInternal,
			Code:      http.StatusInternalServerError,
			Err:       fmt.Sprintf("%s %s: %v\n%s", r.Method, r.URL.Path, v, stack),
			RequestID: utils.RequestID(r.Context()),
			At:        time.Now().UTC(),
		})
	})(lim.Middleware(router))
	handler := m.Middleware(router, recovered)

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		err := srv.ListenAndServe()
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		log.Error("http server failed", "error", err)
		os.Exit(1)
	case <-ctx.Done():
	}

	log.Info("shutdown started")
	// Один срок на всё завершение. Он должен уложиться в stop_grace_period контейнера,
	// поэтому следующие шаги получают этот же контекст, а не заводят свои таймеры.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown", "error", err)
	}
	log.Info("http server stopped")
	if err := disp.Shutdown(shutdownCtx); err != nil {
		log.Error("dispatcher shutdown", "error", err)
	}
	log.Info("shutdown complete")
}
