package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// jobTTL is how long a job and its result stay readable in Valkey.
	jobTTL = 24 * time.Hour
	// maxBodyBytes caps request bodies for /jobs and /chat.
	maxBodyBytes = 64 << 10
	readyTimeout = time.Second

	// A chat: at most maxChatMessages turns, and an answer of at most
	// maxChatTokens tokens, streamed for at most chatTimeout. The model may
	// queue a request while its slots are busy; chatHeaderTimeout bounds that
	// wait, below web's 60s.
	maxChatMessages   = 20
	maxChatTokens     = 256
	chatTimeout       = 2 * time.Minute
	chatHeaderTimeout = 50 * time.Second
	// maxModelErrorBytes caps the error body copied back from the model.
	maxModelErrorBytes = 64 << 10
	systemPrompt       = "You are a helpful assistant. Answer in a few sentences."
)

// A job is an entry with "id" and "input" fields on the QUEUE_NAME stream,
// which the workers read through a consumer group. Job state (status,
// attempts, result) lives in the hash at jobKey(id), written by both sides.
func jobKey(id string) string { return "job:" + id }

type server struct {
	cfg   config
	rdb   *redis.Client
	log   *slog.Logger
	model *http.Client
}

func newServer(cfg config, rdb *redis.Client, logger *slog.Logger) *server {
	return &server{
		cfg: cfg,
		rdb: rdb,
		log: logger,
		// No overall timeout: answers stream. chat bounds each request instead.
		model: &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			ResponseHeaderTimeout: chatHeaderTimeout,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
		}},
	}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("GET /version", s.version)
	mux.HandleFunc("POST /jobs", s.createJob)
	mux.HandleFunc("GET /jobs/{id}", s.getJob)
	mux.HandleFunc("POST /chat", s.chat)
	return s.logRequests(mux)
}

// healthz is the liveness probe: the process is up and serving HTTP.
func (s *server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// readyz is the readiness probe: the api is only useful while Valkey answers.
func (s *server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	if err := s.rdb.Ping(ctx).Err(); err != nil {
		s.log.Warn("not ready: valkey unreachable", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "error": "valkey unreachable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"service": "api", "version": version, "env": s.cfg.Env})
}

func (s *server) createJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Input string `json:"input"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, `body must be JSON like {"input": "some text"}`)
		return
	}
	if strings.TrimSpace(req.Input) == "" {
		writeError(w, http.StatusBadRequest, "input must not be empty")
		return
	}

	id := strings.ToLower(rand.Text())

	// One MULTI/EXEC: a worker never sees a job whose hash does not exist yet.
	ctx := r.Context()
	key := jobKey(id)
	_, err := s.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HSet(ctx, key, "status", "queued", "input", req.Input, "created_at", time.Now().UTC().Format(time.RFC3339))
		p.Expire(ctx, key, jobTTL)
		p.XAdd(ctx, &redis.XAddArgs{Stream: s.cfg.QueueName, Values: []any{"id", id, "input", req.Input}})
		return nil
	})
	if err != nil {
		s.log.Error("could not queue job", "err", err)
		writeError(w, http.StatusServiceUnavailable, "queue unavailable")
		return
	}

	s.log.Info("job queued", "job_id", id)
	w.Header().Set("Location", "/jobs/"+id)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id, "status": "queued"})
}

func (s *server) getJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if len(id) > 64 {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	fields, err := s.rdb.HGetAll(r.Context(), jobKey(id)).Result()
	if err != nil {
		s.log.Error("could not read job", "job_id", id, "err", err)
		writeError(w, http.StatusServiceUnavailable, "queue unavailable")
		return
	}
	if len(fields) == 0 {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	fields["id"] = id
	writeJSON(w, http.StatusOK, fields)
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chat sends a conversation to the model at MODEL_URL (an OpenAI-compatible
// server: llama.cpp in KServe) and streams its answer back as server-sent
// events. The api sets the system prompt and the answer's length, so a caller
// can only send user and assistant turns.
func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ModelURL == "" {
		writeError(w, http.StatusNotImplemented, "model serving is not configured: set MODEL_URL")
		return
	}
	var req struct {
		Messages []chatMessage `json:"messages"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, `body must be JSON like {"messages": [{"role": "user", "content": "hi"}]}`)
		return
	}
	if msg := checkConversation(req.Messages); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	body, err := json.Marshal(map[string]any{
		"messages":   append([]chatMessage{{Role: "system", Content: systemPrompt}}, req.Messages...),
		"max_tokens": maxChatTokens,
		"stream":     true,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not build the model request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), chatTimeout)
	defer cancel()
	url := strings.TrimRight(s.cfg.ModelURL, "/") + "/v1/chat/completions"
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		s.log.Error("invalid MODEL_URL", "err", err)
		writeError(w, http.StatusInternalServerError, "MODEL_URL is invalid")
		return
	}
	upstream.Header.Set("Content-Type", "application/json")

	resp, err := s.model.Do(upstream)
	if err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			s.log.Warn("model busy or slow", "err", err)
			writeError(w, http.StatusGatewayTimeout, "the model is busy: try again")
			return
		}
		s.log.Warn("model unreachable", "err", err)
		writeError(w, http.StatusBadGateway, "model unreachable")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		s.log.Warn("model refused the chat", "status", resp.StatusCode)
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, maxModelErrorBytes))
		return
	}

	// The answer may take longer than the server's WriteTimeout.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(chatTimeout))
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, 4<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return // the caller went away
			}
			_ = rc.Flush()
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				s.log.Warn("chat stream cut short", "err", readErr)
			}
			return
		}
	}
}

// checkConversation returns why a conversation is not acceptable, or "".
func checkConversation(messages []chatMessage) string {
	if len(messages) == 0 || len(messages) > maxChatMessages {
		return fmt.Sprintf("send 1 to %d messages", maxChatMessages)
	}
	for _, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			return `each message's role must be "user" or "assistant"`
		}
		if strings.TrimSpace(m.Content) == "" {
			return "messages must not be empty"
		}
	}
	if messages[len(messages)-1].Role != "user" {
		return "the last message must be the user's"
	}
	return ""
}

// logRequests logs every request except the probes, which would drown the rest.
func (s *server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController flush and extend deadlines through the
// recorder.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
