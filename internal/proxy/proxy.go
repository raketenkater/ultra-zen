package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/raketenkater/ultra-zen/internal/models"
	"github.com/raketenkater/ultra-zen/internal/session"
)

// Config holds the gateway target and credentials for the proxy.
type Config struct {
	Provider         string // provider name for the primary route
	BaseURL          string // e.g. https://opencode.ai/zen/go/v1
	APIKey           string
	Model            string        // the Zen model id to forward orchestrator requests to
	Kind             string        // primary route wire protocol ("" chat, "responses" for codex-sub)
	AccountID        string        // ChatGPT-Account-ID header for the codex-sub backend
	WorkerModel      string        // if set, background sub-agents use this cheaper model
	Fallbacks        []Upstream    // ordered free-model fallbacks; replaces worker routing when set
	OpenRouterRPM    int           // session-wide request pace for OpenRouter free models
	RateLimitRetries int           // full-pool retries after temporary 429s; zero uses the default
	RateLimitBackoff time.Duration // initial temporary-429 backoff; zero uses the default
	Port             int           // local listen port
	Models           []ModelInfo   // full model list advertised at /v1/models
	Upstreams        []Upstream    // every known upstream route (primary + fallbacks); maps /model ids to gateways
	// AllModels reorganizes /v1/models into per-provider free/paid sub-sections
	// (the --all-models flag). When false, the advertised list is byte-identical
	// to the legacy single-header-per-provider layout.
	AllModels     bool
	ContextLength int            // primary model's context window in tokens (0 = unknown); used to truncate over-limit requests
	OnUnavailable func(Upstream) // called after an explicit per-model access denial
	// SessionID is the stable per-conversation id forwarded to opencode Zen
	// gateways as x-opencode-session. Zen rejects requests without it (400
	// MissingSessionID) because it uses the id to pin a conversation to one
	// routing bucket for prompt-cache efficiency. Empty means "mint a fresh
	// UUID at New": one proxy instance serves exactly one Claude Code
	// conversation, so a per-instance id is stable for that conversation.
	SessionID string
}

// primaryUpstream returns the canonical Upstream for the primary route,
// carrying the wire protocol kind and ChatGPT account id.
func (c Config) primaryUpstream() Upstream {
	return Upstream{Provider: c.Provider, BaseURL: c.BaseURL, APIKey: c.APIKey, Model: c.Model, Kind: c.Kind, AccountID: c.AccountID, ContextLength: c.ContextLength}
}

// Upstream identifies one model and the endpoint/key that serves it. Fallbacks
// may live on a different gateway from the primary model, which lets a Zen free
// model rotate to an explicitly selected OpenRouter free model without
// restarting Claude Code.
type Upstream struct {
	Provider string
	BaseURL  string
	APIKey   string
	Model    string
	// Kind selects the upstream wire protocol. Empty / "" is the default
	// OpenAI Chat Completions path (all existing gateways). "responses" uses
	// the OpenAI Responses API (the ChatGPT subscription backend).
	Kind string
	// AccountID is the ChatGPT-Account-ID header for the codex-sub backend.
	AccountID string
	// ContextLength is the model's context window in tokens (0 = unknown). The
	// proxy uses it to truncate over-limit requests so a session that grew past
	// the wire limit can still make progress instead of hard-failing with a 400.
	ContextLength int
}

// Upstream kinds.
const (
	UpstreamChat      = ""          // OpenAI Chat Completions (default)
	UpstreamResponses = "responses" // OpenAI Responses API (codex-sub)
)

// ModelInfo is a minimal model entry for /v1/models advertising. Provider
// labels the owning provider so main.go can group the list; the /v1/models
// handler renders group headers as real selectable ids (Claude Code's picker
// has no non-selectable separator concept — verified against the installed
// CLI — so a header is a routing-neutral id whose display name carries the
// group title).
type ModelInfo struct {
	ID            string
	Name          string
	Provider      string // provider name, used to insert a group header before it
	ContextLength int    // model context window in tokens; 0 = unknown
	Free          bool   // whether this model is the free tier of its provider
}

// maxOutputTokens is the maximum max_tokens the proxy forwards to the Zen
// gateway. Claude Code often requests a very large max_tokens (e.g. 512000 or
// more) to avoid truncating long agent outputs; the Zen gateway rejects any
// value above the model's real output limit with a 400 "Upstream request
// failed". Clamping to a safe ceiling avoids that class of 400 entirely. 65536
// is well within every current Zen model's output budget and generous enough
// for long agent/tool-use responses.
const maxOutputTokens = 65536

// routePark is one upstream's temporary-failure state.
type routePark struct {
	// until is when the route may be tried again (zero = never parked).
	until time.Time
	// strikes counts consecutive temporary failures and drives the exponential
	// cooldown ladder (5m -> 15m -> 60m, capped). Reset on a good 200.
	strikes int
	// window marks a park that came from a provider-stated reset window (e.g.
	// codex's resets_in_seconds) rather than the ladder. A strike-ladder park
	// must never SHORTEN such a park: one 5xx on a route sitting out a 5-hour
	// quota window would otherwise cut the park to 5 minutes and resume burning
	// the same quota (reproduced in TestParkSurvivesLadderShorterThanWindow).
	window bool
}

// maxProviderParkWindow is the ceiling on a provider-stated park. Subscription
// backends state real multi-hour windows (the ChatGPT/codex plan window is
// 5 hours), so the ceiling must comfortably exceed one; it exists only so a
// garbage timestamp (e.g. resets_at far in the future) cannot park a route for
// weeks and make a recovered account look permanently dead.
const maxProviderParkWindow = 24 * time.Hour

// Server is the in-process Anthropic->OpenAI bridge.
type Server struct {
	cfg         Config
	srv         *http.Server
	baseURL     string // resolved address, e.g. http://127.0.0.1:38271
	poolMu      sync.Mutex
	activeRoute int
	// parks holds the temporary-failure state of each upstream, keyed by
	// identifyUpstream (base+key+model) rather than by pool index. Index-keyed
	// parking was wrong in two ways: pool slot 0 changes identity on a
	// mid-session /model switch, so a new primary inherited the old one's park
	// (and was never attempted); and a model selected from the full catalog that
	// is not in the rotation pool has no index at all (index -1), so its 429
	// window park silently no-opped and a subscription-quota route was re-probed
	// at the head of every single turn. Guarded by poolMu.
	parks map[string]*routePark
	// exhausted remembers upstreams permanently retired for this session (access
	// denial, or a spent free allocation), keyed by identifyUpstream for the same
	// reason as parks — so it covers pool routes AND non-pool selectables alike.
	// Guarded by poolMu.
	exhausted map[string]bool
	// now is the clock seam for cooldown tests (nil in production = time.Now).
	now            func() time.Time
	gateMu         sync.Mutex
	nextOpenRouter time.Time
	// modelRoute maps every id Claude Code's /model command can hand us (both
	// the plain Zen id and the provider-qualified id) to the upstream that
	// serves it. It is built once at New from cfg.Upstreams.
	modelRoute map[string]Upstream
	// launchUpstream is the route configured at startup. It stays fixed while
	// cfg.primaryUpstream() is the CURRENT primary, which a /model switch can
	// replace mid-session (see handleSetModel). Auto-rotation's worker split and
	// the pool's index-0 slot both refer to this launch route, so the two can
	// drift apart without breaking either.
	launchUpstream Upstream
	// cfgMu guards the cfg fields a mid-session model switch mutates: Model,
	// BaseURL, Provider, APIKey, Kind, AccountID, ContextLength. Handlers read
	// them through s.primary(), never directly.
	cfgMu sync.RWMutex
	// usageTracker records per-provider usage exposed at /v1/usage and fed by the
	// request path (rate-limit headers, exhaustion) and the background poller.
	usage *usageTracker
	// lastSwitch records the most recent mid-session model change so the
	// launcher can report, after Claude Code exits, what the user ended on. It
	// also lets the launcher write that choice back to the session record, so a
	// later `uz resume` reopens on the model the user actually settled on
	// instead of whatever the session started with.
	lastSwitchMu sync.Mutex
	lastSwitch   *ModelSwitch
}

// ModelSwitch describes a completed mid-session model change.
type ModelSwitch struct {
	Requested string    `json:"requested"` // the id the client sent
	Model     string    `json:"model"`     // the model actually bound
	Provider  string    `json:"provider"`
	At        time.Time `json:"at"`
}

// clockNow is the cooldown clock seam: s.now when set (tests), time.Now
// otherwise.
func (s *Server) clockNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// poolSlot returns the upstream currently occupying rotation-pool slot idx: slot
// 0 is the CURRENT primary (which a mid-session /model switch may have
// replaced), slot 1+i is fallback i. Slot identity is therefore not stable
// across a switch, which is precisely why park/exhaust state is keyed by
// upstream identity and never by slot number.
func (s *Server) poolSlot(idx int) (Upstream, bool) {
	switch {
	case idx == 0:
		return s.primary(), true
	case idx >= 1 && idx <= len(s.cfg.Fallbacks):
		return s.cfg.Fallbacks[idx-1], true
	}
	return Upstream{}, false
}

// parkUntilLocked returns when the upstream named by key may be retried, or the
// zero time when it is currently eligible. Callers must hold poolMu.
func (s *Server) parkUntilLocked(key string) time.Time {
	p := s.parks[key]
	if p == nil || p.until.IsZero() || !s.clockNow().Before(p.until) {
		return time.Time{}
	}
	return p.until
}

// routeParkFor returns the park record for key, creating it on first use.
// Callers must hold poolMu.
func (s *Server) routeParkFor(key string) *routePark {
	p := s.parks[key]
	if p == nil {
		p = &routePark{}
		s.parks[key] = p
	}
	return p
}

// routeBlocked reports whether an upstream must be skipped on the given retry
// round: permanently retired this session, inside a provider-stated window
// park, or — on round 0 only — inside a ladder cooldown set by an earlier
// turn. Parks set by earlier rounds of the SAME request do not block a retry
// (a 429's 5-minute cooldown exists to shield the next turn, not to kill the
// in-turn retry), but a provider window does: the account cannot serve until
// the stated reset, so re-probing is pure waste.
func (s *Server) routeBlocked(u Upstream, round int) bool {
	key := identifyUpstream(u)
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.exhausted[key] {
		return true
	}
	if s.windowParkedLocked(key) {
		return true
	}
	if round > 0 {
		return false
	}
	return !s.parkUntilLocked(key).IsZero()
}

// routeEligibleLocked reports whether the upstream in pool slot idx may be
// attempted now on the given retry round. Callers must hold poolMu. An expired
// park is always eligible. A provider-stated window park blocks every round; a
// ladder cooldown blocks round 0 (the next turn) but not a later round of the
// same request. Permanent exhaustion blocks every round.
func (s *Server) routeEligibleLocked(idx int, round int) bool {
	u, ok := s.poolSlot(idx)
	if !ok {
		return false
	}
	key := identifyUpstream(u)
	if s.exhausted[key] || s.windowParkedLocked(key) {
		return false
	}
	if round > 0 {
		return true
	}
	return s.parkUntilLocked(key).IsZero()
}

// windowParkedLocked reports whether key is inside a provider-stated window
// park (a subscription quota window such as the codex plan's 5 hours). These
// parks mean "this account cannot serve again until the stated reset", so a
// same-request retry round must not bypass them — unlike a ladder cooldown,
// which only exists to keep the NEXT turn off a route that just failed.
// Callers must hold poolMu.
func (s *Server) windowParkedLocked(key string) bool {
	p := s.parks[key]
	return p != nil && p.window && !p.until.IsZero() && s.clockNow().Before(p.until)
}

// primary returns the current primary upstream under the config lock, so a
// concurrent /model switch cannot be read half-applied.
func (s *Server) primary() Upstream {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg.primaryUpstream()
}

// launchPrimary returns the route configured at startup, independent of any
// mid-session switch.
func (s *Server) launchPrimary() Upstream { return s.launchUpstream }

// launchIDs returns every spelling of the launch-time model id — the plain id
// (what ANTHROPIC_MODEL carries and Claude Code sends on every turn), the
// provider-qualified one, and the advertised claude-prefixed one.
//
// This matters because after `uz switch`, Claude Code keeps sending the launch
// id: /model only saves a default for new sessions, and the running client's
// model is pinned. So that id must be read as "no pick", not as a /model
// selection — otherwise the launch model wins over the switch and the switch
// silently does nothing.
func launchIDs(launch Upstream) map[string]bool {
	ids := make(map[string]bool, 3)
	if launch.Model == "" {
		return ids
	}
	ids[launch.Model] = true
	if launch.Provider != "" {
		ids[launch.Provider+"/"+launch.Model] = true
		ids[ClaudeModelID(launch.Provider, launch.Model)] = true
	}
	return ids
}

const (
	defaultRateLimitRetries = 3
	defaultRateLimitBackoff = 2 * time.Second
	maxRateLimitWait        = 2 * time.Minute
)

