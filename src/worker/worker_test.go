package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const testRetryAfter = 10 * time.Second

// testEnv is a worker wired to an in-memory Valkey (miniredis) whose clock
// only moves when the test says so, so retry timing is exact.
type testEnv struct {
	mr   *miniredis.Miniredis
	w    *worker
	logs *syncBuffer
	now  time.Time
}

func newTestEnv(t *testing.T, process processFunc) *testEnv {
	t.Helper()
	mr := miniredis.RunT(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	rdb := redis.NewClient(&redis.Options{
		Addr:        mr.Addr(),
		DialTimeout: 200 * time.Millisecond,
		MaxRetries:  -1, // fail fast once miniredis is closed
	})
	t.Cleanup(func() { _ = rdb.Close() })
	if process == nil {
		process = simulatedWork(0, 0)
	}
	logs := &syncBuffer{}
	cfg := config{QueueName: "jobs", ConsumerGroup: "workers", MaxAttempts: 3, RetryAfter: testRetryAfter}
	w := newWorker(rdb, cfg, "test-worker", process, slog.New(slog.NewTextHandler(logs, nil)))
	w.block = 50 * time.Millisecond
	if err := w.ensureGroup(t.Context()); err != nil {
		t.Fatalf("ensureGroup: %v", err)
	}
	return &testEnv{mr: mr, w: w, logs: logs, now: now}
}

// queue does what the api does for POST /jobs.
func (e *testEnv) queue(t *testing.T, id, input string) {
	t.Helper()
	e.mr.HSet(jobKey(id), "status", "queued", "input", input)
	if _, err := e.mr.XAdd("jobs", "*", []string{"id", id, "input", input}); err != nil {
		t.Fatal(err)
	}
}

func (e *testEnv) advance(d time.Duration) {
	e.now = e.now.Add(d)
	e.mr.SetTime(e.now)
}

func (e *testEnv) next(t *testing.T) {
	t.Helper()
	if err := e.w.next(t.Context()); err != nil {
		t.Fatalf("next: %v", err)
	}
}

func (e *testEnv) field(id, name string) string { return e.mr.HGet(jobKey(id), name) }

func (e *testEnv) streamLen(t *testing.T, stream string) int64 {
	t.Helper()
	n, err := e.w.rdb.XLen(t.Context(), stream).Result()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *testEnv) pending(t *testing.T) int64 {
	t.Helper()
	p, err := e.w.rdb.XPending(t.Context(), "jobs", "workers").Result()
	if err != nil {
		t.Fatal(err)
	}
	return p.Count
}

// deliverTo hands the next new job to another consumer, as if a second worker
// had taken it and then died mid-job.
func (e *testEnv) deliverTo(t *testing.T, consumer string) {
	t.Helper()
	res, err := e.w.rdb.XReadGroup(t.Context(), &redis.XReadGroupArgs{
		Group: "workers", Consumer: consumer, Streams: []string{"jobs", ">"}, Count: 1, Block: -1,
	}).Result()
	if err != nil || len(res[0].Messages) != 1 {
		t.Fatalf("deliver to %s: %v %v", consumer, res, err)
	}
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestProcessesQueuedJob(t *testing.T) {
	e := newTestEnv(t, nil)
	e.queue(t, "a1", "hello")

	e.next(t)

	if got := e.field("a1", "status"); got != "done" {
		t.Errorf("status = %q, want done", got)
	}
	if got := e.field("a1", "result"); got != sha("hello") {
		t.Errorf("result = %q, want sha256 of the input", got)
	}
	if got := e.field("a1", "attempts"); got != "1" {
		t.Errorf("attempts = %q, want 1", got)
	}
	if e.field("a1", "finished_at") == "" {
		t.Error("finished_at not recorded")
	}
	if ttl := e.mr.TTL(jobKey("a1")); ttl <= 0 {
		t.Error("job hash has no TTL")
	}
	if n := e.streamLen(t, "jobs"); n != 0 {
		t.Errorf("stream still holds %d entries, want 0", n)
	}
	if n := e.pending(t); n != 0 {
		t.Errorf("%d jobs still pending, want 0", n)
	}
}

func TestEmptyStreamIsNotAnError(t *testing.T) {
	e := newTestEnv(t, nil)
	e.next(t)
}

func TestMalformedJobIsDeadLettered(t *testing.T) {
	e := newTestEnv(t, nil)
	if _, err := e.mr.XAdd("jobs", "*", []string{"input", "no id"}); err != nil {
		t.Fatal(err)
	}
	e.queue(t, "b2", "good")

	e.next(t)
	e.next(t)

	if !strings.Contains(e.logs.String(), "dead-lettering malformed job") {
		t.Errorf("malformed job not logged; logs:\n%s", e.logs)
	}
	if n := e.streamLen(t, "jobs:dead"); n != 1 {
		t.Errorf("dead-letter stream holds %d entries, want 1", n)
	}
	if got := e.field("b2", "status"); got != "done" {
		t.Errorf("the good job after the bad one has status %q, want done", got)
	}
	if n := e.pending(t); n != 0 {
		t.Errorf("%d jobs still pending, want 0", n)
	}
}

func TestFailedJobIsRetried(t *testing.T) {
	calls := 0
	e := newTestEnv(t, func(context.Context, string) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("boom")
		}
		return "ok", nil
	})
	e.queue(t, "c3", "x")

	e.next(t)
	if got := e.field("c3", "status"); got != "retrying" {
		t.Fatalf("after a failure, status = %q, want retrying", got)
	}
	if got := e.field("c3", "last_error"); got != "boom" {
		t.Errorf("last_error = %q, want boom", got)
	}
	if n := e.pending(t); n != 1 {
		t.Errorf("the failed job is not pending (%d pending)", n)
	}

	// Not yet: the retry waits for RetryAfter.
	e.advance(testRetryAfter - time.Second)
	e.next(t)
	if calls != 1 {
		t.Fatalf("retried after %d calls, before RetryAfter passed", calls)
	}

	e.advance(time.Second)
	e.next(t)
	if got := e.field("c3", "status"); got != "done" {
		t.Errorf("after the retry, status = %q, want done", got)
	}
	if got := e.field("c3", "attempts"); got != "2" {
		t.Errorf("attempts = %q, want 2", got)
	}
	if n := e.pending(t); n != 0 {
		t.Errorf("%d jobs still pending, want 0", n)
	}
}

