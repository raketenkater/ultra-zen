package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Upstream emits 3 SSE chunks with 300ms gaps, total well under 64KB.
func TestVerifyPeekBuffersStream(t *testing.T) {
	var upFirstWrite int64 = -1
	start := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		for i := 0; i < 3; i++ {
			if i == 0 {
				atomic.StoreInt64(&upFirstWrite, int64(time.Since(start)))
			}
			fmt.Fprintf(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part%d\"}}]}\n\n", i)
			fl.Flush()
			if i < 2 {
				time.Sleep(300 * time.Millisecond)
			}
		}
		fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()

	srv := New(Config{BaseURL: up.URL, APIKey: "k", Model: "m", Port: 0})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}

	body := `{"model":"m","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.BaseURL()+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	t0 := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	tHeaders := time.Since(t0)

	br := bufio.NewReader(resp.Body)
	firstLine := ""
	firstLineAt := time.Duration(0)
	for {
		line, err := br.ReadString('\n')
		if line != "" && strings.TrimSpace(line) != "" {
			firstLine = strings.TrimSpace(line)
			firstLineAt = time.Since(t0)
			break
		}
		if err != nil {
			break
		}
	}
	t.Logf("headers at %v; upstream first write at %v; proxy first body line at %v: %q",
		tHeaders, time.Duration(atomic.LoadInt64(&upFirstWrite)), firstLineAt, firstLine)
	// The proxy must relay the first upstream line promptly. It previously
	// buffered the entire stream (io.ReadFull for 64 KiB) before writing
	// anything, delaying the first byte by seconds on a live turn.
	if firstLineAt > 500*time.Millisecond {
		t.Fatalf("proxy buffered the stream: first body line at %v (want <=500ms)", firstLineAt)
	}
}

// A gateway that sends a PARTIAL line (no newline) and then stalls is the
// documented domain of streamIdleTimeout: the relay cannot act on an incomplete
// line, so its only correct behaviour is to abort once the inter-chunk deadline
// passes, emitting an Anthropic error event instead of hanging the turn. This
// shrinks the watchdog (it is a var for exactly this reason) and asserts the
// abort happens rather than measuring an arbitrary 2.5s wall-clock window.
func TestVerifyPeekHoldsPartialLine(t *testing.T) {
	prev := streamIdleTimeout
	streamIdleTimeout = 300 * time.Millisecond
	defer func() { streamIdleTimeout = prev }()

	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":")
		w.(http.Flusher).Flush()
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
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.BaseURL()+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	type result struct {
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, readErr := io.ReadAll(resp.Body)
		done <- result{body: string(b), err: readErr}
	}()
	select {
	case r := <-done:
		// The relay must have terminated (not hung) and, having already sent
		// headers, told the client the turn failed via an SSE error event.
		if !strings.Contains(r.body, "error") {
			t.Fatalf("relay ended without an error event after the idle abort: %q (err=%v)", r.body, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("HANG: the idle watchdog never fired for a partial line followed by silence")
	}
}