// New creates a proxy listening on the given port. Call Start to run it.
// A Port of 0 lets the OS assign a free port, which allows many ultra-zen
// instances to run concurrently without port collisions.
func New(cfg Config) *Server {
	if cfg.SessionID == "" {
		// Mint once per proxy instance: the instance maps 1:1 to a Claude Code
		// conversation, so every request of that conversation presents the
		// same id to Zen's router. Fall back to a timestamp id on the
		// (practically impossible) entropy failure rather than sending no
		// header at all, which Zen hard-rejects.
		id, err := session.NewSessionID()
		if err != nil {
			id = fmt.Sprintf("uz-%d", time.Now().UnixNano())
		}
		cfg.SessionID = id
	}
	s := &Server{
		cfg:            cfg,
		parks:          make(map[string]*routePark),
		exhausted:      make(map[string]bool),
		modelRoute:     buildModelRoute(cfg),
		launchUpstream: cfg.primaryUpstream(),
		usage:          newUsageTracker(),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", s.handleMessages)
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/usage", s.handleUsage)
	// /v1/switch-model lets a running session change its primary model without
	// a restart. Loopback-only, and only a model this proxy already knows how
	// to reach can be selected.
	mux.HandleFunc("/v1/switch-model", s.handleSwitchModel)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/", s.handleHealth) // any other path -> health
	s.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// Start runs the proxy in the background and returns once it is accepting
// connections, or an error. The server runs until ctx is cancelled / Shutdown
// is called.
func (s *Server) Start(ctx context.Context) error {
	addr := fmt.Sprintf("127.0.0.1:%d", s.cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	s.baseURL = "http://" + ln.Addr().String()
	// Persist the listen address so `ultra-zen usage` (statusline) can find the
	// running proxy without a shared PID file. Best-effort: a failure to write
	// is logged and otherwise ignored — it must never break the launch.
	s.writeProxyInfo()
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shCtx)
	}()
	go func() {
		if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("ultra-zen proxy: %v", err)
		}
	}()
	return nil
}

// BaseURL returns the local address the proxy is reachable on.
func (s *Server) BaseURL() string { return s.baseURL }

