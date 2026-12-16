package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// switchTestServer builds a proxy with a primary and two selectable models,
// each pointing at its own stub gateway, and starts it.
func switchTestServer(t *testing.T) (*Server, map[string]*httptest.Server) {
	t.Helper()
	gateways := map[string]*httptest.Server{}
	for _, name := range []string{"primary", "glm", "kimi"} {
		name := name
		gateways[name] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"id":"r","choices":[{"message":{"role":"assistant","content":"` + name + `"}}]}`))
		}))
		t.Cleanup(gateways[name].Close)
	}
	cfg := Config{
		Provider: "opencode-go",
		BaseURL:  gateways["primary"].URL,
		APIKey:   "k",
		Model:    "deepseek-v4-flash",
		Upstreams: []Upstream{
			{Provider: "opencode-go", BaseURL: gateways["primary"].URL, APIKey: "k", Model: "deepseek-v4-flash"},
			{Provider: "saia", BaseURL: gateways["glm"].URL, APIKey: "k", Model: "glm-4.7"},
			{Provider: "groq", BaseURL: gateways["kimi"].URL, APIKey: "k", Model: "kimi-k2"},
		},
	}
	s := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return s, gateways
}

// switchReply mirrors what /v1/switch-model returns to `uz switch`.
type switchReply struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	BaseURL  string `json:"baseURL"`
}

// switchMux mounts the endpoints a switch test exercises, so RemoteAddr can be
// set per request (Start serves the same handlers on a real listener).
func switchMux(s *Server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", s.handleMessages)
	mux.HandleFunc("/v1/switch-model", s.handleSwitchModel)
	return mux
}

// serve issues a /v1/messages request through the real handler and returns
// the decoded reply text.
func serve(t *testing.T, s *Server, model string) string {
	t.Helper()
	body := `{"model":"` + model + `","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.handleMessages(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("model %q: status = %d, body=%s", model, rec.Code, rec.Body.String())
	}
	var out struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode reply %s: %v", rec.Body.String(), err)
	}
	if len(out.Content) == 0 {
		return ""
	}
	return out.Content[0].Text
}

// TestSwitchModelChangesWhoServesTurns is the whole point of the feature: after
// a switch, a turn that names the launch model (what Claude Code keeps sending
// when /model only saved a default) is served by the newly chosen model.
func TestSwitchModelChangesWhoServesTurns(t *testing.T) {
	s, _ := switchTestServer(t)
	if got := serve(t, s, "deepseek-v4-flash"); got != "primary" {
		t.Fatalf("launch model served by %q, want primary", got)
	}

	u, err := s.SwitchModel("glm-4.7")
	if err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if u.Provider != "saia" || u.Model != "glm-4.7" {
		t.Fatalf("switch resolved to %s/%s, want saia/glm-4.7", u.Provider, u.Model)
	}
	// Claude Code keeps sending its launch model id after /model saves a new
	// default, and that id is the old primary's spelling: it must now resolve
	// to the new primary, not pin the old one.
	if got := serve(t, s, "deepseek-v4-flash"); got != "glm" {
		t.Fatalf("after switch the launch id was served by %q, want glm", got)
	}
	if got := serve(t, s, ""); got != "glm" {
		t.Fatalf("empty model after switch served by %q, want glm", got)
	}

	// The advertised claude-prefixed spelling works too — that is what /model
	// sends when the user picks from the picker.
	advertised := ClaudeModelID("groq", "kimi-k2")
	if _, err := s.SwitchModel(advertised); err != nil {
		t.Fatalf("SwitchModel(%q): %v", advertised, err)
	}
	if got := serve(t, s, ""); got != "kimi" {
		t.Fatalf("after advertised-id switch served by %q, want kimi", got)
	}

	sw := s.LastModelSwitch()
	if sw == nil || sw.Model != "kimi-k2" || sw.Provider != "groq" || sw.Requested != advertised {
		t.Fatalf("LastModelSwitch = %+v", sw)
	}
}