func TestJobIsDeadLetteredAfterMaxAttempts(t *testing.T) {
	calls := 0
	e := newTestEnv(t, func(context.Context, string) (string, error) {
		calls++
		return "", errors.New("boom")
	})
	e.queue(t, "d4", "x")

	for range 3 {
		e.next(t)
		e.advance(testRetryAfter)
	}
	e.next(t) // nothing left to retry

	if calls != 3 {
		t.Errorf("tried %d times, want 3", calls)
	}
	if got := e.field("d4", "status"); got != "failed" {
		t.Errorf("status = %q, want failed", got)
	}
	if got := e.field("d4", "attempts"); got != "3" {
		t.Errorf("attempts = %q, want 3", got)
	}
	if got := e.field("d4", "error"); got != "boom" {
		t.Errorf("error = %q, want boom", got)
	}
	dead, err := e.w.rdb.XRange(t.Context(), "jobs:dead", "-", "+").Result()
	if err != nil || len(dead) != 1 || dead[0].Values["id"] != "d4" {
		t.Errorf("dead-letter stream = %v (err %v), want the d4 job", dead, err)
	}
	if n := e.streamLen(t, "jobs"); n != 0 {
		t.Errorf("stream still holds %d entries, want 0", n)
	}
	if n := e.pending(t); n != 0 {
		t.Errorf("%d jobs still pending, want 0", n)
	}
}

func TestJobOfCrashedWorkerIsReclaimed(t *testing.T) {
	e := newTestEnv(t, nil)
	e.queue(t, "e5", "hello")
	e.deliverTo(t, "crashed-worker")
	e.mr.HSet(jobKey("e5"), "attempts", "1", "status", "processing")

	e.next(t)
	if got := e.field("e5", "status"); got != "processing" {
		t.Fatalf("took the job before RetryAfter passed (status %q)", got)
	}

	e.advance(testRetryAfter)
	e.next(t)
	if got := e.field("e5", "status"); got != "done" {
		t.Errorf("status = %q, want done", got)
	}
	if got := e.field("e5", "attempts"); got != "2" {
		t.Errorf("attempts = %q, want 2", got)
	}
}

func TestJobThatKeepsKillingWorkersIsDeadLettered(t *testing.T) {
	called := false
	e := newTestEnv(t, func(context.Context, string) (string, error) {
		called = true
		return "ok", nil
	})
	e.queue(t, "f6", "x")
	// Three attempts started and none finished.
	e.deliverTo(t, "crashed-worker")
	e.mr.HSet(jobKey("f6"), "attempts", "3", "status", "processing")

	e.advance(testRetryAfter)
	e.next(t)

	if called {
		t.Error("a job with no attempts left was run again")
	}
	if got := e.field("f6", "status"); got != "failed" {
		t.Errorf("status = %q, want failed", got)
	}
	if got := e.field("f6", "attempts"); got != "3" {
		t.Errorf("attempts = %q, want 3", got)
	}
	if n := e.streamLen(t, "jobs:dead"); n != 1 {
		t.Errorf("dead-letter stream holds %d entries, want 1", n)
	}
}

