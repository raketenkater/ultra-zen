package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Probe A: non-streaming turn (peek completes via EOF). After the turn, does
// the upstream request context get cancelled even though the deferred Close
// wrapped the body in io.NopCloser?
func TestZZProbeUpstreamCtxCancelNonStream(t *testing.T) {
	cancelled := make(chan time.Duration, 1)
	start := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		// Observe cancellation from a separate goroutine: r.Context() is only
		// cancelled once ServeHTTP returns, so blocking on it inside the
		// handler self-deadlocks (no EOF ever reaches the proxy's peek).
		go func() {
			<-r.Context().Done()
			cancelled <- time.Since(start)
		}()
		t.Logf("upstream: handler returning, body delivered")
	}))
	defer up.Close()

	srv := New(Config{BaseURL: up.URL, APIKey: "k", Model: "m", Port: 0})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"m","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.BaseURL()+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	t.Logf("turn done: status=%d bytes=%d", resp.StatusCode, len(b))
	select {
	case d := <-cancelled:
		t.Logf("UPSTREAM CTX CANCELLED %v after start", d)
	case <-time.After(3 * time.Second):
		t.Logf("UPSTREAM CTX NOT CANCELLED within 3s")
	}
}

// Probe C: streaming turn, SSE body LARGER than the 64KiB peek, ending in
// [DONE]. Confirms the peek returns once 64KiB arrives and the relay starts;
// then whether the upstream ctx is cancelled after the turn.
func TestZZProbePeekLargeStream(t *testing.T) {
	cancelled := make(chan time.Duration, 1)
	start := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		// 80 KiB of content chunks, then [DONE].
		pad := strings.Repeat("a", 4000)
		for i := 0; i < 20; i++ {
			io.WriteString(w, `data: {"id":"x","choices":[{"index":0,"delta":{"content":"`+pad+`"},"finish_reason":null}]}`+"\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
		go func() {
			<-r.Context().Done()
			cancelled <- time.Since(start)
		}()
	}))
	defer up.Close()

	srv := New(Config{BaseURL: up.URL, APIKey: "k", Model: "m", Port: 0})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"m","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.BaseURL()+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	t.Logf("turn done: status=%d bytes=%d", resp.StatusCode, len(b))
	select {
	case d := <-cancelled:
		t.Logf("UPSTREAM CTX CANCELLED %v after start", d)
	case <-time.After(3 * time.Second):
		t.Logf("UPSTREAM CTX NOT CANCELLED within 3s")
	}
}

// Probe D: streaming turn, SSE body SMALLER than 64KiB and the upstream keeps
// the connection open after [DONE]. Is the client's turn blocked in the peek?
func TestZZProbePeekSmallStreamHeldOpen(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		io.WriteString(w, `data: {"id":"x","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)

	srv := New(Config{BaseURL: up.URL, APIKey: "k", Model: "m", Port: 0})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"m","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	start := time.Now()
	type res struct {
		status int
		n      int
		hdr    time.Duration
	}
	done := make(chan res, 1)
	go func() {
		r, err := http.Post(srv.BaseURL()+"/v1/messages", "application/json", strings.NewReader(body))
		if err != nil {
			done <- res{status: -1}
			return
		}
		hdr := time.Since(start)
		b, _ := io.ReadAll(r.Body)
		done <- res{status: r.StatusCode, n: len(b), hdr: hdr}
		r.Body.Close()
	}()
	select {
	case r := <-done:
		t.Logf("turn done status=%d bytes=%d hdrs_after=%v", r.status, r.n, r.hdr)
	case <-time.After(4 * time.Second):
		t.Fatalf("turn blocked >4s with a small SSE body held open after [DONE]: the peek waits for 64KiB/EOF instead of classifying on the first data line")
	}
}
