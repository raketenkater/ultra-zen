package proxy

import (
	"io"
	"strings"
	"testing"
	"time"
)

// TestPeekPrefixStopsAtFirstStreamLine is the regression guard for the
// 6-second time-to-first-byte defect: the peek used to demand a full 64 KiB
// (io.ReadFull) before the proxy wrote anything, so a gateway that ended with
// [DONE] and held the socket open blocked the whole turn.
func TestPeekPrefixStopsAtFirstStreamLine(t *testing.T) {
	// A reader that yields one real SSE line and then blocks forever, exactly
	// like a backend holding the connection open after the turn is done. Note
	// this must be ONE reader: io.MultiReader would eagerly advance to the
	// blocking reader inside the same Read call, which is not how a socket
	// behaves and would make the test blame peekPrefix for its own model.
	line := ": keep-alive\ndata: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	var served bool
	r := readerFunc(func(p []byte) (int, error) {
		if !served {
			served = true
			return copy(p, line), nil
		}
		<-block // the backend holds the socket open from here on
		return 0, io.EOF
	})

	done := make(chan []byte, 1)
	go func() { done <- peekPrefix(r) }()

	select {
	case prefix := <-done:
		if !strings.Contains(string(prefix), "data:") {
			t.Fatalf("prefix %q does not contain the stream line", prefix)
		}
		if len(prefix) > 8*1024 {
			t.Fatalf("peek buffered %d bytes on a stream; it must stop at the first line", len(prefix))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peekPrefix blocked waiting for a full buffer on a held-open stream")
	}
}

// TestPeekPrefixDecidesErrorBody verifies a JSON error body is classified
// without waiting for the stream to end.
func TestPeekPrefixDecidesErrorBody(t *testing.T) {
	body := `{"error":{"type":"usage_limit_reached","resets_in_seconds":11881}}`
	prefix := peekPrefix(strings.NewReader(body))
	if classifyUpstreamBody(prefix) != bodyError {
		t.Fatalf("error body classified as %d, want bodyError", classifyUpstreamBody(prefix))
	}
	// The prefix must be the complete body so the rewind replays it verbatim.
	if string(prefix) != body {
		t.Fatalf("prefix %q, want the full body %q", prefix, body)
	}
}

// TestPeekPrefixDecidesDegenerateBody verifies an empty-choices 200 is caught.
func TestPeekPrefixDecidesDegenerateBody(t *testing.T) {
	body := `{"id":"x","choices":[]}`
	if got := classifyUpstreamBody(peekPrefix(strings.NewReader(body))); got != bodyDegenerate {
		t.Fatalf("empty-choices body classified as %d, want bodyDegenerate", got)
	}
}

// TestRewindPeekedReplaysAndCloses verifies the rewound body returns the peeked
// bytes and still closes the original reader (the connection leak fix).
func TestRewindPeekedReplaysAndCloses(t *testing.T) {
	rc := &closeRecorder{Reader: strings.NewReader("world")}
	body := rewindPeeked(rc, []byte("hello "))
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world" {
		t.Fatalf("replayed %q, want %q", got, "hello world")
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if !rc.closed {
		t.Fatal("Close did not reach the underlying body: the upstream connection would leak")
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }
