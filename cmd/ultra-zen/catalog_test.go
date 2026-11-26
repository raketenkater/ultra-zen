package main

import (
	"testing"

	"github.com/raketenkater/ultra-zen/internal/claude"
	"github.com/raketenkater/ultra-zen/internal/models"
	"github.com/raketenkater/ultra-zen/internal/proxy"
)

// findUpstream returns the first selectable upstream matching provider+model,
// or nil.
func findUpstream(t *testing.T, ups []proxy.Upstream, provider, id string) *proxy.Upstream {
	t.Helper()
	for i := range ups {
		if ups[i].Provider == provider && ups[i].Model == id {
			return &ups[i]
		}
	}
	return nil
}

// countProvider returns how many modelInfos carry the given provider tag.
func countProvider(infos []proxy.ModelInfo, provider string) int {
	n := 0
	for _, m := range infos {
		if m.Provider == provider {
			n++
		}
	}
	return n
}

// TestBuildAdvertisedCatalog_OpenCodeGoPrimary covers assignment A:
// opencode-go is the primary; its paid and free models both surface exactly
// once in modelInfos even when zenList repeats them (the zen catalog is
// skipped for an opencode-go primary, so no duplicate "opencode-go" entries);
// selectable upstreams carry the right Base and the primary key; the primary's
// selected model is absent from selectable.
func TestBuildAdvertisedCatalog_OpenCodeGoPrimary(t *testing.T) {
	const goBase = "https://go.example"
	const mainBase = "https://main.example"

	paid := models.Model{ID: "glm-5.1", Name: "GLM-5.1", Base: goBase, Free: false, ContextLength: 128000}
	free := models.Model{ID: "glm-5.1-free", Name: "GLM-5.1 Free", Base: mainBase, Free: true, ContextLength: 64000}
	primaryList := []models.Model{paid, free}

	infos, selectable := buildAdvertisedCatalog(
		"opencode-go", "glm-5.1",
		primaryList, primaryList, nil, // zenList == primaryList (dedup target)
		nil, nil,
		"key-abc", "zenKey", "orKey",
		nil,
		"openai", "acc-1",
		nil, "", "",
	)

	// Both models present exactly once, no duplicate "opencode-go" entries.
	if got := countProvider(infos, "opencode-go"); got != 2 {
		t.Fatalf("expected exactly 2 opencode-go modelInfos, got %d", got)
	}
	seenPaid, seenFree := false, false
	for _, m := range infos {
		if m.Provider != "opencode-go" {
			t.Fatalf("unexpected provider %q in output", m.Provider)
		}
		if m.ID == "glm-5.1" && m.ContextLength == 128000 {
			seenPaid = true
		}
		if m.ID == "glm-5.1-free" && m.ContextLength == 64000 {
			seenFree = true
		}
	}
	if !seenPaid || !seenFree {
		t.Fatalf("expected both paid and free opencode-go models in modelInfos (paid=%v free=%v)", seenPaid, seenFree)
	}

	// Selected model absent from selectable.
	if u := findUpstream(t, selectable, "opencode-go", "glm-5.1"); u != nil {
		t.Fatalf("selected primary model glm-5.1 should be absent from selectable, got %+v", *u)
	}
	// Non-selected primary model present with primary key + correct base.
	freeUp := findUpstream(t, selectable, "opencode-go", "glm-5.1-free")
	if freeUp == nil {
		t.Fatalf("expected glm-5.1-free selectable upstream")
	}
	if freeUp.BaseURL != mainBase {
		t.Errorf("glm-5.1-free BaseURL = %q, want %q", freeUp.BaseURL, mainBase)
	}
	if freeUp.APIKey != "key-abc" {
		t.Errorf("glm-5.1-free APIKey = %q, want primary key", freeUp.APIKey)
	}
	if freeUp.Kind != "openai" || freeUp.AccountID != "acc-1" {
		t.Errorf("primary selectable upstream should inherit Kind/AccountID, got kind=%q account=%q", freeUp.Kind, freeUp.AccountID)
	}
	if freeUp.Model != "glm-5.1-free" || freeUp.ContextLength != 64000 {
		t.Errorf("glm-5.1-free upstream Model/ContextLength mismatch: %+v", freeUp)
	}
}