// writeProxyInfo persists {url, pid, port, startedAt} to
// ~/.cache/ultra-zen/proxy.json (temp file + rename, mirroring the gateway-cache
// atomic-write pattern). Non-fatal on error: the statusline simply falls back to
// reporting "no running proxy" when the file is absent.
func (s *Server) writeProxyInfo() {
	dir, err := os.UserCacheDir()
	if err != nil {
		log.Printf("ultra-zen: proxy info dir unavailable: %v", err)
		return
	}
	dir = filepath.Join(dir, "ultra-zen")
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Printf("ultra-zen: proxy info dir: %v", err)
		return
	}
	info := map[string]any{
		"url":       s.baseURL,
		"pid":       os.Getpid(),
		"port":      s.cfg.Port,
		"startedAt": time.Now().UTC().Format(time.RFC3339),
	}
	data, err := json.Marshal(info)
	if err != nil {
		log.Printf("ultra-zen: proxy info encode: %v", err)
		return
	}
	path := filepath.Join(dir, "proxy.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		log.Printf("ultra-zen: proxy info write: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		log.Printf("ultra-zen: proxy info rename: %v", err)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"status":"ok"}`)
}

// handleUsage exposes the per-provider usage snapshot at GET /v1/usage for the
// Claude Code statusline (`ultra-zen usage`). It is a sub-millisecond read-locked
// JSON dump; it never touches the request path.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, _ := json.Marshal(map[string]any{
		"schema":    "ultra-zen/usage/v1",
		"server":    map[string]any{"url": s.baseURL},
		"providers": s.usage.getRows(),
		"model":     s.primary().Model,
		"switch":    s.LastModelSwitch(),
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// handleModels advertises every usable model at GET /v1/models so Claude
// Code's /model command shows the full list. The proxy's runtime routing
// (orchestrator/worker) still applies per-request based on tool classification;
// the advertised list is independent.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Claude Code is an Anthropic client, so return the Anthropic /v1/models
	// shape: each entry has type/id/display_name/created_at, and the list has
	// has_more/first_id/last_id. The OpenAI-style object/owned_by fields are
	// included too so OpenAI-compatible probes still work.
	entry := func(id, name string, disabled bool, contextWindow int) map[string]any {
		if name == "" {
			name = id
		}
		e := map[string]any{
			"type":         "model",
			"id":           id,
			"display_name": name,
			"created_at":   "2026-01-01T00:00:00Z",
			"object":       "model",
			"owned_by":     "ultra-zen",
		}
		if contextWindow > 0 {
			// Claude Code reads this to compute its autocompaction threshold. Without
			// it, it guesses the window (often 1M for known models) and compaction
			// never fires before the gateway's real limit — the conversation overflows
			// and /compact fails with a context_length 400.
			e["context_window"] = contextWindow
		}
		if disabled {
			e["disabled"] = true
		}
		return e
	}
	var models []map[string]any
	// Group headers: Claude Code's /model picker has no non-selectable separator
	// (verified against the installed CLI — only "disabled":true and a
	// /(claude|anthropic)/i id filter apply). A header is therefore a real id
	// whose display name names the group, marked disabled so picking it is
	// impossible (it routes nowhere — buildModelRoute never registers it). The
	// "claude" in the id lets it survive the picker's gateway filter.
	headerID := func(provider string) string {
		if provider == "" {
			return ""
		}
		return "claude-group-" + provider
	}
	// When --all-models is set, a provider that exposes BOTH free and paid models
	// gets two sub-headers ("Provider · free" / "Provider · paid") so the picker
	// cleanly separates tiers. Both ids start with "claude-group-" so they
	// survive the gateway filter and render disabled.
	tierHeaderID := func(provider string, free bool) string {
		if provider == "" {
			return ""
		}
		if free {
			return "claude-group-" + provider + "-free"
		}
		return "claude-group-" + provider + "-paid"
	}
	tierHeaderTitle := func(provider string, free bool) string {
		if free {
			return groupTitle(provider) + " · free"
		}
		return groupTitle(provider) + " · paid"
	}
	// ModelTierDisplayName renders the /v1/models display_name for a model when
	// the --all-models layout is active: the friendly name plus the provider
	// label plus a free/paid tier tag, so the picker identifies model, provider,
	// and tier at a glance. Falls back to ModelDisplayName when no tier tag is
	// wanted.
	ModelTierDisplayName := func(name, provider string, free bool) string {
		base := ModelDisplayName(name, provider)
		if free {
			return base + " (free)"
		}
		return base + " (paid)"
	}

	if !s.cfg.AllModels {
		// Legacy layout: one header per provider, models listed beneath it.
		seenProvider := map[string]bool{}
		for _, m := range s.cfg.Models {
			if m.Provider != "" && !seenProvider[m.Provider] {
				seenProvider[m.Provider] = true
				models = append(models, entry(headerID(m.Provider), groupTitle(m.Provider), true, 0))
			}
			advertisedID := m.ID
			if m.Provider != "" {
				advertisedID = ClaudeModelID(m.Provider, m.ID)
			}
			models = append(models, entry(advertisedID, ModelDisplayName(m.Name, m.Provider), false, m.ContextLength))
		}
	} else {
		// --all-models layout: per provider, emit free-then-paid sub-sections.
		// Group models by provider, then by tier, so each provider shows first
		// its free models and then its paid models (each tier sorted by name).
		type grouped struct {
			free []ModelInfo
			paid []ModelInfo
		}
		byProvider := map[string]*grouped{}
		var order []string
		seenProvider := map[string]bool{}
		for _, m := range s.cfg.Models {
			if m.Provider == "" {
				// Models without a provider keep the legacy single-header
				// treatment so we never drop them.
				continue
			}
			g, ok := byProvider[m.Provider]
			if !ok {
				g = &grouped{}
				byProvider[m.Provider] = g
				order = append(order, m.Provider)
				seenProvider[m.Provider] = true
			}
			if m.Free {
				g.free = append(g.free, m)
			} else {
				g.paid = append(g.paid, m)
			}
		}
		// Models without a provider: still render under a single header.
		var orphan []ModelInfo
		for _, m := range s.cfg.Models {
			if m.Provider == "" {
				orphan = append(orphan, m)
			}
		}
		sortProviderGroups := func(infos []ModelInfo) {
			sort.SliceStable(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
		}
		emitProvider := func(provider string) {
			g := byProvider[provider]
			hasFree := len(g.free) > 0
			hasPaid := len(g.paid) > 0
			if hasFree && hasPaid {
				// Two sub-headers: free then paid.
				models = append(models, entry(tierHeaderID(provider, true), tierHeaderTitle(provider, true), true, 0))
				sortProviderGroups(g.free)
				for _, m := range g.free {
					models = append(models, entry(ClaudeModelID(provider, m.ID), ModelTierDisplayName(m.Name, provider, true), false, m.ContextLength))
				}
				models = append(models, entry(tierHeaderID(provider, false), tierHeaderTitle(provider, false), true, 0))
				sortProviderGroups(g.paid)
				for _, m := range g.paid {
					models = append(models, entry(ClaudeModelID(provider, m.ID), ModelTierDisplayName(m.Name, provider, false), false, m.ContextLength))
				}
			} else if hasFree {
				models = append(models, entry(headerID(provider), groupTitle(provider), true, 0))
				sortProviderGroups(g.free)
				for _, m := range g.free {
					models = append(models, entry(ClaudeModelID(provider, m.ID), ModelTierDisplayName(m.Name, provider, true), false, m.ContextLength))
				}
			} else if hasPaid {
				models = append(models, entry(headerID(provider), groupTitle(provider), true, 0))
				sortProviderGroups(g.paid)
				for _, m := range g.paid {
					models = append(models, entry(ClaudeModelID(provider, m.ID), ModelTierDisplayName(m.Name, provider, false), false, m.ContextLength))
				}
			}
		}
		for _, provider := range order {
			emitProvider(provider)
		}
		for _, m := range orphan {
			models = append(models, entry(m.ID, m.Name, false, m.ContextLength))
		}
	}
	if len(models) == 0 {
		models = append(models, entry(s.primary().Model, "", false, 0))
	}
	out := map[string]any{
		"object":   "list",
		"data":     models,
		"has_more": false,
	}
	if len(models) > 0 {
		out["first_id"] = models[0]["id"]
		out["last_id"] = models[len(models)-1]["id"]
	}
	body, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// ClaudeModelID produces the id ultra-zen advertises at /v1/models for a model.
// Claude Code's /model gateway discovery filters advertised ids with
// /(claude|anthropic)/i (verified in the installed binary), so a real model id
// like "deepseek-v4-flash" would be silently dropped. Prefixing every
// advertised id with "claude-" makes the whole catalog survive the filter. The
// proxy's modelRoute maps these advertised ids back to the real upstream model.
func ClaudeModelID(provider, model string) string {
	// Sanitize: strip anything that would make a weird id (slashes, colons).
	clean := strings.NewReplacer("/", "-", ":", "-", " ", "-").Replace(model)
	return "claude-" + provider + "-" + clean
}

// groupTitle renders a provider name as a /v1/models group header title.
func groupTitle(provider string) string {
	switch provider {
	case "opencode-go":
		return "opencode Zen"
	case "openrouter":
		return "OpenRouter"
	case "saia":
		return "GWDG SAIA"
	case "codex":
		return "Codex (ChatGPT sub)"
	case "codex-sub":
		return "Codex (ChatGPT sub)"
	default:
		return provider
	}
}

// ModelDisplayName renders the /v1/models display_name for a model: the
// friendly name plus the provider label, so the picker identifies both the
// model and where it comes from. e.g. "GLM 5.2 — ModelScope".
func ModelDisplayName(name, provider string) string {
	if provider == "" || name == "" {
		return name
	}
	return name + " — " + groupTitle(provider)
}

// buildModelRoute maps model ids to the upstream that serves them so the
// proxy can honor Claude Code's /model command (which sends the chosen id as
// the request's "model" field). Keys are the plain Zen id ("deepseek-v4-flash")
// and the provider-qualified id ("opencode-go/deepseek-v4-flash-free",
// "openrouter/poolside/laguna-s-2.1:free"). Primary + fallback upstreams are
// all registered; the primary's plain id maps to the primary route so the
// default selection keeps working.
func buildModelRoute(cfg Config) map[string]Upstream {
	m := make(map[string]Upstream)
	add := func(u Upstream) {
		if u.Model == "" {
			return
		}
		// Plain Zen id, the provider-qualified spelling, and the claude-prefixed
		// advertised id (what /v1/models shows and /model sends back) so every
		// form a /model switch might send resolves to the same upstream.
		registerRoute(m, u)
	}
	add(cfg.primaryUpstream())
	// Prefer cfg.Upstreams (primary + fallbacks + every selectable model the
	// catalog advertises) so a /model pick of any advertised model routes to the
	// right gateway. Fall back to cfg.Fallbacks for callers (tests) that only set
	// the rotation pool. Re-adding the primary is harmless: map keys overwrite
	// with the identical struct.
	//
	// A plain gateway id can be offered by several providers (`glm-5.3` on Zen
	// and on saia). registerRoute keeps the first entry it sees for an ambiguous
	// spelling, and the loop is ordered so the configured provider is registered
	// before the others — the user picked their models from that provider's
	// catalog, so a bare id must mean that one.
	src := cfg.Upstreams
	if len(src) == 0 {
		src = cfg.Fallbacks
	}
	// Two passes so the configured provider owns every bare id it offers before
	// any other provider can claim the same spelling.
	for _, u := range src {
		if u.Provider == cfg.Provider {
			add(u)
		}
	}
	for _, u := range src {
		if u.Provider != cfg.Provider {
			add(u)
		}
	}
	return m
}

// routeFor resolves a model id in this session's route table. It reports
// whether the id names a route at all, which separates a /model pick from the
// primary's own spelling (not a pick) and from free text nothing serves.
// The table is guarded by cfgMu because `uz switch` rebinds it while requests
// are in flight; an unguarded read races the write and can abort the process
// with "concurrent map read and map write".
func (s *Server) routeFor(id string) (Upstream, bool) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	u, ok := s.modelRoute[id]
	return u, ok
}

// handleSwitchModel changes this running proxy's primary model. When no Claude
// Code /model pick is active, the primary is exactly what the client gets: the
// request's model id falls through to cfg.Model and the launch-time model was
// baked into ANTHROPIC_MODEL, so without this a user is stuck on whatever they
// started with.
//
// Since Claude Code's /model picker accepts anything typed into it, a pick that
// has no route is not a routing problem but a binding problem — the user means
// "make this my model". So a model already routable simply becomes the primary;
// an unknown model is resolved through resolveUnknown (which asks the
// providers' catalogs) and refused when nothing can serve it.
//
// The target is resolved from the same route table /model uses, so every
// spelling that /model can send (plain, provider-qualified, claude-prefixed)
// works here too. Loopback only: this mutates the session's routing.
func (s *Server) handleSwitchModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	remote := strings.TrimSpace(strings.Split(r.RemoteAddr, ":")[0])
	if remote != "127.0.0.1" && remote != "::1" {
		http.Error(w, "switch-model is loopback only", http.StatusForbidden)
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	target, err := s.SwitchModel(req.Model)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"model":    target.Model,
		"provider": target.Provider,
		"baseURL":  target.BaseURL,
	})
}

// SwitchModel makes the given model id the primary for subsequent requests and
// returns the route it resolved to. Every spelling the /model picker can send
// is accepted: the advertised claude-prefixed id, the provider-qualified id,
// and the plain gateway id.
//
// It deliberately does NOT touch the request's routing per se — instead the
// switch is a change of what the plain/absent model means. Claude Code keeps
// sending the id it picked, which routes as an explicit pick anyway; a client
// that sends its launch model (or nothing) now lands on the new primary.
func (s *Server) SwitchModel(id string) (Upstream, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Upstream{}, fmt.Errorf("model is required")
	}
	if strings.HasPrefix(id, "claude-group-") {
		return Upstream{}, fmt.Errorf("model group %q is a section header, not a selectable model", id)
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	target, ok := s.pickRouteLocked(id)
	if !ok {
		if resolved, err := s.resolveUnknownLocked(id); err != nil {
			return Upstream{}, err
		} else {
			target = resolved
		}
	}
	applyPrimary(&s.cfg, target)
	// Register the bound route under every spelling so later requests that
	// name it (and /v1/models advertising) resolve deterministically instead of
	// taking the unknown-pick path again. A switch is authoritative, so it also
	// takes over a bare id that another provider had claimed: the user just said
	// which model this session runs.
	registerRouteForce(s.modelRoute, target)
	s.lastSwitchMu.Lock()
	s.lastSwitch = &ModelSwitch{Requested: id, Model: target.Model, Provider: target.Provider, At: time.Now().UTC()}
	s.lastSwitchMu.Unlock()
	return s.cfg.primaryUpstream(), nil
}

// LastModelSwitch returns the most recent mid-session model change, or nil when
// the session never switched.
func (s *Server) LastModelSwitch() *ModelSwitch {
	s.lastSwitchMu.Lock()
	defer s.lastSwitchMu.Unlock()
	if s.lastSwitch == nil {
		return nil
	}
	cp := *s.lastSwitch
	return &cp
}

// registerRoute adds u to a model-route table under its plain id, its
// provider-qualified spelling, and its advertised claude-prefixed id.
func registerRoute(m map[string]Upstream, u Upstream) {
	if u.Model == "" {
		return
	}
	// A bare model id offered by several providers keeps the first registration:
	// callers order the catalog so the session's own provider comes first, and
	// later same-named entries must not silently steal the spelling.
	if _, seen := m[u.Model]; !seen {
		m[u.Model] = u
	}
	if u.Provider != "" {
		m[u.Provider+"/"+u.Model] = u
		m[ClaudeModelID(u.Provider, u.Model)] = u
	}
}

// registerRouteForce is registerRoute for an authoritative binding (a switch):
// the plain id is overwritten even when another provider already claimed it.
func registerRouteForce(m map[string]Upstream, u Upstream) {
	if u.Model == "" {
		return
	}
	m[u.Model] = u
	if u.Provider != "" {
		m[u.Provider+"/"+u.Model] = u
		m[ClaudeModelID(u.Provider, u.Model)] = u
	}
}

// applyPrimary rewrites the mutable primary fields of cfg from route u.
func applyPrimary(cfg *Config, u Upstream) {
	cfg.Provider = u.Provider
	cfg.BaseURL = u.BaseURL
	cfg.APIKey = u.APIKey
	cfg.Model = u.Model
	cfg.Kind = u.Kind
	cfg.AccountID = u.AccountID
	if u.ContextLength > 0 {
		cfg.ContextLength = u.ContextLength
	}
}

// pickRouteLocked resolves a model id in the route table, preferring the
// session's own provider when the id is ambiguous.
//
// Plain gateway ids are ambiguous: `glm-5.3` exists on more than one provider,
// and the route table keeps one entry per spelling. A user who reads
// `uz --list` (which lists the provider they launched on) and then types that
// model must land on the model they saw, not on whichever provider happened to
// register the spelling last. Callers must hold cfgMu.
func (s *Server) pickRouteLocked(id string) (Upstream, bool) {
	u, ok := s.modelRoute[id]
	if !ok {
		return Upstream{}, false
	}
	if u.Provider == s.cfg.Provider || strings.Contains(id, "/") || strings.HasPrefix(id, "claude-") {
		return u, true
	}
	// An unqualified id that resolves to another provider: prefer this
	// session's provider for the same model, when it offers one.
	for _, cand := range s.cfg.Upstreams {
		if cand.Model == id && cand.Provider == s.cfg.Provider {
			return cand, true
		}
	}
	return u, true
}

// resolveUnknownLocked tries to bind a model id that no loaded catalog
// advertised. Callers must hold cfgMu.
func (s *Server) resolveUnknownLocked(id string) (Upstream, error) {
	// Already-known upstream with a model we can match by suffix (helps a typo'd
	// or differently-cased advertised id).
	for _, u := range s.cfg.Upstreams {
		if strings.EqualFold(u.Model, id) || strings.EqualFold(ClaudeModelID(u.Provider, u.Model), id) {
			return u, nil
		}
	}
	return Upstream{}, fmt.Errorf("unknown model %q: run /model to pick one from the advertised catalog", id)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.reject(w, 400, "invalid_request_error", "could not read request body: "+err.Error())
		return
	}
	var areq anthropicRequest
	if err := json.Unmarshal(body, &areq); err != nil {
		s.reject(w, 400, "invalid_request_error", "invalid Anthropic request: "+err.Error())
		return
	}
	// Model routing. When Claude Code's /model command selects a model, the
	// request body carries the chosen id; honor it by resolving to that model's
	// upstream. When no /model switch is active, fall back to the launch-time
	// split: an explicitly configured worker model serves background sub-agents
	// (requests without interactive tools), the main model serves the rest. A
	// fallback pool replaces the worker split and gives every role the same
	// resilient route, so a main-loop or subagent request can continue on the
	// next free model without restarting the session.
	primary := s.primary()
	// Which ids mean "the client did not pick anything"? Two things do: the
	// current primary's own spelling, and the launch-time id. The launch id
	// must be read as unpicked even after a switch, because Claude Code keeps
	// sending it: /model only saves a default for new sessions, and ANTHROPIC_MODEL
	// pins the running client. Treating it as a pick would let the launch model
	// win over every switch and silently undo it.
	launchSpellings := launchIDs(s.launchPrimary())
	unpicked := areq.Model == "" || areq.Model == primary.Model || launchSpellings[areq.Model]

	// An explicitly different model id (a /model switch) wins over everything,
	// including the worker split.
	//
	// The route table is guarded: a concurrent `uz switch` rebinds entries
	// while requests are in flight, and an unguarded map read there races the
	// write (and can abort the process with "concurrent map read and map write").
	routed, known := s.routeFor(areq.Model)
	if launchSpellings[areq.Model] {
		known = false
	}
	switch {
	case known && routed != primary:
		primary = routed
	case strings.HasPrefix(areq.Model, "claude-group-"):
		// A disabled group header (claude-group-*) is advertised at /v1/models
		// purely as a section label and routes nowhere. If a client still sends
		// one, fail loudly instead of silently serving the primary — a user who
		// picked a section should never silently get a model. Any other
		// unrecognized model id keeps the primary fallback (harmless for
		// arbitrary/other-client requests).
		s.reject(w, 400, "invalid_request_error", fmt.Sprintf("model group %q is a section header, not a selectable model; run /model to pick one", areq.Model))
		return
	case areq.Model != "" && !known && !unpicked:
		// Claude Code's /model picker accepts free text, so a pick it managed to
		// save can name something no provider in this session's catalog serves
		// (a typo, or a model only another provider offers). Binding the session
		// to it would fail every subsequent turn and never self-heal, because
		// the client keeps sending the same id. Bind it instead, and when that
		// is impossible fall back to the current primary so the session stays
		// usable.
		if bound, err := s.SwitchModel(areq.Model); err == nil {
			log.Printf("ultra-zen proxy: bound previously-unknown model %q to %s/%s", areq.Model, bound.Provider, bound.Model)
			primary = bound
		} else {
			log.Printf("ultra-zen proxy: %q is not available to this session (%v); continuing on %s", areq.Model, err, primary.Model)
		}
	case unpicked && len(s.cfg.Fallbacks) == 0 && s.cfg.WorkerModel != "" && !hasInteractiveTools(areq.Tools):
		// Background sub-agent with no explicit /model pick: run on the worker.
		// The worker id was resolved against the launch catalog, but a
		// mid-session /model switch can move the primary to a DIFFERENT
		// provider/gateway: sending the worker's id to that gateway produces a
		// hard 400 (unknown model) on every background request. When the worker
		// id is a registered route, take its whole upstream (base, key, kind);
		// otherwise keep the primary's endpoint and only swap the model id, the
		// legacy same-gateway behaviour.
		if worker, ok := s.routeFor(s.cfg.WorkerModel); ok {
			primary = worker
		} else {
			primary.Model = s.cfg.WorkerModel
		}
	}
	oreq, err := areq.toOpenAI(primary.Model)
	if err != nil {
		s.reject(w, 400, "invalid_request_error", err.Error())
		return
	}
	// Clamp max_tokens to a safe ceiling. Claude Code frequently requests very
	// large values that the Zen gateway rejects with a 400.
	if oreq.MaxTokens > maxOutputTokens || oreq.MaxTokens <= 0 {
		oreq.MaxTokens = maxOutputTokens
	}
	payload, resp, used, err := s.forwardWithRateLimit(r.Context(), primary, oreq)
	if err != nil {
		s.reject(w, 502, "api_error", "gateway request failed: "+err.Error())
		return
	}
	if resp == nil {
		// Every pool route was ineligible — either still inside a temporary
		// cooldown park, or permanently exhausted (a spent free allocation).
		// Distinguish them so the user hears an honest reason: a cooldown is a
		// "retry in a few minutes" state, not "out of free models" (which would
		// wrongly tell them the session budget is gone and send them hunting for
		// a new account). Status stays 429 + rate_limit_error so Claude Code
		// retries the turn on its own.
		if parked, soonest := s.coolDownAwait(); parked {
			mins := cooldownMinutes(soonest.Sub(s.clockNow()))
			s.reject(w, 429, "rate_limit_error", fmt.Sprintf("all free routes cooling down, retry in ~%dm", mins))
		} else {
			s.reject(w, 429, "rate_limit_error", "every configured free model is exhausted for this session")
		}
		return
	}
	defer resp.Body.Close()

	// On a 400 "Upstream request failed", retry. Two strategies:
	//   1. Same params (handles transient backend failures).
	//   2. Halve max_tokens (handles oversized-token 400s).
	if resp.StatusCode == http.StatusBadRequest {
		ub, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		s.dumpFailingRequest(used, ub, payload)
		log.Printf("ultra-zen proxy: upstream 400 (max_tokens=%d): %s | request: %s", oreq.MaxTokens, truncate(string(ub), 200), truncate(string(payload), 500))

		// First retry: same params (handles transient backend failures).
		_, resp2, err := s.forwardTo(r.Context(), used, oreq)
		if err != nil {
			s.reject(w, 502, "api_error", "gateway retry failed: "+err.Error())
			return
		}
		if resp2.StatusCode == http.StatusOK {
			s.recordRetryServed(used, resp2)
			resp.Body.Close()
			resp.Body = resp2.Body
			resp.StatusCode = resp2.StatusCode
			resp.Header = resp2.Header
			log.Printf("ultra-zen proxy: retry (same params) succeeded")
		} else {
			ub2, _ := io.ReadAll(resp2.Body)
			resp2.Body.Close()
			log.Printf("ultra-zen proxy: retry (same params) failed (%d): %s", resp2.StatusCode, truncate(string(ub2), 200))
			if oreq.MaxTokens > 1024 {
				oreq.MaxTokens /= 2
				payload3, resp3, err := s.forwardTo(r.Context(), used, oreq)
				if err != nil {
					s.reject(w, 502, "api_error", "gateway retry failed: "+err.Error())
					return
				}
				if resp3.StatusCode == http.StatusOK {
					s.recordRetryServed(used, resp3)
					resp.Body.Close()
					resp.Body = resp3.Body
					resp.StatusCode = resp3.StatusCode
					resp.Header = resp3.Header
					log.Printf("ultra-zen proxy: retry (halved max_tokens=%d) succeeded", oreq.MaxTokens)
				} else {
					ub3, _ := io.ReadAll(resp3.Body)
					resp3.Body.Close()
					log.Printf("ultra-zen proxy: retry (halved) also failed (%d): %s | request: %s", resp3.StatusCode, truncate(string(ub3), 200), truncate(string(payload3), 500))
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(resp3.StatusCode)
					w.Write(anthropicErrorBody(resp3.StatusCode, ub3))
					return
				}
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp2.StatusCode)
				w.Write(anthropicErrorBody(resp2.StatusCode, ub2))
				return
			}
		}
	} else if resp.StatusCode != http.StatusOK {
		ub, _ := io.ReadAll(resp.Body)
		log.Printf("ultra-zen proxy: upstream %d: %s | request: %s", resp.StatusCode, truncate(string(ub), 200), truncate(string(payload), 500))
		// Rewrite a non-Anthropic error shape (the codex backend's
		// {"type":"usage_limit_reached",...}, FastAPI's {"detail":...}) into the
		// envelope Claude Code classifies; an Anthropic body passes through
		// byte-identical.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(anthropicErrorBody(resp.StatusCode, ub))
		return
	}

	if areq.Stream {
		// The serving upstream (not just its pool index) lets the stream relay
		// park a route that answers with degenerate empty turns — park state is
		// keyed by upstream identity, so non-pool routes park correctly too.
		//
		// The model echoed to the client is the one that actually served the
		// turn, not the id the client asked for: a pool rotation or a rebinding
		// of an unknown pick means those two differ, and reporting the requested
		// id would tell the user their pick was honored when it was not.
		s.streamResponse(w, r, resp, servedModelID(used, areq.Model), used.Kind, used)
		return
	}
	s.nonStreamResponse(w, resp, servedModelID(used, areq.Model), used.Kind)
}

// servedModelID renders the id to echo back to the client for a turn served by
// u. When the advertised catalog lists the serving provider/model pair, the
// claude-prefixed advertised id (exactly what /model shows) is used so the
// client's own model indicator stays truthful; otherwise the plain gateway id
// the route used.
func servedModelID(u Upstream, requested string) string {
	if u.Provider == "" || u.Model == "" {
		return requested
	}
	return ClaudeModelID(u.Provider, u.Model)
}

// routeChoice retains a route's stable pool index so concurrent requests can
// promote a working fallback or retire a model whose free allocation ended.
type routeChoice struct {
	Upstream
	index int
	// explicit marks a route chosen by an authoritative /model selection. Such a
	// route bypasses the exhaustion/denial gate so a deliberate user pick is
	// always attempted first, even if its pool slot was previously exhausted.
	explicit bool
}

// forwardWithRateLimit sends a request through the current route and rotates
// through the configured pool on 429. A FreeUsageLimitError retires that free
// provider for the rest of the Claude Code session; ordinary model throttles are
// retried with Retry-After/exponential backoff. This prevents a transient 429
// from being handed directly to Claude Code, where it would terminate the
// affected subagent.
func (s *Server) forwardWithRateLimit(ctx context.Context, primary Upstream, oreq *openAIRequest) (payload []byte, resp *http.Response, used Upstream, err error) {
	retries := s.cfg.RateLimitRetries
	if retries == 0 {
		retries = defaultRateLimitRetries
	} else if retries < 0 {
		retries = 0
	}
	backoff := s.cfg.RateLimitBackoff
	if backoff <= 0 {
		backoff = defaultRateLimitBackoff
	}

	var lastPayload, lastBody []byte
	var lastResp *http.Response
	var lastUsed Upstream
	var lastRequest *openAIRequest
	var lastRetryAfter time.Duration
	// lastCallErr records the most recent transport failure so the final return
	// can surface a real 502 instead of the "every route exhausted" 429 when every
	// pool route was unreachable (no HTTP response at all).
	var lastCallErr error

	for round := 0; round <= retries; round++ {
		// Round 0 honours parks set by earlier turns (a cooling-down route must
		// not be re-probed head-of-line). Later rounds of THIS request ignore
		// temporary parks set by earlier rounds of the same request: a 429's
		// cooldown exists to shield the NEXT turn, not to kill the in-turn retry
		// that TestTemporary429Retries exercises. Permanent exhaustion still
		// applies on every round.
		routes := s.routeOrder(primary, round)
		if len(routes) == 0 {
			break
		}
		temporary := false
		// sawThrottle tracks whether at least one route answered with a
		// throttle-class HTTP response this round. Transport errors and a dead
		// context set `temporary` (the pool must be retried) but are NOT
		// throttles; without this the "every available route is throttled" line
		// lied after a Claude Code cancel, which is how #3 echoed a fake 429
		// back at the user.
		sawThrottle := false
		for _, choice := range routes {
			// A dead context is not a route condition: return it before
			// touching the pool so a cancel can never reorder routes, park
			// anyone, or emit a throttle log.
			if err := ctx.Err(); err != nil {
				return nil, nil, Upstream{}, err
			}
			if !choice.explicit && s.routeBlocked(choice.Upstream, round) {
				continue
			}
			if err := s.waitOpenRouterSlot(ctx, choice.BaseURL); err != nil {
				return nil, nil, Upstream{}, err
			}
			// Fit a private copy to the route actually being attempted. Pool models
			// can have different context windows; mutating the shared request for a
			// small fallback would needlessly damage the prompt later sent to a
			// larger route.
			routeReq := oreq.clone()
			routeReq.Model = choice.Model
			if note := routeReq.truncateToContext(choice.ContextLength, routeReq.MaxTokens); note != "" {
				log.Printf("ultra-zen proxy: %s for %s", note, choice.Model)
			}
			p, candidate, callErr := s.forwardTo(ctx, choice.Upstream, routeReq)
			if callErr != nil {
				// A canceled request (Claude Code interrupted the turn, or the
				// proxy's context is otherwise done) surfaces as a transport
				// error on whatever route was in flight. That is not the
				// route's fault: reordering or parking it on every cancel was
				// mechanism #3's echo, and the resulting backoff log told the
				// user "every available route is throttled" about a request
				// nobody was making any more. Return the error untouched.
				if errors.Is(callErr, context.Canceled) {
					if candidate != nil {
						candidate.Body.Close()
					}
					return nil, nil, Upstream{}, callErr
				}
				// A transport failure (dial timeout, connection refused, TLS error)
				// is a temporary endpoint outage, not a permanent request error.
				// Soft-skip to the next pool route instead of surfacing a 502
				// straight to Claude Code; if every route is down the outer loop
				// retries with backoff and the last error is returned.
				s.limitRoute(choice.Upstream, false)
				lastPayload, lastBody, lastResp, lastUsed, lastRequest = p, nil, nil, choice.Upstream, routeReq
				lastCallErr = callErr
				temporary = true
				log.Printf("ultra-zen proxy: transport error on %s: %v; rotating", choice.Model, callErr)
				continue
			}
			// servedOK marks a 200 whose body classified as a real completion.
			// Only such responses get the pool-promotion and usage bookkeeping
			// in the return branch below: the 2xx-with-error-body and
			// degenerate cases rotate with `continue` before reaching it (they
			// never promoteRoute), and any remaining non-200 pass-through is a
			// genuine client error that must not reorder the pool either.
			servedOK := false
			if candidate.StatusCode == http.StatusOK {
				// Peek the body so a gateway error or empty completion served
				// with HTTP 200 rotates to the next route instead of producing
				// an empty assistant turn. Only as many bytes as classification
				// needs are read (peekPrefix), and the prefix is rewound, so a
				// real completion/stream is passed through without buffering it.
				prefix := peekPrefix(candidate.Body)
				candidate.Body = rewindPeeked(candidate.Body, prefix)
				switch classifyUpstreamBody(prefix) {
				case bodyError:
					if isFreeUsageLimit(prefix) {
						s.exhaustProviderRoutes(choice.Upstream)
					} else if isModelAccessDenied(prefix) {
						s.retireRoute(choice)
						if s.cfg.OnUnavailable != nil {
							s.cfg.OnUnavailable(choice.Upstream)
						}
					} else {
						s.limitRoute(choice.Upstream, false)
					}
					log.Printf("ultra-zen proxy: upstream error body on %s: %s; rotating", choice.Model, truncate(string(prefix), 200))
					lastPayload, lastBody, lastResp, lastUsed = p, prefix, candidate, choice.Upstream
					candidate.Body.Close()
					continue
				case bodyDegenerate:
					// An empty HTTP-200 response is commonly a transient gateway/backend
					// failure. Permanently retiring the selected model poisoned the rest
					// of a long-running proxy process, while restarting ultra-zen made
					// the exact same model and Claude session work again. Rotate for this
					// request but retry the selected route on the next turn. Explicit
					// access denials and exhausted allocations remain permanent below.
					s.limitRoute(choice.Upstream, false)
					log.Printf("ultra-zen proxy: empty completion from %s; temporarily rotating (%s)", choice.Model, truncate(string(prefix), 200))
					candidate.Body.Close()
					continue
				}
				servedOK = true
			}
			if candidate.StatusCode == http.StatusForbidden {
				body, _ := io.ReadAll(candidate.Body)
				candidate.Body.Close()
				candidate.Body = io.NopCloser(bytes.NewReader(body))
				if isModelAccessDenied(body) {
					s.retireRoute(choice)
					if s.cfg.OnUnavailable != nil {
						s.cfg.OnUnavailable(choice.Upstream)
					}
					lastPayload, lastBody, lastResp, lastUsed = p, body, candidate, choice.Upstream
					log.Printf("ultra-zen proxy: model unavailable for this account: %s; retiring route (%s)", choice.Model, truncate(string(body), 200))
					continue
				}
			}
			// A 5xx from the upstream (503 "Endpoint is unavailable", 500 Internal
			// server error) is a temporary endpoint outage, not a permanent request
			// error. Soft-skip to the next pool route (limitRoute(false) rotates the
			// cursor but leaves the route eligible), mark the round temporary so the
			// outer backoff loop retries the whole pool, and DON'T promoteRoute the
			// broken route (promoting it would make every later request start there).
			if candidate.StatusCode == http.StatusServiceUnavailable ||
				candidate.StatusCode == http.StatusInternalServerError ||
				candidate.StatusCode == http.StatusBadGateway ||
				candidate.StatusCode == http.StatusGatewayTimeout {
				body, _ := io.ReadAll(candidate.Body)
				candidate.Body.Close()
				candidate.Body = io.NopCloser(bytes.NewReader(body))
				s.limitRoute(choice.Upstream, false)
				s.parkRoute(choice.Upstream)
				temporary = true
				lastPayload, lastBody, lastResp, lastUsed = p, body, candidate, choice.Upstream
				log.Printf("ultra-zen proxy: upstream %d (endpoint unavailable) on %s: %s; rotating", candidate.StatusCode, choice.Model, truncate(string(body), 200))
				continue
			}
			// A 400 can be a transient availability failure in disguise: the
			// opencode Zen gateway answers "Upstream request failed: Model is
			// unavailable." with HTTP 400 inside a server_error envelope. That
			// is the same class as a 5xx outage — soft-rotate to the next pool
			// route (limitRoute + park, explicitly WITHOUT promoteRoute, which
			// pinned the dead route head-of-line) instead of ending the turn.
			// Request-shaped 400s (invalid_request_error with a param, context
			// length, data_inspection_failed) do not match the predicate and
			// fall through to the return branch below so handleMessages'
			// halving retry keeps fixing them — rotating those would hide a
			// request bug.
			if candidate.StatusCode == http.StatusBadRequest {
				body, _ := io.ReadAll(candidate.Body)
				candidate.Body.Close()
				candidate.Body = io.NopCloser(bytes.NewReader(body))
				if isTransientUpstreamFailure(body) {
					s.limitRoute(choice.Upstream, false)
					s.parkRoute(choice.Upstream)
					temporary = true
					lastPayload, lastBody, lastResp, lastUsed = p, body, candidate, choice.Upstream
					log.Printf("ultra-zen proxy: transient availability 400 on %s: %s; rotating", choice.Model, truncate(string(body), 200))
					continue
				}
			}
			if candidate.StatusCode != http.StatusTooManyRequests {
				// Only a 200 whose body classified as a real completion counts
				// as success: promote the route and book the usage. Anything
				// else reaching this branch is a pass-through client error the
				// caller must still see (e.g. a request-shaped 400 for the
				// halving retry) — promoting it would pin a failing route at
				// the head of every later rotation. The 2xx-with-error-body
				// and degenerate cases already `continue`d above, so servedOK
				// is exactly StatusCode==200 && bodyOK.
				if servedOK {
					s.promoteRoute(choice.index)
					s.clearRouteCooldown(choice.Upstream)
					// Success: clear any prior exhaustion so a provider that came
					// back online stops showing as "hit". The served-request counter
					// and the :free quota tally below only track real completions — a
					// 400 (bad params) still gets handed through to the caller's
					// retry path, but it is not a served request and OpenRouter does
					// not meter it against the free cap.
					s.usage.setExhausted(choice.Upstream.Provider, false)
					s.usage.recordRequest(choice.Upstream.Provider)
					// Re-seed the quota row from a SUCCESSFUL response. Some
					// gateways publish their live allowance on every 200 and only
					// there: SAIA (GWDG, Kong) returns X-RateLimit-Remaining-{Minute,
					// Hour,Day,Month} plus the matching limits on each completed
					// request but reports nothing on an empty probe. Recording only
					// on the 429 branch below left the statusline stuck at
					// "[saia —]" no matter how much traffic went through it — the
					// row was seeded from metadata and never updated. The parser is
					// header-driven and self-guarding (it ignores responses that
					// carry no such headers), so calling it on the success path is
					// safe for every provider; note both the 200-with-error-body
					// and the degenerate-body cases already continued above, so
					// this only sees real completions.
					s.usage.recordRateLimit(choice.Upstream.Provider, candidate.Header)
					// OpenRouter meters :free models (and the openrouter/free
					// router) against a per-UTC-day request cap with no readable
					// API for ordinary keys, so count locally for the statusline.
					if choice.Upstream.Provider == "openrouter" && models.OpenRouterFreeModel(choice.Upstream.Model) {
						models.RecordORFreeRequest()
					}
				}
				*oreq = *routeReq
				return p, candidate, choice.Upstream, nil
			}

			body, _ := io.ReadAll(candidate.Body)
			candidate.Body.Close()
			candidate.Body = io.NopCloser(bytes.NewReader(body))
			accountExhausted := isOpenRouterDailyLimit(body)
			// A provider-stated reset window (codex's usage_limit_reached with
			// resets_in_seconds) is a subscription quota WINDOW that resets, not a
			// spent allocation: it must park the route temporarily, never open the
			// permanent provider circuit.
			statedWindow := parseRateLimitReset(body)
			providerExhausted := (accountExhausted || isFreeUsageLimit(body)) && statedWindow <= 0
			sawThrottle = true
			if providerExhausted {
				s.exhaustProviderRoutes(choice.Upstream)
				// Mark the provider exhausted for the statusline. SAIA and other
				// free tiers that should NOT permanently retire still get cleared
				// on the next good 200 (setExhausted(...,false)).
				s.usage.setExhausted(choice.Upstream.Provider, true)
			} else {
				s.limitRoute(choice.Upstream, false)
				// A temporary 429 parks the route for a cooldown window so the
				// next turn starts elsewhere instead of re-probing the throttled
				// route first every few seconds (the glm-5.2:free 131-hits bug).
				// When the provider states its own reset window in the body, park
				// for that instead — the fixed ladder re-probes a long quota window
				// every few minutes and burns more of the same quota.
				if statedWindow > 0 {
					s.parkRouteForWindow(choice.Upstream, statedWindow)
				} else {
					s.parkRoute(choice.Upstream)
				}
			}
			// Capture any rate-limit response headers for the provider so the
			// statusline can show remaining-request counts even for providers
			// without a live usage endpoint.
			s.usage.recordRateLimit(choice.Upstream.Provider, candidate.Header)
			if !providerExhausted {
				temporary = true
			}
			// The body may state the window when the Retry-After header is absent
			// (the codex backend's resets_in_seconds).
			lastRetryAfter = parseRetryAfter(candidate.Header.Get("Retry-After"))
			if lastRetryAfter <= 0 {
				lastRetryAfter = statedWindow
			}
			lastPayload, lastBody, lastResp, lastUsed, lastRequest = p, body, candidate, choice.Upstream, routeReq
			kind := "temporary rate limit"
			if accountExhausted {
				kind = "OpenRouter daily free allowance exhausted"
			} else if providerExhausted {
				kind = "provider free allocation exhausted"
			}
			log.Printf("ultra-zen proxy: %s for %s; rotating (%s)", kind, choice.Model, truncate(string(body), 200))
		}

		if !temporary || round == retries {
			break
		}
		delay := lastRetryAfter
		if delay <= 0 {
			delay = backoff * time.Duration(1<<round)
		}
		if delay > maxRateLimitWait {
			log.Printf("ultra-zen proxy: backoff %s exceeds the %s ceiling; giving up on this round's retry loop", delay, maxRateLimitWait)
			break
		}
		// Only say "throttled" when a route actually answered with a throttle
		// class this round; a round that failed purely on transport errors is an
		// outage, and calling it a throttle sent users chasing rate limits that
		// never existed.
		if sawThrottle {
			log.Printf("ultra-zen proxy: every available route is throttled; retrying in %s", delay)
		} else {
			log.Printf("ultra-zen proxy: every available route failed transiently; retrying in %s", delay)
		}
		if err := sleepContext(ctx, delay); err != nil {
			return nil, nil, Upstream{}, err
		}
	}

	if lastResp != nil {
		lastResp.Body = rewindPeeked(io.NopCloser(bytes.NewReader(nil)), lastBody)
	}
	if lastRequest != nil {
		*oreq = *lastRequest
	}
	// Every route was unreachable (no HTTP response at all) — surface the actual
	// transport error so handleMessages reports a 502, not a bogus "429 all models
	// exhausted". A transient 503/500 (which produced a real response) still
	// returns the last upstream body through lastResp above.
	if lastResp == nil && lastCallErr != nil {
		return nil, nil, Upstream{}, lastCallErr
	}
	return lastPayload, lastResp, lastUsed, nil
}

// recordRetryServed performs the success accounting for the 400-retry path in
// handleMessages, mirroring the in-loop bookkeeping in forwardWithRateLimit.
// Like the main loop, the accounting only runs when the 200's body
// classifies as a real completion: several gateways serve error objects or
// empty choices with HTTP 200, and the main path rotates past those without
// counting them — a retry round must not bump the :free tally for a body the
// main path would reject. The peeked prefix is rewound, so the caller still
// receives the full response. The failed 400 attempt itself was never
// metered by OpenRouter (a rejected request does not spend a :free slot), so
// a gated-in retry 200 counts exactly once — no double-counting across the
// original round and the retry.
func (s *Server) recordRetryServed(u Upstream, resp *http.Response) {
	prefix := peekPrefix(resp.Body)
	resp.Body = rewindPeeked(resp.Body, prefix)
	if classifyUpstreamBody(prefix) != bodyOK {
		return
	}
	// Aligned with the main loop's success branch: a proven-good 200 promotes
	// the route, clears any cooldown, and books the usage.
	s.promoteRoute(s.poolIndexOf(u))
	s.clearRouteCooldown(u)
	s.usage.recordRequest(u.Provider)
	s.usage.setExhausted(u.Provider, false)
	if u.Provider == "openrouter" && models.OpenRouterFreeModel(u.Model) {
		models.RecordORFreeRequest()
	}
}

// poolIndexOf resolves an upstream back to its rotation-pool index, or -1 for
// a route outside the pool (the legacy no-fallback primary, a worker model, an
// index -1 selectable). promoteRoute/clearRouteCooldown no-op on -1.
func (s *Server) poolIndexOf(u Upstream) int {
	if !sameUpstream(u, s.primary()) && len(s.cfg.Fallbacks) > 0 {
		for i, f := range s.cfg.Fallbacks {
			if sameUpstream(u, f) {
				return 1 + i
			}
		}
		return -1
	}
	if sameUpstream(u, s.primary()) {
		return 0
	}
	return -1
}

// routeOrder returns every non-exhausted pool route, starting at the most
// recently successful one. Without a pool it returns the request's primary
// route (which may be the legacy worker model). round is the retry round of
// the current request: round 0 honours temporary parks from earlier turns,
// later rounds ignore parks set by earlier rounds of the same request (but
// never permanent exhaustion).
func (s *Server) routeOrder(primary Upstream, round int) []routeChoice {
	if len(s.cfg.Fallbacks) == 0 {
		// No pool to rotate to: still honour the identity-keyed park/exhaust
		// state so a window-parked single route is not re-probed head-of-line
		// on every turn. The caller reads an empty order as "cooling down"
		// (coolDownAwait) or "exhausted". On retry rounds of the same request
		// a temporary park set by an earlier round must not empty the order.
		s.poolMu.Lock()
		defer s.poolMu.Unlock()
		key := identifyUpstream(primary)
		if s.exhausted[key] || s.windowParkedLocked(key) || (round == 0 && !s.parkUntilLocked(key).IsZero()) {
			return nil
		}
		return []routeChoice{{Upstream: primary, index: -1}}
	}
	// The pool is a fixed conceptual array: [cfg primary, fallback 0..n].
	// Every route carries its canonical pool index so the rotation cursor stays
	// aligned even when /model selects a fallback as this request's primary.
	// Route STATE (parks/exhausted/dead) is keyed by upstream identity, never by
	// slot: slot 0 is the CURRENT primary, which a /model switch may replace.
	type entry struct {
		u     Upstream
		index int
	}
	primaryUp := s.primary()
	pool := make([]entry, 0, 1+len(s.cfg.Fallbacks))
	pool = append(pool, entry{primaryUp, 0})
	for i, f := range s.cfg.Fallbacks {
		pool = append(pool, entry{f, 1 + i})
	}

	s.poolMu.Lock()
	defer s.poolMu.Unlock()

	out := make([]routeChoice, 0, len(pool))
	// Dedupe by upstream identity (base+key+model), not by pool slot, so two
	// routes never collapse or duplicate just because slot numbers shifted.
	seenUpstreams := make(map[string]bool, len(pool))
	// An explicit /model selection (primary != the configured launch model) is
	// authoritative and must be attempted first, even if its pool route was
	// previously marked exhausted (FreeUsageLimitError opened the provider
	// circuit) or denied (403). Auto-rotation exhaustion governs only the
	// automatic pool and must never override a deliberate user pick.
	explicit := !sameUpstream(primary, s.primary())

	// The request's primary (the /model-selected route when one is active)
	// goes first, deduped against the pool so the same gateway isn't tried
	// twice. Everything else is walked in activeRoute rotation order.
	var primIdx = -1
	for _, e := range pool {
		if sameUpstream(e.u, primary) {
			primIdx = e.index
			seenUpstreams[identifyUpstream(e.u)] = true
			break
		}
	}
	if explicit {
		if primIdx >= 0 {
			// Attempt the explicit pool route FIRST even if that upstream is
			// marked exhausted — the user deliberately picked it.
			out = append(out, routeChoice{Upstream: primary, index: primIdx, explicit: true})
			seenUpstreams[identifyUpstream(pool[primIdx].u)] = true
		} else {
			// A full-catalog model outside the pool: attempt once, bypassing
			// the dead/park sets. index -1 is safe: limitRoute/promoteRoute no-op
			// on negatives and the identity-keyed park state applies to it
			// directly, so it is tried once and then the pool rotates.
			out = append(out, routeChoice{Upstream: primary, index: -1, explicit: true})
			seenUpstreams[identifyUpstream(primary)] = true
		}
	} else {
		if primIdx >= 0 && s.routeEligibleLocked(primIdx, round) {
			out = append(out, routeChoice{Upstream: primary, index: primIdx})
			seenUpstreams[identifyUpstream(pool[primIdx].u)] = true
		} else if primIdx < 0 {
			// The /model-selected route is a full-catalog model that is NOT in the
			// rotation pool (its provider was loaded for advertising but the pool was
			// capped). Attempt it first anyway — index -1 is safe: limitRoute and
			// promoteRoute no-op on negatives and the identity-keyed park state
			// applies directly. A route permanently retired this session
			// (retireRoute) is skipped so it is not re-tried first on every request.
			if !s.selectableDead(primary) {
				out = append(out, routeChoice{Upstream: primary, index: -1})
				seenUpstreams[identifyUpstream(primary)] = true
			}
		}
	}
	for offset := 0; offset < len(pool); offset++ {
		idx := (s.activeRoute + offset) % len(pool)
		if seenUpstreams[identifyUpstream(pool[idx].u)] {
			continue
		}
		if s.routeEligibleLocked(idx, round) {
			out = append(out, routeChoice{Upstream: pool[idx].u, index: idx})
			seenUpstreams[identifyUpstream(pool[idx].u)] = true
		}
	}
	return out
}

// sameUpstream reports whether two upstreams point at the same model on the
// same gateway (ignoring the provider label, which may differ in spelling).
func sameUpstream(a, b Upstream) bool {
	return a.Model == b.Model && a.BaseURL == b.BaseURL && a.APIKey == b.APIKey
}

// identifyUpstream is the canonical identity key for all per-route state
// (parks, exhausted, deadSelectable): base URL + API key + model. Pool slot 0
// changes identity on a mid-session /model switch and a non-pool selectable
// has no slot at all, so slot numbers must never key route state.
func identifyUpstream(u Upstream) string {
	return u.BaseURL + "\x00" + u.APIKey + "\x00" + u.Model
}

// limitRoute advances the rotation cursor off a route that just failed, and
// marks the upstream permanently exhausted when permanent is set. Route STATE is
// keyed by upstream identity; the cursor is a plain pool offset, so it only
// advances while there is more than one slot.
func (s *Server) limitRoute(u Upstream, permanent bool) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if permanent {
		s.exhausted[identifyUpstream(u)] = true
	}
	poolLen := 1 + len(s.cfg.Fallbacks)
	for offset := 1; offset <= poolLen; offset++ {
		next := (s.activeRoute + offset) % poolLen
		if !s.poolSlotExhaustedLocked(next) {
			s.activeRoute = next
			return
		}
	}
}

// poolSlotExhaustedLocked reports whether the upstream currently occupying pool
// slot idx is permanently exhausted. Callers must hold poolMu.
func (s *Server) poolSlotExhaustedLocked(idx int) bool {
	u, ok := s.poolSlot(idx)
	if !ok {
		return false
	}
	return s.exhausted[identifyUpstream(u)]
}

// parkRoute puts an upstream on a temporary-failure cooldown: one more strike
// extends the park, following the repeat-offense ladder below. This is what
// stops a 429/5xx/transient-400 route from being re-probed head-of-line on
// every turn forever (the glm-5.2:free 131-hits bug). A provider-stated window
// park already in force is never shortened by the ladder.
func (s *Server) parkRoute(u Upstream) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	p := s.routeParkFor(identifyUpstream(u))
	p.strikes++
	ladder := s.clockNow().Add(routeCooldownTTL(p.strikes))
	if p.window {
		// Already parked for a provider window: only extend, never cut short.
		if ladder.After(p.until) {
			p.until = ladder
		}
		return
	}
	p.until = ladder
}

// parkRouteForWindow parks an upstream for a window the provider itself stated
// (e.g. the codex backend's "resets_in_seconds"). The fixed cooldown ladder is
// wrong for these: a 5-hour subscription window is not helped by a 5-minute
// park, and re-probing every 5-15 minutes just burns more of the same quota.
// The window is capped at maxProviderParkWindow so a nonsense value cannot park
// a route forever. A later strike-ladder park never shortens it, and a longer
// statement replaces an earlier shorter one.
func (s *Server) parkRouteForWindow(u Upstream, window time.Duration) {
	if window <= 0 {
		return
	}
	if window > maxProviderParkWindow {
		window = maxProviderParkWindow
	}
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	p := s.routeParkFor(identifyUpstream(u))
	p.window = true
	if until := s.clockNow().Add(window); until.After(p.until) {
		p.until = until
	}
}

// routeCooldownTTL is the repeat-offense ladder: the 1st temporary failure
// parks the route for 5 minutes, the 2nd for 15, the 3rd and every one after
// for 60 (capped). Counting only offenses keeps the ladder deterministic; a
// good 200 clears the count so the next incident starts at 5 minutes.
func routeCooldownTTL(offenses int) time.Duration {
	switch {
	case offenses <= 1:
		return 5 * time.Minute
	case offenses == 2:
		return 15 * time.Minute
	default:
		return 60 * time.Minute
	}
}

// clearRouteCooldown forgets an upstream's temporary-failure history (strikes
// and park). Called on a good 200: the route proved healthy, so a future failure
// must start a fresh 5-minute park, not an escalated one.
func (s *Server) clearRouteCooldown(u Upstream) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	delete(s.parks, identifyUpstream(u))
}

// coolDownAwait reports whether at least one ROTATION-POOL upstream is inside a
// temporary cooldown park, and the soonest such expiry. When every route is
// ineligible and nothing responded, this distinguishes an all-parked
// (cooling-down) pool from an all-permanently-exhausted one, so handleMessages
// can emit an honest "retry in a few minutes" instead of the misleading "every
// free model is exhausted". Pools are the only thing auto-rotation can wait on:
// a parked route outside the pool is simply not in this request's route order.
func (s *Server) coolDownAwait() (parked bool, soonest time.Time) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	now := s.clockNow()
	poolLen := 1 + len(s.cfg.Fallbacks)
	for idx := 0; idx < poolLen; idx++ {
		u, ok := s.poolSlot(idx)
		if !ok {
			continue
		}
		if until := s.parkUntilLocked(identifyUpstream(u)); !until.IsZero() && now.Before(until) {
			if soonest.IsZero() || until.Before(soonest) {
				soonest = until
			}
		}
	}
	return !soonest.IsZero(), soonest
}

// cooldownMinutes rounds an unexpired cooldown wait to a whole minute for the
// "retry in ~Nm" message. It never reports 0m (a route cooling down is still
// cooling down), and any sub-minute or already-expired wait reads as ~1m so the
// message always names a positive window.
func cooldownMinutes(wait time.Duration) int {
	if wait < 0 {
		wait = 0
	}
	mins := int(wait.Round(time.Minute) / time.Minute)
	if mins < 1 {
		mins = 1
	}
	return mins
}

// retireRoute permanently retires a failed route. The retirement is keyed by
// upstream identity, so it lands correctly for pool routes AND for a non-pool
// selectable (index -1), which has no slot to mark.
func (s *Server) retireRoute(choice routeChoice) {
	s.limitRoute(choice.Upstream, true)
}

// selectableDead reports whether a route was permanently retired this session.
// Callers must hold poolMu (routeOrder already does).
func (s *Server) selectableDead(u Upstream) bool {
	return s.exhausted[identifyUpstream(u)]
}

// exhaustProviderRoutes opens the circuit for every route on the exhausted
// free provider. Daily allocations belong to the provider/account rather than
// one model, so trying sibling models only wastes requests. A route on the
// other provider remains available and receives the interrupted request.
func (s *Server) exhaustProviderRoutes(current Upstream) {
	if len(s.cfg.Fallbacks) == 0 {
		return
	}
	routes := make([]Upstream, 0, 1+len(s.cfg.Fallbacks))
	routes = append(routes, s.primary())
	routes = append(routes, s.cfg.Fallbacks...)
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	for _, route := range routes {
		if providerFamily(route) == providerFamily(current) &&
			siteOf(route) == siteOf(current) &&
			route.APIKey == current.APIKey {
			s.exhausted[identifyUpstream(route)] = true
		}
	}
}

func providerFamily(upstream Upstream) string {
	if upstream.Provider != "" {
		return upstream.Provider
	}
	base := strings.ToLower(strings.TrimRight(upstream.BaseURL, "/"))
	switch {
	case strings.Contains(base, "openrouter.ai/"):
		return "openrouter"
	case strings.Contains(base, "opencode.ai/zen"):
		return "opencode"
	default:
		return base
	}
}

// isZenUpstream reports whether a route is served by an opencode Zen gateway
// (go tier or free tier). Zen is the only gateway that requires the
// x-opencode-session routing header; sending it elsewhere is pointless and
// could confuse stricter proxies, so the header is gated on this.
func isZenUpstream(upstream Upstream) bool {
	return strings.Contains(upstream.Provider, "opencode") ||
		strings.Contains(strings.ToLower(upstream.BaseURL), "opencode.ai/zen")
}

// siteOf normalizes the upstream's base URL to its site, so a daily-limit
// exhaust on one provider site (e.g. api-inference.modelscope.ai) does not
// retire a healthy sibling site's route (e.g. api-inference.modelscope.cn),
// which uses an independent allocation even though it shares Provider+APIKey.
func siteOf(upstream Upstream) string {
	return strings.ToLower(strings.TrimRight(upstream.BaseURL, "/"))
}

func (s *Server) promoteRoute(index int) {
	if index < 0 {
		return
	}
	s.poolMu.Lock()
	s.activeRoute = index
	s.poolMu.Unlock()
}

// waitOpenRouterSlot serializes OpenRouter starts to the free tier's documented
// requests-per-minute pace. The pace is account-shared: a flock-protected file
// keyed by API key holds the next committed slot, so concurrent ultra-zen
// processes using the same account collectively respect the real RPM instead of
// each pacing independently at NxRPM. Concurrent Claude subagents also wait
// here instead of bursting into avoidable 429 responses.
func (s *Server) waitOpenRouterSlot(ctx context.Context, baseURL string) error {
	if s.cfg.OpenRouterRPM <= 0 || !strings.Contains(strings.ToLower(baseURL), "openrouter.ai/") {
		return nil
	}
	interval := time.Minute / time.Duration(s.cfg.OpenRouterRPM)
	// The in-process gate keeps this Server's own starts ordered even when the
	// pace file is unavailable; the shared file provides cross-process pacing.
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	return waitAccountOpenRouterSlot(ctx, interval, s.primary().APIKey)
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isFreeUsageLimit(body []byte) bool {
	msg := strings.ToLower(string(body))
	// NOTE: the ChatGPT/codex backend's {"type":"usage_limit_reached",...} is
	// deliberately NOT matched here. It is a subscription quota WINDOW that
	// resets (resets_in_seconds), not a spent free allocation: matching it would
	// exhaust the provider for the rest of the session, so a 5-hour window would
	// permanently hide the account's models with no way back. The 429 branch
	// parks such a route for the window the body states instead
	// (parseRateLimitReset), so it is treated as temporary and returns on its own.
	return strings.Contains(msg, "freeusagelimiterror") ||
		strings.Contains(msg, "free usage limit") ||
		strings.Contains(msg, "free allocation") ||
		strings.Contains(msg, "gousagelimiterror") ||
		strings.Contains(msg, "insufficient_quota") ||
		strings.Contains(msg, "exceeded your current quota") ||
		// ModelScope's daily free-tier cap words its 429s this way
		// ("...is temporarily rate-limited upstream" for soft throttles vs
		// the account-daily exhaustion below).
		strings.Contains(msg, "daily limit") ||
		strings.Contains(msg, "daily quota") ||
		strings.Contains(msg, "requests limit reached")
}

// isTransientUpstreamFailure reports a 400 body that is really an availability
// failure wearing a client-error status code — today's instance is zen-go's
// {"type":"server_error","message":"Error from provider (Console): Upstream
// request failed: Model is unavailable."}. Only this class rotates to another
// pool route: a 400 that names a bad param (invalid_request_error), a context
// length, or moderation stays on the same upstream so handleMessages' halving
// retry can fix it.
//
// The body is parsed structurally first. A lowercased substring scan over the
// raw bytes is too fragile: a pretty-printed body ("type" : "server_error",
// spaces around the colon) missed the literal `"type":"server_error"` and fell
// through to the halving retry on a dead route — exactly the mismatch the live
// gateway produced ("transient availability 400" logged against a route that
// answered "Model is unavailable."). Structural parsing also lets a recognized
// NON-server type (invalid_request_error, context_length, data_inspection_failed)
// short-circuit to false even when its message happens to wrap an
// "Upstream request failed" provider note — those must reach the halving
// retry, never rotate.
func isTransientUpstreamFailure(body []byte) bool {
	var payload struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		typ, msg := payload.Type, payload.Message
		if payload.Error != nil {
			if payload.Error.Type != "" {
				typ = payload.Error.Type
			}
			if payload.Error.Message != "" {
				msg = payload.Error.Message
			}
		}
		// A parsed body that names a recognized NON-server error type is a
		// genuine request-shaped 400: it belongs to the halving retry, even if
		// its message wraps an upstream/provider note.
		if typ != "" && !strings.EqualFold(strings.TrimSpace(typ), "server_error") {
			return false
		}
		if strings.EqualFold(strings.TrimSpace(typ), "server_error") {
			return true
		}
		// No explicit (or an unrecognized) type: fall back to the message
		// heuristic. Only "model is unavailable" counts here — it is a strong,
		// specific availability signal with no request-shaped reading. The
		// generic wrapper "upstream request failed" is deliberately NOT a
		// standalone trigger: many gateways prefix every error with it, so a
		// bare {"error":{"message":"Upstream request failed"}} (no type) is a
		// request-shaped 400 that must still reach the halving retry (pinned by
		// TestRetryServedAppliesBodyGate). "upstream request failed" therefore
		// rotates only when a server_error type confirms it, via the branch
		// above.
		//
		// "has no provider supported" is ModelScope's wording for a catalog
		// entry that no backend serves at all. It arrives as a 400 with no type
		// field, so the typ gate above does not catch it, and without this it
		// falls to the halving retry on a permanently dead route — the halving
		// cannot help because the request was never the problem. The phrase is
		// specific to this condition and has no request-shaped reading, so it is
		// safe to rotate on. It is not a permanent access denial for the account
		// (other accounts may be served), so the route is rotated past without
		// being retired.
		lower := strings.ToLower(strings.TrimSpace(msg))
		return strings.Contains(lower, "model is unavailable") ||
			strings.Contains(lower, "has no provider supported")
	}
	// Non-JSON fallback: keep the old lowercased substring scan. Here
	// "upstream request failed" is a generic wrapper, so it must co-occur with
	// a server_error type to count.
	msg := strings.ToLower(string(body))
	if strings.Contains(msg, "model is unavailable") {
		return true
	}
	return strings.Contains(msg, "upstream request failed") &&
		strings.Contains(msg, `"type":"server_error"`)
}

// classifyUpstreamBody peeks at a 200 response body prefix and decides whether
// it is a usable completion, an upstream error object, or a degenerate
// completion with no output at all. Several gateways (e.g. ModelScope) return
// error objects and empty completions with HTTP 200; without this check the
// proxy would hand Claude Code an empty assistant turn instead of rotating.
const (
	bodyOK int = iota
	bodyError
	bodyDegenerate
)

// classifyUpstreamBody peeks at a 200 response body prefix and decides whether
// it is a usable completion, an upstream error object, or a degenerate
// completion with no output at all. Several gateways (e.g. ModelScope) return
// error objects and empty completions with HTTP 200; without this check the
// proxy would hand Claude Code an empty assistant turn instead of rotating.
//
// The classifier is deliberately structural rather than text-substring based.
// Naive substring matching over the raw prefix misclassifies legitimate SSE
// streams: gateways emit ": keep-alive" comment lines before the first real
// data chunk, and a usage-only chunk can carry an empty "choices":[] or
// "choices":null inside the first 64KB. Treating those as degenerate would
// permanently retire a healthy free model (limitRoute permanent + OnUnavailable),
// which is exactly what broke the free cycle in the field.
func classifyUpstreamBody(prefix []byte) int {
	if len(prefix) == 0 {
		return bodyDegenerate
	}
	// SSE streams are identified by their framing, not their chunk content.
	// Strip leading SSE comment/keepalive lines (": keep-alive", blanks) so a
	// stream that opens with keepalive comments is still recognized as a stream
	// and treated as bodyOK no matter what a usage-only chunk inside it says.
	trimmed := bytes.TrimLeft(prefix, " \t\r\n")
	if bytes.HasPrefix(trimmed, []byte(":")) {
		// Strip leading SSE comment/keepalive lines (": keep-alive", blanks) so
		// a stream that opens with keepalive comments is recognized as a stream.
		trimmed = stripSSEComments(trimmed)
	}
	// SSE framing is bodyOK by construction: a real degenerate stream still
	// emits data: lines, so never classify by the content of a chunk. JSON-array
	// framing (OpenAI batch style) is likewise a usable response.
	if bytes.HasPrefix(trimmed, []byte("data:")) ||
		bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.HasPrefix(trimmed, []byte("[")) {
		return bodyOK
	}

	// Non-streaming JSON: parse structurally. Only call it degenerate when the
	// top-level choices is null/empty AND there is no top-level error object.
	var payload struct {
		Error   *json.RawMessage `json:"error"`
		Choices json.RawMessage  `json:"choices"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		// Not JSON at all (or a fragment). Treat an explicit error-looking
		// object as error, otherwise assume OK so we never retire on a guess.
		lower := strings.ToLower(string(trimmed))
		if strings.Contains(lower, `"error":`) && !strings.Contains(lower, `"choices":`) {
			return bodyError
		}
		return bodyOK
	}
	if payload.Error != nil {
		return bodyError
	}
	// choices == null, "[]", or absent => no output at all.
	if len(payload.Choices) == 0 || string(payload.Choices) == "null" || string(payload.Choices) == "[]" {
		return bodyDegenerate
	}
	return bodyOK
}

