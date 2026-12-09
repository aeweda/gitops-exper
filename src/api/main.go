// Command api accepts jobs over HTTP, queues them in Valkey for the worker, and
// streams chats with the model when one is configured.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// config is read once from the environment at startup.
type config struct {
	Port           string
	Env            string
	ValkeyAddr     string
	ValkeyPassword string
	QueueName      string
	ModelURL       string
}

func configFromEnv() config {
	return config{
		Port:           getenv("PORT", "8080"),
		Env:            getenv("APP_ENV", "local"),
		ValkeyAddr:     getenv("VALKEY_ADDR", "valkey:6379"),
		ValkeyPassword: os.Getenv("VALKEY_PASSWORD"),
		QueueName:      getenv("QUEUE_NAME", "jobs"),
		ModelURL:       os.Getenv("MODEL_URL"),
	}
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	cfg := configFromEnv()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil)).
		With("service", "api", "env", cfg.Env, "version", version)
	if err := run(cfg, logger); err != nil {
		logger.Error("api stopped", "err", err)
		os.Exit(1)
	}
}

func run(cfg config, logger *slog.Logger) error {
	redis.SetLogger(redisLogger{logger})
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.ValkeyAddr,
		Password: cfg.ValkeyPassword,
		// Short timeouts turn a missing Valkey into a quick 503 instead of a hung request.
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	defer func() { _ = rdb.Close() }()

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           newServer(cfg, rdb, logger).routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("listening", "addr", srv.Addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	// Kubernetes sends SIGTERM and stops routing new traffic; let in-flight requests finish.
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// redisLogger routes go-redis's own messages (dial failures, pool warnings)
// through slog, so every line the service writes is JSON.
type redisLogger struct{ log *slog.Logger }

func (l redisLogger) Printf(_ context.Context, format string, v ...any) {
	l.log.Warn(fmt.Sprintf(format, v...), "component", "go-redis")
}