// TestBuildAdvertisedCatalog_BYOPrimary covers assignment B: a BYO primary
// (saia) renders its models, a non-primary BYO provider (modelscope) is present
// and keys via freeTierKeys, the selected saia model is absent from selectable,
// and saia's selectable upstreams inherit primaryKind + accountID.
func TestBuildAdvertisedCatalog_BYOPrimary(t *testing.T) {
	saiaSelected := models.Model{ID: "saia-1", Name: "SAIA 1", Base: "https://saia.example", Free: false, ContextLength: 32000}
	saiaOther := models.Model{ID: "saia-2", Name: "SAIA 2", Base: "https://saia.example", Free: false, ContextLength: 16000}
	msModel := models.Model{ID: "ms-1", Name: "MS 1", Base: "https://modelscope.example", Free: true, ContextLength: 8000}

	infos, selectable := buildAdvertisedCatalog(
		"saia", "saia-1",
		[]models.Model{saiaSelected, saiaOther},
		[]models.Model{models.Model{ID: "zen-1", Base: "https://zen.example", Free: true}},
		[]models.Model{models.Model{ID: "or-1", Base: "https://or.example", Free: true}},
		map[string][]models.Model{"modelscope": {msModel}},
		[]string{"saia", "modelscope"},
		"key-saia", "zenKey", "orKey",
		map[string]string{"modelscope": "key-ms"},
		"responses", "acc-77",
		nil, "", "",
	)

	if got := countProvider(infos, "saia"); got != 2 {
		t.Fatalf("expected 2 saia modelInfos, got %d", got)
	}
	if got := countProvider(infos, "modelscope"); got != 1 {
		t.Fatalf("expected 1 modelscope modelInfo, got %d", got)
	}

	// Selected saia model absent from selectable.
	if u := findUpstream(t, selectable, "saia", "saia-1"); u != nil {
		t.Fatalf("selected saia model saia-1 should be absent from selectable, got %+v", *u)
	}
	// Non-selected saia model inherits Kind/AccountID.
	saiaOtherUp := findUpstream(t, selectable, "saia", "saia-2")
	if saiaOtherUp == nil {
		t.Fatalf("expected saia-2 selectable upstream")
	}
	if saiaOtherUp.Kind != "responses" || saiaOtherUp.AccountID != "acc-77" {
		t.Errorf("saia selectable upstream should inherit Kind/AccountID, got kind=%q account=%q", saiaOtherUp.Kind, saiaOtherUp.AccountID)
	}
	if saiaOtherUp.APIKey != "key-saia" {
		t.Errorf("saia-2 APIKey = %q, want primary key", saiaOtherUp.APIKey)
	}
	// Modelscope model keys via freeTierKeys.
	msUp := findUpstream(t, selectable, "modelscope", "ms-1")
	if msUp == nil {
		t.Fatalf("expected modelscope selectable upstream")
	}
	if msUp.APIKey != "key-ms" {
		t.Errorf("modelscope APIKey = %q, want freeTierKeys value", msUp.APIKey)
	}
	if msUp.Kind != "" || msUp.AccountID != "" {
		t.Errorf("non-primary BYO upstream should not inherit Kind/AccountID, got kind=%q account=%q", msUp.Kind, msUp.AccountID)
	}
}

// TestBuildAdvertisedCatalog_KeyResolution covers assignment C: an openrouter
// model keys via openRouterKey, an opencode-go (non-primary) model via zenKey.
func TestBuildAdvertisedCatalog_KeyResolution(t *testing.T) {
	infos, selectable := buildAdvertisedCatalog(
		"saia", "saia-1",
		[]models.Model{models.Model{ID: "saia-1", Base: "https://saia.example", Free: false}},
		[]models.Model{models.Model{ID: "zen-1", Base: "https://zen.example", Free: true}},
		[]models.Model{models.Model{ID: "or-1", Base: "https://or.example", Free: true}},
		nil, nil,
		"key-saia", "key-zen", "key-or",
		nil,
		"openai", "acc-1",
		nil, "", "",
	)

	zenUp := findUpstream(t, selectable, "opencode-go", "zen-1")
	if zenUp == nil {
		t.Fatalf("expected opencode-go zen-1 selectable upstream")
	}
	if zenUp.APIKey != "key-zen" {
		t.Errorf("opencode-go APIKey = %q, want zenKey", zenUp.APIKey)
	}
	orUp := findUpstream(t, selectable, "openrouter", "or-1")
	if orUp == nil {
		t.Fatalf("expected openrouter or-1 selectable upstream")
	}
	if orUp.APIKey != "key-or" {
		t.Errorf("openrouter APIKey = %q, want openRouterKey", orUp.APIKey)
	}
	// Sanity: both providers present in modelInfos.
	if countProvider(infos, "opencode-go") != 1 || countProvider(infos, "openrouter") != 1 {
		t.Fatalf("expected one opencode-go and one openrouter modelInfo, got %d/%d",
			countProvider(infos, "opencode-go"), countProvider(infos, "openrouter"))
	}
}

