// Command web serves the lab's single page and proxies /api/ to the api
// service, so the browser only ever talks to one origin.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

type config struct {
	Port string
	Env  string
	// APIUpstream is the api's base URL. Its host name is resolved per
	// request, so web starts and serves the page even while the api is down.
	APIUpstream string
}

func configFromEnv() config {
	return config{
		Port:        getenv("PORT", "8080"),
		Env:         getenv("APP_ENV", "local"),
		APIUpstream: getenv("API_UPSTREAM", "http://api:8080"),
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
		With("service", "web", "env", cfg.Env, "version", version)
	if err := run(cfg, logger); err != nil {
		logger.Error("web stopped", "err", err)
		os.Exit(1)
	}
}

func run(cfg config, logger *slog.Logger) error {
	handler, err := newHandler(cfg, logger)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      90 * time.Second, // past the proxy's 60s header wait; chats get longer
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("listening", "addr", srv.Addr, "api_upstream", cfg.APIUpstream)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
