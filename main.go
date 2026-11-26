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
		// The logger needs the level from the config, so use the default one here.
		utils.NewLogger("info", os.Stderr).Error("invalid configuration", "error", err)
		os.Exit(2)
	}
	log := utils.NewLogger(cfg.LogLevel, os.Stdout)
	log.Info("service starting", "config", cfg)

	m := metrics.New()

	// Cancelled by SIGINT/SIGTERM; also stops the bucket retry loop if MinIO
	// never comes up.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := services.NewMinioStore(cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Bucket, cfg.S3UseSSL)
	if err != nil {
		log.Error("object storage client", "endpoint", cfg.S3Endpoint, "error", err)
		os.Exit(1)
	}
	// disp is created below; the callback only runs after Start, so the
	// closure sees the assigned value.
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

	// Only writes are rate limited: a global limit on GET would turn most of a
	// 500-connection load test into 429 responses.
	lim := utils.NewWritesLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst, time.Now)
	lim.OnLimited = m.RateLimited

	// recover -> metrics -> limiter -> router: metrics see 404, 405 and 429 too.
	handler := utils.Recover(log, func(r *http.Request, v any, stack []byte) {
		disp.Publish(services.Event{
			Kind:      services.KindError,
			Action:    utils.CodeInternal,
			Code:      http.StatusInternalServerError,
			Err:       fmt.Sprintf("%s %s: %v\n%s", r.Method, r.URL.Path, v, stack),
			RequestID: utils.RequestID(r.Context()),
			At:        time.Now().UTC(),
		})
	})(m.Middleware(router, lim.Middleware(router)))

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
	// One deadline for the whole shutdown: it must fit in the container's
	// stop_grace_period, so later steps share this context instead of
	// starting their own timers.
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