// TestSwitchPrefersTheSessionsOwnProvider pins the ambiguity fix: a bare model
// id offered by more than one provider must mean the provider the user picked
// from (`uz --list` names it), not whichever registered the spelling later.
func TestSwitchPrefersTheSessionsOwnProvider(t *testing.T) {
	zen := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"r","choices":[{"message":{"role":"assistant","content":"zen"}}]}`))
	}))
	defer zen.Close()
	saia := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"r","choices":[{"message":{"role":"assistant","content":"saia"}}]}`))
	}))
	defer saia.Close()

	s := New(Config{
		Provider: "opencode-go",
		BaseURL:  zen.URL,
		APIKey:   "k",
		Model:    "deepseek-v4-flash",
		Upstreams: []Upstream{
			{Provider: "opencode-go", BaseURL: zen.URL, APIKey: "k", Model: "deepseek-v4-flash"},
			// saia registered after and also offers glm-5.3.
			{Provider: "saia", BaseURL: saia.URL, APIKey: "k", Model: "glm-5.3"},
			{Provider: "opencode-go", BaseURL: zen.URL, APIKey: "k", Model: "glm-5.3"},
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	u, err := s.SwitchModel("glm-5.3")
	if err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if u.Provider != "opencode-go" {
		t.Fatalf("bare glm-5.3 bound to %q, want the session's own provider opencode-go", u.Provider)
	}
	if got := serve(t, s, ""); got != "zen" {
		t.Fatalf("served by %q, want zen", got)
	}

	// A provider-qualified spelling still reaches the other provider — an
	// explicit pick is never overridden.
	if _, err := s.SwitchModel("saia/glm-5.3"); err != nil {
		t.Fatalf("SwitchModel(saia/glm-5.3): %v", err)
	}
	if got := serve(t, s, ""); got != "saia" {
		t.Fatalf("qualified pick served by %q, want saia", got)
	}
}

// TestSwitchModelRejectsUnreachableModel: a free-text /model pick nothing
// serves must be refused, leaving the session on its working model rather than
// binding every later turn to a route that cannot answer.
func TestSwitchModelRejectsUnreachableModel(t *testing.T) {
	s, _ := switchTestServer(t)
	if _, err := s.SwitchModel("no-such-model"); err == nil {
		t.Fatal("expected an error for an unknown model")
	}
	if s.LastModelSwitch() != nil {
		t.Fatal("a refused switch must not be recorded")
	}
	if got := serve(t, s, ""); got != "primary" {
		t.Fatalf("served by %q after refused switch, want primary", got)
	}
	if _, err := s.SwitchModel("claude-group-free"); err == nil {
		t.Fatal("expected an error for a group header")
	}
	if _, err := s.SwitchModel("  "); err == nil {
		t.Fatal("expected an error for an empty model")
	}
}

// TestSwitchModelEndpoint guards the HTTP surface `uz switch` uses: loopback
// only, POST only, and it reports what it bound.
func TestSwitchModelEndpoint(t *testing.T) {
	s, _ := switchTestServer(t)
	post := func(remote, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/switch-model", bytes.NewBufferString(body))
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		switchMux(s).ServeHTTP(rec, req)
		return rec
	}
	if rec := post("192.168.1.9:5555", `{"model":"glm-4.7"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback status = %d, want 403", rec.Code)
	}
	if rec := post("127.0.0.1:5555", `{"model":"nope"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown model status = %d, want 400", rec.Code)
	}
	rec := post("127.0.0.1:5555", `{"model":"glm-4.7"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var got switchReply
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "glm-4.7" || got.Provider != "saia" {
		t.Fatalf("reply = %+v", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/switch-model", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	rec2 := httptest.NewRecorder()
	switchMux(s).ServeHTTP(rec2, req)
	if rec2.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rec2.Code)
	}
}

// TestSwitchModelConcurrentWithRequests runs switches against in-flight turns:
// the route table and the primary config are mutated by the switch while the
// request path reads them, which is exactly where an unguarded map access
// would abort the process. Run with -race to make a regression loud.
func TestSwitchModelConcurrentWithRequests(t *testing.T) {
	s, _ := switchTestServer(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := `{"model":"deepseek-v4-flash","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
			req.RemoteAddr = "127.0.0.1:5555"
			switchMux(s).ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		id := "glm-4.7"
		if i%2 == 1 {
			id = "kimi-k2"
		}
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/switch-model", bytes.NewBufferString(`{"model":"`+id+`"}`))
			req.RemoteAddr = "127.0.0.1:5555"
			switchMux(s).ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	wg.Wait()
}
