package main

import (
	"context"
	"errors"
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

	users := services.NewUserService()
	router := handlers.NewRouter(handlers.Deps{Users: users, Log: log})

	m := metrics.New()
	router.Handle("/metrics", m.Handler()).Methods(http.MethodGet)

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           utils.Recover(log, nil)(router),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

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
	log.Info("shutdown complete")
}
