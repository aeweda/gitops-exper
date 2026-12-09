package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestHandler(t *testing.T, upstream string) http.Handler {
	t.Helper()
	h, err := newHandler(config{Env: "staging", APIUpstream: upstream}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	return h
}

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body)))
	return rec
}

func TestServesThePage(t *testing.T) {
	h := newTestHandler(t, "http://127.0.0.1:1")

	rec := do(t, h, http.MethodGet, "/", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>gitops-lab</title>") {
		t.Fatalf("GET / = %d %.80q", rec.Code, rec.Body)
	}
	for name, want := range map[string]string{
		"X-App-Env":               "staging",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'self'; frame-ancestors 'none'",
	} {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	for path, contentType := range map[string]string{"/app.js": "text/javascript", "/style.css": "text/css"} {
		rec := do(t, h, http.MethodGet, path, "")
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), contentType) {
			t.Errorf("GET %s = %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	if rec := do(t, h, http.MethodGet, "/nope.html", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET /nope.html = %d, want 404", rec.Code)
	}
}

func TestEnvJSONAndProbes(t *testing.T) {
	h := newTestHandler(t, "http://127.0.0.1:1")

	rec := do(t, h, http.MethodGet, "/env.json", "")
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["env"] != "staging" || body["version"] == "" {
		t.Errorf("GET /env.json = %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		if rec := do(t, h, http.MethodGet, path, ""); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
}

func TestProxiesAPIWithoutPrefix(t *testing.T) {
	type seen struct{ method, path, body, forwardedFor string }
	var got seen
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = seen{r.Method, r.URL.Path, string(body), r.Header.Get("X-Forwarded-For")}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"id":"abc","status":"queued"}`)
	}))
	defer api.Close()
	h := newTestHandler(t, api.URL)

	rec := do(t, h, http.MethodPost, "/api/jobs", `{"input":"hello"}`)

	if rec.Code != http.StatusAccepted || rec.Body.String() != `{"id":"abc","status":"queued"}` {
		t.Errorf("POST /api/jobs = %d %s", rec.Code, rec.Body)
	}
	if got.method != http.MethodPost || got.path != "/jobs" || got.body != `{"input":"hello"}` {
		t.Errorf("api saw %+v, want POST /jobs with the body", got)
	}
	if got.forwardedFor == "" {
		t.Error("X-Forwarded-For not set")
	}
	if rec.Header().Get("X-App-Env") != "staging" {
		t.Error("security headers missing on proxied responses")
	}

	if do(t, h, http.MethodGet, "/api/jobs/abc", ""); got.method != http.MethodGet || got.path != "/jobs/abc" {
		t.Errorf("api saw %+v, want GET /jobs/abc", got)
	}
}

func TestAPIUnreachable(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	url := api.URL
	api.Close() // nothing listens there any more
	h := newTestHandler(t, url)

	rec := do(t, h, http.MethodGet, "/api/version", "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "api unreachable") {
		t.Errorf("GET /api/version = %d %s, want 502 api unreachable", rec.Code, rec.Body)
	}
	// The page itself must keep working.
	if rec := do(t, h, http.MethodGet, "/", ""); rec.Code != http.StatusOK {
		t.Errorf("GET / = %d with the api down", rec.Code)
	}
}

func TestRejectsOtherMethods(t *testing.T) {
	h := newTestHandler(t, "http://127.0.0.1:1")
	for _, path := range []string{"/", "/api/jobs"} {
		if rec := do(t, h, http.MethodDelete, path, ""); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("DELETE %s = %d, want 405", path, rec.Code)
		}
	}
}

func TestInvalidUpstream(t *testing.T) {
	for _, upstream := range []string{"api:8080", "ftp://api", "http://", "://bad"} {
		if _, err := newHandler(config{APIUpstream: upstream}, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
			t.Errorf("API_UPSTREAM=%q was accepted", upstream)
		}
	}
}

// A chat answer must reach the browser while the api is still writing it.
func TestChatStreamsThrough(t *testing.T) {
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer api.Close()
	web := httptest.NewServer(newTestHandler(t, api.URL))
	defer web.Close()
	defer close(release)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, web.URL+"/api/chat", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/chat: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	first := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "data: first\n\n" {
		t.Fatalf("first chunk = %q, %v", first, err)
	}
}
