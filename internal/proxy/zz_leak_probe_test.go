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

// Probe A: does an upstream whose body is NOT closed (because the peek wrapped
// it in io.NopCloser) see its request context cancelled promptly after the
// proxy turn finishes?
func TestZZProbeUpstreamCtxCancel(t *testing.T) {
	cancelled := make(chan time.Duration, 1)
	start := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n")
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
	t.Logf("client response: %d bytes, status %d", len(b), resp.StatusCode)

	select {
	case d := <-cancelled:
		t.Logf("UPSTREAM CTX CANCELLED at %v (turn finished at ~this point)", d)
	case <-time.After(5 * time.Second):
		t.Logf("UPSTREAM CTX NEVER CANCELLED within 5s")
	}
}

// Probe B: codex/responses path where the backend sends response.completed and
// then keeps the SSE connection open. Does the proxy turn complete promptly,
// or is it gated on backend close / idle timeout?
func TestZZProbeResponsesCompletedNoEOF(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n")
		fl.Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)

	srv := New(Config{BaseURL: up.URL, APIKey: "k", Model: "m", Port: 0, Provider: "codex", Kind: UpstreamResponses})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"m","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	start := time.Now()
	done := make(chan struct{})
	var status int
	var n int
	go func() {
		resp, err := http.Post(srv.BaseURL()+"/v1/messages", "application/json", strings.NewReader(body))
		if err != nil {
			t.Logf("post err: %v", err)
			close(done)
			return
		}
		status = resp.StatusCode
		b, _ := io.ReadAll(resp.Body)
		n = len(b)
		resp.Body.Close()
		close(done)
	}()
	select {
	case <-done:
		t.Logf("turn completed in %v status=%d bytes=%d", time.Since(start), status, n)
	case <-time.After(4 * time.Second):
		t.Fatalf("turn blocked >4s on the codex/Responses path: the proxy is gated on backend close instead of response.completed")
	}
}