// TestBuildAdvertisedCatalog_DedupByOOverlap covers assignment D: the same
// (provider,id) listed twice from a BYO overlap is not double-added.
func TestBuildAdvertisedCatalog_DedupByOOverlap(t *testing.T) {
	m := models.Model{ID: "ms-1", Name: "MS 1", Base: "https://ms.example", Free: true, ContextLength: 8000}

	infos, selectable := buildAdvertisedCatalog(
		"saia", "saia-1",
		[]models.Model{models.Model{ID: "saia-1", Base: "https://saia.example", Free: false}},
		nil, nil,
		// same provider listed twice in byoProviders -> overlap
		map[string][]models.Model{"modelscope": {m, m}},
		[]string{"modelscope", "modelscope"},
		"key-saia", "zenKey", "orKey",
		map[string]string{"modelscope": "key-ms"},
		"openai", "acc-1",
		nil, "", "",
	)

	if got := countProvider(infos, "modelscope"); got != 1 {
		t.Fatalf("expected exactly 1 modelscope modelInfo after dedup, got %d", got)
	}
	// The two identical models also dedup within a single list.
	count := 0
	for _, m2 := range infos {
		if m2.Provider == "modelscope" && m2.ID == "ms-1" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected ms-1 exactly once in modelInfos, got %d", count)
	}
	if len(selectable) != 1 || selectable[0].Model != "ms-1" {
		t.Fatalf("expected a single selectable ms-1 upstream, got %+v", selectable)
	}
}

// TestBuildAdvertisedCatalog_FreeMarkersSurviveMerge pins requirement 4: the
// Free flag — the sole input to the " (free)" display marker and the free/paid
// tier grouping at /v1/models — must survive the merge for every provider
// (openrouter :free, zen *-free, BYO free tier), and the gateway-cache
// display names built from modelInfos must keep the free marker exactly once.
func TestBuildAdvertisedCatalog_FreeMarkersSurviveMerge(t *testing.T) {
	orFree := models.Model{ID: "vendor/small:free", Name: "Small", Base: models.OpenRouterBase, Free: true, ContextLength: 100000}
	orPaid := models.Model{ID: "vendor/big", Name: "Big", Base: models.OpenRouterBase, Free: false}
	zenFree := models.Model{ID: "glm-5.2-free", Name: "GLM 5.2 Free", Base: models.MainBase, Free: true}
	msFree := models.Model{ID: "Qwen/Qwen3", Name: "Qwen3", Base: models.ModelScopeBase, Free: true}

	infos, _ := buildAdvertisedCatalog(
		"opencode-go", "glm-5.2",
		[]models.Model{zenFree},
		nil, // zenList nil: opencode-go is primary, merged via primaryList
		[]models.Model{orFree, orPaid},
		map[string][]models.Model{"modelscope": {msFree}},
		[]string{"modelscope"},
		"key", "zenKey", "orKey",
		map[string]string{"modelscope": "key-ms"},
		"openai", "",
		nil, "", "",
	)

	freeOf := func(provider, id string) *bool {
		for _, m := range infos {
			if m.Provider == provider && m.ID == id {
				return &m.Free
			}
		}
		return nil
	}
	check := func(provider, id string, want bool) {
		t.Helper()
		got := freeOf(provider, id)
		if got == nil {
			t.Fatalf("%s/%s missing from merged catalog", provider, id)
		}
		if *got != want {
			t.Fatalf("%s/%s Free = %v, want %v", provider, id, *got, want)
		}
	}
	check("openrouter", "vendor/small:free", true)
	check("openrouter", "vendor/big", false)
	check("opencode-go", "glm-5.2-free", true)
	check("modelscope", "Qwen/Qwen3", true)

	// Mirror main.go's gateway-cache rendering: the OpenRouter free marker is
	// applied from m.Free (never from the id), WithFreeMarker stays idempotent,
	// and non-openrouter free models keep their own free tag.
	display := proxy.ModelDisplayName("Small", "openrouter")
	marked := claude.WithFreeMarker(display)
	if marked != "Small — OpenRouter (free)" {
		t.Fatalf("openrouter free display = %q", marked)
	}
	if again := claude.WithFreeMarker(marked); again != marked {
		t.Fatalf("free marker not idempotent: %q -> %q", marked, again)
	}
}

