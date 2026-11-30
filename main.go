// Command inbox is Meliora Inbox: the per-user event projection that keeps an
// idle desktop's pull away from Cloud Run.
//
// It is a small authority-adjacent service, not a user-facing API. Every route
// under /internal is HMAC-signed; desktops reach it through Meliora Edge.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lonexd3vil/meliora-inbox/internal/api"
	"github.com/lonexd3vil/meliora-inbox/internal/config"
	"github.com/lonexd3vil/meliora-inbox/internal/store"
)

// Version is set at build time:
//
//	go build -ldflags "-X main.Version=$(git describe --tags --always)"
var Version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("meliora-inbox stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := newLogger(cfg)

	var st store.Store
	switch cfg.Backend {
	case config.BackendMemory:
		st = store.NewMemory()
		logger.Warn("using the in-memory store: events are lost on restart and this must not be deployed")
	default:
		st = store.NewRedis(cfg.RedisURL, cfg.RedisToken, cfg.KeyPrefix)
	}
	defer st.Close()

	server := &http.Server{
		Addr:    cfg.Addr(),
		Handler: api.New(cfg, st, logger, Version),
		// A slow client must not hold a connection for a minute: a pull is a
		// small read, and every idle desktop in the fleet reconnects.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	failed := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Addr(), "env", cfg.Env, "backend", cfg.Backend,
			"version", Version)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
	}

	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		return err
	}
	return nil
}

// newLogger keeps production output machine-readable and development output
// readable. The level is the only thing the environment can change.
func newLogger(cfg config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	options := &slog.HandlerOptions{Level: level}
	if cfg.Env == "development" {
		return slog.New(slog.NewTextHandler(os.Stdout, options))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, options))
}