// stripSSEComments removes leading SSE comment lines (": keep-alive", blank
// lines, ": openai beta") so classification sees the first real data line.
// It returns the input starting AT that first real line — not after it, which
// silently discarded the very line the caller needs to inspect the framing of.
func stripSSEComments(p []byte) []byte {
	rest := p
	for {
		line, rem, ok := bytes.Cut(rest, []byte("\n"))
		if !ok {
			return rest
		}
		line = bytes.TrimRight(line, "\r")
		trimmedLine := bytes.TrimLeft(line, " \t")
		if bytes.HasPrefix(trimmedLine, []byte(":")) || len(bytes.TrimSpace(line)) == 0 {
			rest = rem
			continue
		}
		return rest
	}
}

func isModelAccessDenied(body []byte) bool {
	msg := strings.ToLower(string(body))
	return strings.Contains(msg, "does not have access to this model") ||
		strings.Contains(msg, "model access denied") ||
		// opencode Zen gates some models by region/account opt-in; the gateway
		// answers 403 with a RegionError body.
		strings.Contains(msg, "requires explicit opt in") ||
		strings.Contains(msg, "only available hosted in") ||
		// Zen's free tier (zen/v1) is gated to the OpenCode client itself: every
		// free model answers 403 FreeTierError for any other caller, forever.
		// Without this the route never retires, so rotation keeps handing
		// requests to a model that can only ever 403 — one such route served
		// nothing but 403s for hours while staying eligible in the pool.
		strings.Contains(msg, "freetiererror") ||
		strings.Contains(msg, "free tier can only be used from within") ||
		// OpenRouter routes some :free endpoints only to callers it has
		// registered as agentic harnesses. The gate is explicit in the payload
		// ("failed_routing_step":"Gate Free Endpoints by Agentic Harness") and
		// no request header satisfies it — sending HTTP-Referer/X-Title still
		// answers 403 — so the deny is permanent for this account and the route
		// must retire. Without this the body matched no signature above, the
		// route stayed eligible, and every rotation re-offered it: one install
		// logged 120 denials of thinkingmachines/inkling-small:free with zero
		// retirements, surfacing the 403 to Claude Code instead of failing over.
		// Match the stable tail (not the model name, which varies) so other
		// harness-gated models retire the same way.
		strings.Contains(msg, "is only available on agentic harnesses")
}