// TestBuildAdvertisedCatalog_CodexSelectable pins the "codex can be selected
// too" requirement: a session launched on another provider must still advertise
// the ChatGPT subscription's models, and each one must be routable with the
// Responses wire protocol + account header (without them a /model pick would be
// posted to /chat/completions unauthenticated). The subscription is never a free
// tier, so nothing here may carry Free=true.
func TestBuildAdvertisedCatalog_CodexSelectable(t *testing.T) {
	zen := models.Model{ID: "glm-5.2-free", Base: "https://zen.example", Free: true}
	codexModel := models.Model{ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol", Base: models.CodexSubBase, Free: false, ContextLength: 400000}

	infos, selectable := buildAdvertisedCatalog(
		"opencode-go", "glm-5.2-free",
		[]models.Model{zen}, nil, nil,
		nil, nil,
		"zen-key", "zenKey", "orKey",
		nil,
		"", "",
		[]models.Model{codexModel}, "codex-token", "acct-42",
	)

	if got := countProvider(infos, "codex"); got != 1 {
		t.Fatalf("expected the codex model advertised, got %d rows", got)
	}
	for _, m := range infos {
		if m.Provider == "codex" && m.Free {
			t.Fatalf("codex model advertised as free: %+v", m)
		}
	}
	up := findUpstream(t, selectable, "codex", "gpt-6.2-sol")
	if up == nil {
		t.Fatalf("expected a selectable codex upstream, got %+v", selectable)
	}
	if up.Kind != proxy.UpstreamResponses {
		t.Errorf("codex upstream Kind = %q, want %q", up.Kind, proxy.UpstreamResponses)
	}
	if up.AccountID != "acct-42" {
		t.Errorf("codex upstream AccountID = %q, want acct-42", up.AccountID)
	}
	if up.APIKey != "codex-token" {
		t.Errorf("codex upstream APIKey = %q, want the subscription token", up.APIKey)
	}
	if up.BaseURL != models.CodexSubBase {
		t.Errorf("codex upstream BaseURL = %q, want %q", up.BaseURL, models.CodexSubBase)
	}
}

// TestBuildAdvertisedCatalog_CodexPrimaryNotDuplicated: when codex IS the
// primary, the catalog comes in via primaryList (already carrying Kind/Account),
// so the codex block must not add a second copy.
func TestBuildAdvertisedCatalog_CodexPrimaryNotDuplicated(t *testing.T) {
	codexModel := models.Model{ID: "gpt-6.2-sol", Base: models.CodexSubBase, Free: false}

	infos, selectable := buildAdvertisedCatalog(
		"codex", "gpt-6.2-sol",
		[]models.Model{codexModel}, nil, nil,
		nil, nil,
		"tok", "zenKey", "orKey",
		nil,
		proxy.UpstreamResponses, "acct-1",
		[]models.Model{codexModel}, "tok", "acct-1",
	)

	if got := countProvider(infos, "codex"); got != 1 {
		t.Fatalf("codex primary duplicated: %d modelInfos", got)
	}
	if len(selectable) != 0 {
		t.Fatalf("the selected codex model must stay on the primary route, got %+v", selectable)
	}
}

// TestResetCodexGlobalsForProvider pins the fix for a stale-subscription launch:
// `uz --provider codex` (or a TUI codex-sub pick) sets codexSub/codexAccountID,
// but a later provider change (TUI row, pool promotion) must not inherit them.
// Left set, the proxy would post to {OpenRouter|Zen base}/responses with the
// Responses wire protocol and the ChatGPT-Account-ID header, and the session
// dies on every turn while the launch banner looks normal.
func TestResetCodexGlobalsForProvider(t *testing.T) {
	cases := []struct {
		provider string
		wantSub  bool
		wantAcct string
	}{
		{"codex", true, "acct-42"},
		{"codex-sub", false, ""},
		{"openrouter", false, ""},
		{"opencode-go", false, ""},
		{"groq", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			// A prior codex detection left both globals populated.
			codexSub = true
			codexAccountID = "acct-42"
			resetCodexGlobalsForProvider(tc.provider)
			if codexSub != tc.wantSub {
				t.Errorf("codexSub = %v, want %v", codexSub, tc.wantSub)
			}
			if codexAccountID != tc.wantAcct {
				t.Errorf("codexAccountID = %q, want %q", codexAccountID, tc.wantAcct)
			}
		})
	}
}
