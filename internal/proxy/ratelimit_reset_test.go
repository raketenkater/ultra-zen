package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// futureResetsAtBody builds a codex-shaped 429 whose ONLY reset signal is a
// resets_at unix timestamp some seconds in the future.
func futureResetsAtBody(t *testing.T, in time.Duration) string {
	t.Helper()
	at := time.Now().Add(in).Unix()
	return fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%d}}`, at)
}

// TestParseRateLimitReset covers both live 429 body shapes: the ChatGPT/codex
// backend nests the window under "error", while openrouter-style providers put
// it at the top level. Missing the nested form sent a 5-hour subscription
// window down the 5/15/60-minute strike ladder, re-probing a quota-limited
// account every few minutes.
func TestParseRateLimitReset(t *testing.T) {
	// The codex body as observed live on 2026-11-25.
	codexBody := `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached",` +
		`"plan_type":"plus","resets_at":1795645507,"eligible_promo":null,` +
		`"limit_window_minutes":300,"resets_in_seconds":8574}}`

	cases := []struct {
		name string
		body string
		want time.Duration
	}{
		{"codex nested resets_in_seconds", codexBody, 8574 * time.Second},
		{"nested reset_after_seconds", `{"error":{"reset_after_seconds":120}}`, 120 * time.Second},
		{"top-level resets_in_seconds", `{"resets_in_seconds":90,"resets_at":1}`, 90 * time.Second},
		{"top-level reset_after_seconds", `{"reset_after_seconds":45}`, 45 * time.Second},
		{"nested resets_at in the future", futureResetsAtBody(t, 600*time.Second), 600 * time.Second},
		{"nothing to read", `{"error":{"type":"rate_limit_error","message":"slow down"}}`, 0},
		{"not an object", `"nope"`, 0},
		{"empty", ``, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseRateLimitReset([]byte(c.body))
			// resets_at is a unix timestamp resolved against wall time, so allow
			// a couple of seconds of drift rather than pinning an exact value.
			if d := got - c.want; d < -5*time.Second || d > 5*time.Second {
				t.Fatalf("parseRateLimitReset(%s) = %s, want ~%s", c.body, got, c.want)
			}
		})
	}
}

// TestParseRateLimitResetPrefersCountdown: resets_in_seconds needs no clock
// agreement with the provider, so it wins over resets_at when both are present.
func TestParseRateLimitResetPrefersCountdown(t *testing.T) {
	body := `{"error":{"resets_in_seconds":600,"resets_at":1}}`
	if got := parseRateLimitReset([]byte(body)); got != 600*time.Second {
		t.Fatalf("got %s, want the 600s countdown over the stale timestamp", got)
	}
}

// TestParkRouteForWindowHonoursLongWindows: a provider-stated 5-hour quota
// window must park the route for that window (the old 16-minute cap re-probed
// a limited account eight times before it reset). A rotation pool is required:
// a single-route session has no route to rotate to, so its index is -1 and
// parking is deliberately a no-op there.
func TestParkRouteForWindowHonoursLongWindows(t *testing.T) {
	const window = 18000 // 5 hours, the codex plan window
	limited := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","resets_in_seconds":%d}}`, window)
	}
	a := httptest.NewServer(http.HandlerFunc(limited))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(limited))
	defer b.Close()

	clock := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	s := New(Config{Provider: "codex", BaseURL: a.URL, APIKey: "k", Model: "m", Port: 0,
		Fallbacks:        []Upstream{{Provider: "codex", BaseURL: b.URL, APIKey: "k", Model: "m2"}},
		RateLimitRetries: 0, RateLimitBackoff: time.Millisecond})
	s.now = func() time.Time { return clock }
	ctx := t.Context()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	body := `{"model":"m","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.handleMessages(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429, body=%s", rec.Code, rec.Body.String())
	}

	s.poolMu.Lock()
	parked := make([]time.Time, 0, len(s.parks))
	for _, p := range s.parks {
		parked = append(parked, p.until)
	}
	s.poolMu.Unlock()
	if len(parked) < 2 {
		t.Fatalf("only %d routes parked, want 2", len(parked))
	}
	want := clock.Add(window * time.Second)
	for i, p := range parked {
		if !p.Equal(want) {
			t.Fatalf("route %d parked until %s, want the body's window %s",
				i, p.Format(time.RFC3339), want.Format(time.RFC3339))
		}
	}
}

// TestParkRouteForWindowCapsAbsurdValues: a garbage timestamp must not park a
// route for weeks, otherwise a recovered account looks permanently dead.
func TestParkRouteForWindowCapsAbsurdValues(t *testing.T) {
	s := New(Config{Provider: "p", BaseURL: "http://127.0.0.1:0", APIKey: "k", Model: "m", Port: 0})
	u := s.primary()
	clock := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }

	s.parkRouteForWindow(u, 30*24*time.Hour)
	s.poolMu.Lock()
	p := s.parks[identifyUpstream(u)]
	s.poolMu.Unlock()
	if p == nil {
		t.Fatal("route was not parked")
	}
	if want := clock.Add(maxProviderParkWindow); !p.until.Equal(want) {
		t.Fatalf("parked until %s, want the %s ceiling", p.until, maxProviderParkWindow)
	}
}

// TestParseRetryAfterHeaderStillWins: the header is authoritative when present,
// so a body window must not override it.
func TestParseRetryAfterHeaderStillWins(t *testing.T) {
	if got := parseRetryAfter("120"); got != 120*time.Second {
		t.Fatalf("parseRetryAfter(120) = %s", got)
	}
}