func isOpenRouterDailyLimit(body []byte) bool {
	msg := strings.ToLower(string(body))
	return strings.Contains(msg, "free-models-per-day") ||
		strings.Contains(msg, "free models per day") ||
		strings.Contains(msg, "unlock 1000 free model requests")
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds >= 0 {
		return time.Duration(seconds * float64(time.Second))
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

// rateLimitWindow is the reset information a 429 body may carry. Fields are
// raw so ONE malformed field (e.g. resets_at as an ISO string) cannot discard
// the whole parse and lose a perfectly good resets_in_seconds sitting next to
// it — encoding/json rejects the entire document on a single type mismatch.
type rateLimitWindow struct {
	ResetsInSeconds   json.RawMessage `json:"resets_in_seconds"`
	ResetsAt          json.RawMessage `json:"resets_at"`
	ResetAfterSeconds json.RawMessage `json:"reset_after_seconds"`
}

// asSeconds parses a raw field as a positive number of seconds, tolerating a
// quoted number ("11881") that some providers send.
func asSeconds(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f, f > 0
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return v, v > 0
		}
	}
	return 0, false
}

// asUnixSeconds parses a raw timestamp field as a unix time in seconds. Some
// providers send milliseconds; a value that large as seconds lands absurdly far
// in the future (year ~60000), so it is reinterpreted as millis. A quoted ISO
// 8601 string is parsed as a wall-clock time too.
func asUnixSeconds(raw json.RawMessage) (int64, bool) {
	if v, ok := asSeconds(raw); ok {
		const millisCutoff = 1e12 // ~year 33658 in seconds; anything above is millis
		if v >= millisCutoff {
			v /= 1000
		}
		return int64(v), true
	}
	if len(raw) == 0 {
		return 0, false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
			return t.Unix(), true
		}
	}
	return 0, false
}

