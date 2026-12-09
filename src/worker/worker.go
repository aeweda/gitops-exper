package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Jobs arrive on a Valkey stream that the workers read through one consumer
// group. A job stays in the group's pending list until a worker acknowledges
// it, so delivery is at-least-once:
//
//   - success: the result is recorded and the entry acknowledged and deleted,
//     all in one transaction.
//   - failure: the entry stays pending. Once it has been idle for retryAfter,
//     any worker claims it with XAUTOCLAIM and tries again.
//   - worker crash: same as a failure, so another worker picks the job up.
//   - maxAttempts reached: the job moves to the dead-letter stream
//     (<stream>:dead) and its status becomes "failed".
//
// Attempts are counted in the job hash, so they survive worker restarts and
// the api can show them.

const (
	// jobTTL matches the api: a job and its result stay readable for a day.
	jobTTL = 24 * time.Hour
	// maxBlock caps how long one XREADGROUP waits for new jobs. It also bounds
	// shutdown time and how often stale jobs are checked for.
	maxBlock = 5 * time.Second
	// deadLetterMaxLen roughly caps the dead-letter stream.
	deadLetterMaxLen = 1000
	minBackoff       = 500 * time.Millisecond
	maxBackoff       = 10 * time.Second
)

func jobKey(id string) string { return "job:" + id }

// processFunc does the actual work for one job input.
type processFunc func(ctx context.Context, input string) (string, error)

type worker struct {
	rdb         *redis.Client
	stream      string
	group       string
	consumer    string
	maxAttempts int64
	retryAfter  time.Duration
	block       time.Duration
	process     processFunc
	log         *slog.Logger
	claimCursor string
}

func newWorker(rdb *redis.Client, cfg config, consumer string, process processFunc, logger *slog.Logger) *worker {
	return &worker{
		rdb:         rdb,
		stream:      cfg.QueueName,
		group:       cfg.ConsumerGroup,
		consumer:    consumer,
		maxAttempts: int64(cfg.MaxAttempts),
		retryAfter:  cfg.RetryAfter,
		block:       min(maxBlock, cfg.RetryAfter),
		process:     process,
		log:         logger.With("consumer", consumer),
		claimCursor: "0-0",
	}
}

func (w *worker) deadLetterStream() string { return w.stream + ":dead" }

// ensureGroup creates the stream and consumer group if they do not exist. The
// group starts at ID 0, so jobs queued before the first worker started are
// not skipped.
func (w *worker) ensureGroup(ctx context.Context) error {
	err := w.rdb.XGroupCreateMkStream(ctx, w.stream, w.group, "0").Err()
	if err != nil && !strings.HasPrefix(err.Error(), "BUSYGROUP") {
		return err
	}
	return nil
}

// run consumes jobs until ctx is cancelled. While Valkey is unreachable it
// retries with exponential backoff instead of exiting.
func (w *worker) run(ctx context.Context) {
	backoff := minBackoff
	for ctx.Err() == nil {
		err := w.next(ctx)
		if err == nil {
			backoff = minBackoff
			continue
		}
		if ctx.Err() != nil {
			return
		}
		// Valkey keeps no data across restarts here, so the group can vanish.
		if strings.HasPrefix(err.Error(), "NOGROUP") {
			w.log.Warn("consumer group missing, creating it", "group", w.group)
			if err = w.ensureGroup(ctx); err == nil {
				continue
			}
		}
		w.log.Warn("valkey unavailable, retrying", "err", err, "retry_in", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// next handles at most one job: a stale pending one first (a retry, or the
// job of a worker that died), otherwise a new one. It returns an error only
// when Valkey cannot be reached or the group is missing.
func (w *worker) next(ctx context.Context) error {
	msg, err := w.claimStale(ctx)
	if err != nil {
		return err
	}
	if msg == nil {
		if msg, err = w.readNew(ctx); err != nil {
			return err
		}
	}
	if msg == nil {
		return nil
	}
	// The job is ours now, so finish it even if shutdown has started.
	w.handle(context.WithoutCancel(ctx), *msg)
	return nil
}

func (w *worker) claimStale(ctx context.Context) (*redis.XMessage, error) {
	msgs, cursor, err := w.rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   w.stream,
		Group:    w.group,
		Consumer: w.consumer,
		MinIdle:  w.retryAfter,
		Start:    w.claimCursor,
		Count:    1,
	}).Result()
	if err != nil {
		return nil, err
	}
	w.claimCursor = cursor // walk the pending list across calls; "0-0" restarts it
	if len(msgs) == 0 {
		return nil, nil
	}
	return &msgs[0], nil
}

func (w *worker) readNew(ctx context.Context) (*redis.XMessage, error) {
	res, err := w.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    w.group,
		Consumer: w.consumer,
		Streams:  []string{w.stream, ">"},
		Count:    1,
		Block:    w.block,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(res) == 0 || len(res[0].Messages) == 0 {
		return nil, nil
	}
	return &res[0].Messages[0], nil
}

// handle runs one attempt of one job.
func (w *worker) handle(ctx context.Context, msg redis.XMessage) {
	id, _ := msg.Values["id"].(string)
	input, _ := msg.Values["input"].(string)
	if id == "" {
		w.log.Warn("dead-lettering malformed job", "entry", msg.ID, "values", fmt.Sprint(msg.Values))
		w.deadLetter(ctx, msg.ID, "", input, 0, "malformed job: no id")
		return
	}

	log := w.log.With("job_id", id, "entry", msg.ID)
	key := jobKey(id)
	var attempts *redis.IntCmd
	_, err := w.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		attempts = p.HIncrBy(ctx, key, "attempts", 1)
		p.HSet(ctx, key, "status", "processing")
		return nil
	})
	if err != nil {
		log.Warn("could not start job; it stays pending and will be retried", "err", err)
		return
	}
	attempt := attempts.Val()

	// More attempts than allowed means the last one never finished: its worker
	// died, perhaps because of this very job. Do not try again.
	if attempt > w.maxAttempts {
		log.Error("job exhausted its attempts without finishing; dead-lettering it", "attempts", w.maxAttempts)
		w.deadLetter(ctx, msg.ID, id, input, w.maxAttempts, "worker stopped during the last attempt")
		return
	}

	start := time.Now()
	result, err := w.process(ctx, input)
	if err != nil {
		if attempt >= w.maxAttempts {
			log.Error("job failed on its last attempt; dead-lettering it", "attempt", attempt, "err", err)
			w.deadLetter(ctx, msg.ID, id, input, attempt, err.Error())
			return
		}
		log.Warn("job failed; it will be retried", "attempt", attempt, "max_attempts", w.maxAttempts,
			"retry_after", w.retryAfter.String(), "err", err)
		if err := w.rdb.HSet(ctx, key, "status", "retrying", "last_error", err.Error()).Err(); err != nil {
			log.Warn("could not mark job as retrying", "err", err)
		}
		return
	}

	err = w.complete(ctx, msg.ID, func(p redis.Pipeliner) {
		p.HSet(ctx, key, "status", "done", "result", result, "finished_at", time.Now().UTC().Format(time.RFC3339))
		p.Expire(ctx, key, jobTTL)
	})
	if err != nil {
		log.Error("could not record the result; the job will be retried", "err", err)
		return
	}
	log.Info("job done", "attempt", attempt, "duration_ms", time.Since(start).Milliseconds())
}

