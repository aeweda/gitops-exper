// Command worker takes jobs from a Valkey stream, processes them and records
// each result where the api can read it. Failed jobs are retried and, after
// MAX_ATTEMPTS, dead-lettered (see worker.go). It also serves /healthz and
// /readyz so Kubernetes can probe it.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

type config struct {
	Port           string
	Env            string
	ValkeyAddr     string
	ValkeyPassword string
	// QueueName is the stream the api adds jobs to.
	QueueName     string
	ConsumerGroup string
	// MaxAttempts is how many times a job is tried before it is dead-lettered.
	MaxAttempts int
	// RetryAfter is how long a failed job, or one whose worker died, waits
	// before another attempt. It must be longer than any job takes, or a slow
	// job would be handed to a second worker while the first still runs it.
	RetryAfter time.Duration
	// WorkDuration simulates how long one job takes, so the KEDA demo has a
	// backlog to scale on.
	WorkDuration time.Duration
	// FailRate is the share of attempts that fail on purpose (0 to 1), to
	// demonstrate retries.
	FailRate float64
}

func configFromEnv() (config, error) {
	cfg := config{
		Port:           getenv("PORT", "8080"),
		Env:            getenv("APP_ENV", "local"),
		ValkeyAddr:     getenv("VALKEY_ADDR", "valkey:6379"),
		ValkeyPassword: os.Getenv("VALKEY_PASSWORD"),
		QueueName:      getenv("QUEUE_NAME", "jobs"),
		ConsumerGroup:  getenv("CONSUMER_GROUP", "workers"),
	}
	var err error
	if cfg.WorkDuration, err = time.ParseDuration(getenv("WORK_DURATION", "2s")); err != nil || cfg.WorkDuration < 0 {
		return config{}, fmt.Errorf("WORK_DURATION must be a duration such as 2s or 500ms, got %q", os.Getenv("WORK_DURATION"))
	}
	if cfg.RetryAfter, err = time.ParseDuration(getenv("RETRY_AFTER", "15s")); err != nil || cfg.RetryAfter <= cfg.WorkDuration {
		return config{}, fmt.Errorf("RETRY_AFTER must be a duration longer than WORK_DURATION (%s), got %q", cfg.WorkDuration, os.Getenv("RETRY_AFTER"))
	}
	if cfg.MaxAttempts, err = strconv.Atoi(getenv("MAX_ATTEMPTS", "3")); err != nil || cfg.MaxAttempts < 1 {
		return config{}, fmt.Errorf("MAX_ATTEMPTS must be a whole number of at least 1, got %q", os.Getenv("MAX_ATTEMPTS"))
	}
	if cfg.FailRate, err = strconv.ParseFloat(getenv("FAIL_RATE", "0"), 64); err != nil || cfg.FailRate < 0 || cfg.FailRate > 1 {
		return config{}, fmt.Errorf("FAIL_RATE must be a number from 0 to 1, got %q", os.Getenv("FAIL_RATE"))
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// consumerName identifies this worker in the consumer group. In Kubernetes the
// host name is the pod name, which is unique.
func consumerName() string {
	if name, err := os.Hostname(); err == nil && name != "" {
		return name
	}
	return "worker-" + rand.Text()[:8]
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "worker", "version", version)
	cfg, err := configFromEnv()
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		os.Exit(1)
	}
	logger = logger.With("env", cfg.Env)
	if err := run(cfg, logger); err != nil {
		logger.Error("worker stopped", "err", err)
		os.Exit(1)
	}
}

func run(cfg config, logger *slog.Logger) error {
	redis.SetLogger(redisLogger{logger})
	// ContextTimeoutEnabled stays false on purpose: cancelling a blocking read
	// mid-flight could leave a job delivered to this worker but never seen.
	// Shutdown instead waits for the current read to time out (at most 5s).
	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.ValkeyAddr,
		Password:     cfg.ValkeyPassword,
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	defer func() { _ = rdb.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           probes(rdb, logger),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()

	w := newWorker(rdb, cfg, consumerName(), simulatedWork(cfg.WorkDuration, cfg.FailRate), logger)
	if err := w.ensureGroup(ctx); err != nil {
		// Not fatal: the consume loop creates the group once Valkey answers.
		logger.Warn("could not create the consumer group yet", "err", err)
	}
	var wg sync.WaitGroup
	wg.Go(func() { w.run(ctx) })
	logger.Info("consuming", "stream", cfg.QueueName, "group", cfg.ConsumerGroup, "consumer", w.consumer,
		"max_attempts", cfg.MaxAttempts, "retry_after", cfg.RetryAfter.String(), "probe_addr", srv.Addr)

	var serveErr error
	select {
	case serveErr = <-errc:
		stop() // the probe server died, so stop consuming too
	case <-ctx.Done():
	}

	logger.Info("shutting down; finishing the current job")
	wg.Wait()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.leaveGroup(shutdownCtx)
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// redisLogger routes go-redis's own messages (dial failures, pool warnings)
// through slog, so every line the service writes is JSON.
type redisLogger struct{ log *slog.Logger }

func (l redisLogger) Printf(_ context.Context, format string, v ...any) {
	l.log.Warn(fmt.Sprintf(format, v...), "component", "go-redis")
}