// duration renders the window as a wait: resets_in_seconds is preferred (it
// needs no clock agreement), reset_after_seconds next, and the resets_at unix
// timestamp only when no countdown is present.
func (w rateLimitWindow) duration() time.Duration {
	if v, ok := asSeconds(w.ResetsInSeconds); ok {
		return time.Duration(v * float64(time.Second))
	}
	if v, ok := asSeconds(w.ResetAfterSeconds); ok {
		return time.Duration(v * float64(time.Second))
	}
	if at, ok := asUnixSeconds(w.ResetsAt); ok {
		if delay := time.Until(time.Unix(at, 0)); delay > 0 {
			return delay
		}
	}
	return 0
}

// parseRateLimitReset extracts the reset window a provider states in its 429
// BODY. Several backends that omit a Retry-After header describe the wait in
// the payload instead, and there is no single shape: the ChatGPT/codex backend
// nests everything under "error" —
//
//	{"error":{"type":"usage_limit_reached","plan_type":"plus",
//	          "limit_window_minutes":300,"resets_at":1795645507,
//	          "resets_in_seconds":8574}}
//
// — while openrouter-style providers put resets_at / reset_after_seconds at the
// top level. Both are accepted. Without this the proxy fell back to its 2s
// exponential ladder and re-probed a window-limited account every few seconds.
func parseRateLimitReset(body []byte) time.Duration {
	var payload struct {
		rateLimitWindow
		Error *rateLimitWindow `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0
	}
	if d := payload.duration(); d > 0 {
		return d
	}
	if payload.Error != nil {
		return payload.Error.duration()
	}
	return 0
}

// anthropicErrorBody rewrites an upstream error body into the Anthropic error
// envelope Claude Code parses. Non-Anthropic backends answer with their own
// shapes — the codex backend's {"type":"usage_limit_reached","message":...},
// FastAPI's {"detail":...}, bare strings — and passing those through left the
// client with an error it could not classify (and, on a 429, could not tell
// from a malformed response). A body already in the Anthropic envelope is
// returned byte-identical so provider detail is never lost.
func anthropicErrorBody(status int, body []byte) []byte {
	var probe struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
		Detail  any    `json:"detail"`
	}
	if err := json.Unmarshal(body, &probe); err == nil {
		switch probe.Error.Type {
		case "api_error", "rate_limit_error", "invalid_request_error", "authentication_error",
			"permission_error", "not_found_error", "request_too_large", "overloaded_error":
			return body // already Anthropic-shaped
		}
	}
	msg := ""
	if err := json.Unmarshal(body, &probe); err == nil {
		switch {
		case probe.Error.Message != "":
			msg = probe.Error.Message
		case probe.Message != "":
			msg = probe.Message
		case probe.Type != "":
			msg = probe.Type
		case probe.Detail != nil:
			if s, ok := probe.Detail.(string); ok {
				msg = s
			} else if b, err := json.Marshal(probe.Detail); err == nil {
				msg = string(b)
			}
		}
	}
	msg = strings.TrimSpace(msg)
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	typ := "api_error"
	switch {
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		typ = "invalid_request_error"
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusForbidden:
		typ = "permission_error"
	case status == http.StatusNotFound:
		typ = "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		typ = "request_too_large"
	case status == http.StatusServiceUnavailable:
		typ = "overloaded_error"
	}
	out, err := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
	if err != nil {
		return body
	}
	return out
}

// forwardTo marshals the OpenAI request and sends it to one gateway route,
// returning the marshalled payload and raw upstream response. The Responses-API
// kind (codex-sub) is translated to the Responses wire format and posted to
// {base}/responses instead of chat/completions.
func (s *Server) forwardTo(ctx context.Context, upstream Upstream, oreq *openAIRequest) (payload []byte, resp *http.Response, err error) {
	if upstream.Kind == UpstreamResponses {
		payload, err = toResponses(oreq)
		if err != nil {
			return nil, nil, fmt.Errorf("translate to responses: %w", err)
		}
		resp, err = sendResponses(ctx, upstream, payload)
		return payload, resp, err
	}
	payload, err = json.Marshal(oreq)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal request: %w", err)
	}
	upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	upstreamReq.Header.Set("Authorization", "Bearer "+upstream.APIKey)
	upstreamReq.Header.Set("Content-Type", "application/json")
	if isZenUpstream(upstream) && s.cfg.SessionID != "" {
		// Zen routes a conversation to one backend bucket by this id
		// (prompt-cache affinity). Without it the gateway rejects the
		// request with 400 MissingSessionID and nothing is served.
		upstreamReq.Header.Set("x-opencode-session", s.cfg.SessionID)
	}
	resp, err = httpClient().Do(upstreamReq)
	return payload, resp, err
}

// truncate returns s trimmed of leading/trailing whitespace, capped at n chars.
func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// reject logs and emits an Anthropic-shaped error response. It exists so
// every writeError exit in handleMessages is observable: previously a session
// could end on an error the proxy logged nowhere, leaving only the client's
// redacted UI as evidence.
func (s *Server) reject(w http.ResponseWriter, status int, typ, message string) {
	log.Printf("ultra-zen proxy: request error %d %s: %s", status, typ, message)
	writeError(w, status, typ, message)
}

// dumpFailingRequest writes the full request payload + upstream error to
// ~/.cache/ultra-zen/last-400.json so the exact failing request can be
// inspected without truncation. Overwrites on each 400. The route fields are
// stamped from the upstream that ACTUALLY served the failing request, not the
// launch config: with a fallback pool the dump used to name the primary model
// even when a completely different gateway 400'd, which misdirected triage.
func (s *Server) dumpFailingRequest(used Upstream, upstreamErr []byte, payload []byte) {
	dir := os.Getenv("HOME") + "/.cache/ultra-zen"
	// 0700/0600: the dump holds the full request payload — the entire
	// conversation, including any file contents Claude Code read into context.
	// World-readable modes would expose it to every local user, which matters
	// on the shared-key multi-user setup this tool supports.
	_ = os.MkdirAll(dir, 0700)
	dump := struct {
		Model       string          `json:"model"`
		Upstream    string          `json:"upstream"`
		MaxTokens   int             `json:"max_tokens"`
		Request     json.RawMessage `json:"request"`
		UpstreamErr json.RawMessage `json:"upstream_error"`
	}{
		Model:       used.Model,
		Upstream:    used.BaseURL,
		Request:     json.RawMessage(payload),
		UpstreamErr: json.RawMessage(upstreamErr),
	}
	var p struct {
		MaxTokens int `json:"max_tokens"`
	}
	_ = json.Unmarshal(payload, &p)
	dump.MaxTokens = p.MaxTokens
	b, _ := json.MarshalIndent(dump, "", "  ")
	_ = os.WriteFile(dir+"/last-400.json", b, 0600)
}

// nonStreamResponse converts a non-streaming upstream response to Anthropic.
// Claude Code always requests streaming, so this path is rarely exercised; for
// the Responses kind we read the buffered SSE (the codex backend always streams
// even for a non-stream caller), replay the translated chat chunks into a
// synthetic openAIResponse, and translate that.
func (s *Server) nonStreamResponse(w http.ResponseWriter, resp *http.Response, model, kind string) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		s.reject(w, 502, "api_error", "read gateway response: "+err.Error())
		return
	}
	if kind == UpstreamResponses {
		// Replay the Responses SSE into chat-completions chunks and fold them
		// into an openAIResponse.
		chunks := collectChatChunks(body)
		if len(chunks) == 0 {
			s.reject(w, 502, "api_error", "empty responses stream from codex backend")
			return
		}
		oresp := chunksToOpenAIResponse(chunks)
		anthropic := oresp.toAnthropic(model)
		out, err := json.Marshal(anthropic)
		if err != nil {
			s.reject(w, 502, "api_error", "encode translated response: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(out)
		return
	}
	var oresp openAIResponse
	if err := json.Unmarshal(body, &oresp); err != nil {
		s.reject(w, 502, "api_error", "parse gateway response: "+err.Error())
		return
	}
	anthropic := oresp.toAnthropic(model)
	out, err := json.Marshal(anthropic)
	if err != nil {
		// Never hand Claude Code a 200 with an empty body — it surfaces as an
		// unexplained API error with no way to tell what went wrong.
		s.reject(w, 502, "api_error", "encode translated response: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(out)
}

// collectChatChunks replays a buffered Responses SSE body into chat-completions
// chunks, in order.
func collectChatChunks(body []byte) []chatChunk {
	var chunks []chatChunk
	sc := newScanner(bytes.NewReader(body))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		if cs, ok := responsesEventToChatChunks(payload); ok {
			chunks = append(chunks, cs...)
		}
	}
	return chunks
}

// chunksToOpenAIResponse folds translated chat-completions chunks into a
// non-streaming openAIResponse for translation. Tool calls arrive whole in the
// output_item.done chunk; text accumulates across delta chunks.
func chunksToOpenAIResponse(chunks []chatChunk) openAIResponse {
	var resp openAIResponse
	var text strings.Builder
	var usage *chatUsage
	finish := ""
	for _, c := range chunks {
		if resp.ID == "" {
			resp.ID = c.ID
		}
		if c.Usage != nil {
			usage = c.Usage
		}
		for _, ch := range c.Choices {
			// The Responses adapter reports the turn's ending in finish_reason
			// (stop for response.completed, length for an incomplete turn). Keep
			// the last one: dropping it made a truncated turn look clean.
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			if ch.Delta.Content != "" {
				text.WriteString(ch.Delta.Content)
			}
			for _, tc := range ch.Delta.ToolCalls {
				choice := openAIChoice{Index: ch.Index, FinishReason: "tool_calls"}
				choice.Message.Role = "assistant"
				choice.Message.ToolCalls = append(choice.Message.ToolCalls, openAITool{
					ID:   tc.ID,
					Type: "function",
					Function: openAIToolFunc{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
				resp.Choices = append(resp.Choices, choice)
			}
		}
	}
	if text.Len() > 0 && len(resp.Choices) == 0 {
		if finish == "" {
			finish = "stop"
		}
		choice := openAIChoice{Index: 0, FinishReason: finish}
		choice.Message.Role = "assistant"
		choice.Message.Content = text.String()
		resp.Choices = append(resp.Choices, choice)
	}
	if usage != nil {
		resp.Usage.PromptTokens = usage.PromptTokens
		resp.Usage.CompletionTokens = usage.CompletionTokens
	}
	return resp
}

// streamResponse streams the upstream response to the client. For the
// Responses-API kind the upstream body is a Responses SSE stream that is first
// translated into chat-completions chunks, which relayStream then converts to
// the Anthropic SSE stream Claude Code reads. The serving route is parked on
// a degenerate empty turn so the next turn starts on a healthier route; park
// state is keyed by upstream identity, so non-pool routes park correctly too.
func (s *Server) streamResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, model, kind string, route Upstream) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	var body io.Reader = resp.Body
	if kind == UpstreamResponses {
		body = responsesSSEStream(r.Context(), resp.Body)
	}
	st, err := relayStream(w, body, model)
	if err != nil {
		// Only the protocol-complete empty-turn failure costs the serving route
		// a cooldown park: the live text_blocks=1 / output_tokens=0 / end_turn
		// stop where the gateway surfaced a complete but content-free turn. A
		// relay that died AFTER real content reached the user already served
		// tokens, and a relay that died before any content (premature EOF,
		// connection drop, stall) is a transport condition, not the route
		// serving empty turns — neither gets a park, just the log line.
		if errors.Is(err, errEmptyTurn) {
			s.parkRoute(route)
			log.Printf("ultra-zen proxy stream: empty turn from %s (text_blocks=%d tool_blocks=%d output_tokens=%d); parking route %s/%s",
				model, st.textBlocks, len(st.toolStarted), st.output, route.Provider, route.Model)
		} else {
			log.Printf("ultra-zen proxy stream: %v", err)
		}
		return
	}
	// A genuine completion proves the route works: clear any prior empty-turn
	// park so a future failure starts a fresh 5-minute cooldown, not an
	// escalated one. The main forward loop already cleared the cooldown on the
	// 200, so this is a redundant-but-harmless safety net for the stream path.
	s.clearRouteCooldown(route)
}

// writeError emits an Anthropic-shaped error response.
func writeError(w http.ResponseWriter, status int, typ, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    typ,
			"message": message,
		},
	}
	out, _ := json.Marshal(body)
	w.Write(out)
}

func httpClient() *http.Client {
	return &http.Client{Timeout: 0} // no overall timeout; streaming can be long
}

// rewindingBody wraps an upstream response body so a peeked prefix is replayed
// before the remaining stream, while Close still releases the underlying
// connection. io.NopCloser would have swallowed Close, and net/http only
// cancels the upstream request context (reaping the connection) once the body
// is closed or fully read — an unclosed peeked body leaked the upstream
// goroutine for as long as the handler had it open.
type rewindingBody struct {
	prefix []byte
	rest   io.ReadCloser
}

func (b *rewindingBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	return b.rest.Read(p)
}

func (b *rewindingBody) Close() error { return b.rest.Close() }

// rewindPeeked replaces resp.Body with a ReadCloser that replays prefix and
// still closes the original body.
func rewindPeeked(body io.ReadCloser, prefix []byte) io.ReadCloser {
	return &rewindingBody{prefix: prefix, rest: body}
}

// peekPrefix reads just enough of an upstream response body to classify it,
// without ever waiting for a full buffer that may never arrive.
//
// The old implementation called io.ReadFull(body, 64KiB), which demands
// exactly 64 KiB or EOF. OpenAI-compatible gateways routinely end an SSE
// stream with "data: [DONE]" and then leave the socket open, so the proxy sat
// in that read until the backend closed (or forever): every streaming turn was
// buffered and its first byte delayed by seconds. Probes measured 6-second
// time-to-first-byte on a turn whose whole payload was 719 bytes.
//
// Classification only needs (a) the first non-comment line for SSE framing and
// (b) enough bytes to parse a small JSON error/degenerate body. So this reads
// in rounds and returns as soon as the prefix is decidable:
//
//   - SSE framing (data:/event:/[) is decided by the first real line → return.
//   - A complete JSON object is decided by parsing it → return.
//   - Otherwise keep reading, but each round is capped by peekRoundBytes so a
//     trickling upstream still releases the client instead of blocking.
//
// The returned prefix must be replayed via rewindPeeked: nothing is consumed
// from the client's perspective.
func peekPrefix(body io.Reader) []byte {
	const (
		peekMaxBytes   = 64 * 1024
		peekRoundBytes = 4 * 1024
	)
	prefix := make([]byte, 0, peekRoundBytes)
	chunk := make([]byte, peekRoundBytes)
	for len(prefix) < peekMaxBytes {
		// A single Read returns whatever is available — it does not wait for
		// the buffer to fill. That is the whole point: the proxy stops as soon
		// as the classification is known or the upstream pauses.
		n, err := body.Read(chunk)
		if n > 0 {
			prefix = append(prefix, chunk[:n]...)
			if peekDecidable(prefix) {
				return prefix
			}
		}
		if err != nil {
			return prefix
		}
	}
	return prefix
}

// peekDecidable reports whether the accumulated prefix is already enough to
// classify the body, so the peek can stop early.
func peekDecidable(prefix []byte) bool {
	trimmed := bytes.TrimLeft(prefix, " \t\r\n")
	if len(trimmed) == 0 {
		return false // nothing but whitespace so far; keep reading
	}
	// Strip leading SSE comment/keepalive lines, then judge the framing. An SSE
	// stream is decided by its first real line — waiting for the body's end
	// would block on a backend that keeps the socket open after [DONE].
	probe := trimmed
	if bytes.HasPrefix(probe, []byte(":")) {
		probe = stripSSEComments(probe)
		if len(bytes.TrimSpace(probe)) == 0 {
			return false // only comments so far
		}
	}
	if bytes.HasPrefix(probe, []byte("data:")) ||
		bytes.HasPrefix(probe, []byte("event:")) ||
		bytes.HasPrefix(probe, []byte("[")) {
		return true
	}
	// A JSON body is decidable once it parses completely (or, failing that,
	// once a top-level "error" key is visible: classifyUpstreamBody treats an
	// unparseable error-looking object as bodyError).
	var payload struct {
		Error   *json.RawMessage `json:"error"`
		Choices json.RawMessage  `json:"choices"`
	}
	if err := json.Unmarshal(trimmed, &payload); err == nil {
		return true
	}
	lower := strings.ToLower(string(trimmed))
	return strings.Contains(lower, `"error":`)
}

// Port returns the configured listen port.
func (s *Server) Port() int { return s.cfg.Port }

// hasInteractiveTools reports whether the tool list includes tools that only
// appear in the main Claude Code loop (AskUserQuestion, Skill, etc.).
// Sub-agents/Workflow workers never see these, so their absence reliably
// identifies a background request that can use the cheaper worker model.
func hasInteractiveTools(tools []anthropicTool) bool {
	for _, t := range tools {
		switch t.Name {
		case "AskUserQuestion", "Skill", "EnterPlanMode", "ExitPlanMode":
			return true
		}
	}
	return false
}