// deadLetter parks a job on the dead-letter stream and marks it failed.
func (w *worker) deadLetter(ctx context.Context, entryID, id, input string, attempts int64, reason string) {
	err := w.complete(ctx, entryID, func(p redis.Pipeliner) {
		p.XAdd(ctx, &redis.XAddArgs{
			Stream: w.deadLetterStream(),
			MaxLen: deadLetterMaxLen,
			Approx: true,
			Values: []any{"id", id, "input", input, "error", reason, "entry", entryID},
		})
		if id != "" {
			key := jobKey(id)
			p.HSet(ctx, key, "status", "failed", "error", reason, "attempts", attempts,
				"finished_at", time.Now().UTC().Format(time.RFC3339))
			p.Expire(ctx, key, jobTTL)
		}
	})
	if err != nil {
		w.log.Error("could not dead-letter job; it stays pending", "entry", entryID, "err", err)
	}
}

// complete runs the final writes for a job and removes it from the stream in
// one transaction: either all of it happens, or the job stays pending.
func (w *worker) complete(ctx context.Context, entryID string, writes func(redis.Pipeliner)) error {
	_, err := w.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		writes(p)
		p.XAck(ctx, w.stream, w.group, entryID)
		p.XDel(ctx, w.stream, entryID)
		return nil
	})
	return err
}

// leaveGroup removes this worker from the consumer group on shutdown, so
// scale-downs do not pile up dead consumers. It stays if it still owns pending
// jobs: deleting it would make them unclaimable.
func (w *worker) leaveGroup(ctx context.Context) {
	pending, err := w.rdb.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: w.stream, Group: w.group, Start: "-", End: "+", Count: 1, Consumer: w.consumer,
	}).Result()
	if err != nil || len(pending) > 0 {
		return
	}
	if err := w.rdb.XGroupDelConsumer(ctx, w.stream, w.group, w.consumer).Err(); err != nil {
		w.log.Warn("could not leave the consumer group", "err", err)
	}
}

// simulatedWork sleeps for work, then returns the SHA-256 of the input. With
// failRate > 0 it fails that share of attempts, to demonstrate retries.
func simulatedWork(work time.Duration, failRate float64) processFunc {
	return func(ctx context.Context, input string) (string, error) {
		select {
		case <-time.After(work):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if failRate > 0 && rand.Float64() < failRate { //nolint:gosec // simulated failures need no crypto randomness
			return "", errors.New("simulated failure (FAIL_RATE)")
		}
		sum := sha256.Sum256([]byte(input))
		return hex.EncodeToString(sum[:]), nil
	}
}

// probes serves the liveness and readiness endpoints.
func probes(rdb *redis.Client, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := rdb.Ping(ctx).Err(); err != nil {
			logger.Warn("not ready: valkey unreachable", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "error": "valkey unreachable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	return mux
}