func TestValkeyUnreachableIsAnError(t *testing.T) {
	e := newTestEnv(t, nil)
	e.mr.Close()
	if err := e.w.next(t.Context()); err == nil {
		t.Error("next returned nil with Valkey down")
	}
}

func TestRunConsumesUntilCancelled(t *testing.T) {
	e := newTestEnv(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { e.w.run(ctx) })

	e.queue(t, "g7", "x")
	waitFor(t, func() bool { return e.field("g7", "status") == "done" })

	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return after cancel")
	}
}

// Valkey keeps no data across restarts here, so the worker must recreate the
// consumer group as well as reconnect.
func TestRunRecoversWhenValkeyRestartsEmpty(t *testing.T) {
	e := newTestEnv(t, nil)
	addr := e.mr.Addr()
	e.mr.Close()

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { e.w.run(ctx) })
	t.Cleanup(func() { cancel(); wg.Wait() })
	waitFor(t, func() bool { return strings.Contains(e.logs.String(), "valkey unavailable, retrying") })

	fresh := miniredis.NewMiniRedis()
	if err := fresh.StartAddr(addr); err != nil {
		t.Fatalf("start miniredis on %s: %v", addr, err)
	}
	t.Cleanup(fresh.Close)
	fresh.HSet(jobKey("h8"), "status", "queued")
	if _, err := fresh.XAdd("jobs", "*", []string{"id", "h8", "input", "x"}); err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool { return fresh.HGet(jobKey("h8"), "status") == "done" })
	if !strings.Contains(e.logs.String(), "consumer group missing") {
		t.Errorf("group was not recreated; logs:\n%s", e.logs)
	}
}

func TestLeaveGroup(t *testing.T) {
	failing := true
	e := newTestEnv(t, func(context.Context, string) (string, error) {
		if failing {
			return "", errors.New("boom")
		}
		return "ok", nil
	})
	consumers := func() int {
		c, err := e.w.rdb.XInfoConsumers(t.Context(), "jobs", "workers").Result()
		if err != nil {
			t.Fatal(err)
		}
		return len(c)
	}

	// A worker that still owns a pending job must stay, or the job is stranded.
	e.queue(t, "i9", "x")
	e.next(t)
	e.w.leaveGroup(t.Context())
	if consumers() != 1 {
		t.Fatal("left the group while owning a pending job")
	}

	failing = false
	e.advance(testRetryAfter)
	e.next(t)
	e.w.leaveGroup(t.Context())
	if n := consumers(); n != 0 {
		t.Errorf("%d consumers left in the group, want 0", n)
	}
}

func TestProbes(t *testing.T) {
	e := newTestEnv(t, nil)
	h := probes(e.w.rdb, e.w.log)
	get := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		return rec.Code
	}

	if get("/healthz") != http.StatusOK || get("/readyz") != http.StatusOK {
		t.Error("probes not OK with Valkey up")
	}
	e.mr.Close()
	if get("/healthz") != http.StatusOK {
		t.Error("liveness must not depend on Valkey")
	}
	if get("/readyz") != http.StatusServiceUnavailable {
		t.Error("readiness should fail with Valkey down")
	}
}

func TestConfigFromEnv(t *testing.T) {
	cfg, err := configFromEnv()
	if err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	if cfg.QueueName != "jobs" || cfg.ConsumerGroup != "workers" || cfg.MaxAttempts != 3 ||
		cfg.RetryAfter != 15*time.Second || cfg.WorkDuration != 2*time.Second || cfg.FailRate != 0 {
		t.Errorf("unexpected defaults %+v", cfg)
	}

	for name, env := range map[string][2]string{
		"bad duration":             {"WORK_DURATION", "soon"},
		"retry not after the work": {"RETRY_AFTER", "1s"},
		"zero attempts":            {"MAX_ATTEMPTS", "0"},
		"fail rate above 1":        {"FAIL_RATE", "1.5"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(env[0], env[1])
			if _, err := configFromEnv(); err == nil {
				t.Errorf("%s=%s was accepted", env[0], env[1])
			}
		})
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// syncBuffer is a bytes.Buffer that is safe to log to from the worker goroutine
// while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
