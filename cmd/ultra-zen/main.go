// Command ultra-zen launches Claude Code backed by an opencode Zen model.
//
// It reads the opencode-go API key from opencode's auth store, lists the
// models available on the Zen gateway, lets you pick one, starts a local
// Anthropic->OpenAI translation proxy, and execs `claude` pointed at it.
//
// Usage:
//
//	ultra-zen                 # interactive model selector, then launch claude
//	ultra-zen <model>         # skip the selector, use this model id
//	ultra-zen <model> -- <args>   # pass args through to claude
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/raketenkater/ultra-zen/internal/auth"
	"github.com/raketenkater/ultra-zen/internal/claude"
	"github.com/raketenkater/ultra-zen/internal/codex"
	"github.com/raketenkater/ultra-zen/internal/keys"
	"github.com/raketenkater/ultra-zen/internal/models"
	"github.com/raketenkater/ultra-zen/internal/proxy"
	"github.com/raketenkater/ultra-zen/internal/tui"
	"github.com/raketenkater/ultra-zen/internal/workflow"
)

// Version is set at build time via -ldflags. Falls back to "dev" in local builds.
var Version = "dev"

// autoSourceMaxRoutes caps how many routes a single provider contributes to the
// automatic free pool. A daily free allocation is account-wide (the proxy
// retires a provider's routes together on exhaustion), so sibling models only
// help against per-model failures; an uncapped catalog would bury the
// cross-provider routes that actually survive an exhausted account. The cap
// applies AFTER intelligence ranking, so these are the provider's smartest
// free models; 5 keeps breadth (per-model 429s vary) without letting a huge
// catalog bury other providers.
const autoSourceMaxRoutes = 5

// autoSourceOrder is the display order for probing other BYO free-tier
// providers during automatic pool discovery (after the active provider, Zen,
// and OpenRouter). Only providers with an already-stored key are ever loaded.
var autoSourceOrder = []string{"modelscope", "groq", "cerebras", "huggingface", "cohere", "saia"}

// codexSub is set when the --provider codex launch auto-detected the ChatGPT
// subscription (no explicit --codex-url). It switches the proxy's upstream wire
// protocol to the Responses API and threads the ChatGPT-Account-ID header.
var codexSub bool

// codexAccountID is the ChatGPT account id from ~/.codex/auth.json, sent as the
// ChatGPT-Account-ID header on codex-sub requests.
var codexAccountID string

// codexClientVersion returns the client_version string for the ChatGPT backend
// model catalog, mirroring the installed codex CLI ("" falls back to a sensible
// default the backend accepts).
func codexClientVersion() string {
	if v := codex.Version(); v != "" {
		return v
	}
	return "0.147.0"
}

// resetCodexGlobalsForProvider clears the codex-subscription globals unless the
// FINAL launch provider is codex. codexSub/codexAccountID are set whenever the
// subscription is detected (--provider codex, or a TUI codex-sub pick), but a
// later TUI pick or free-pool promotion can reassign the provider away from
// codex. Left stale they switch the proxy to the Responses wire protocol on a
// non-codex base and send the ChatGPT-Account-ID header to a third-party
// gateway — every turn fails while the banner still looks normal.
func resetCodexGlobalsForProvider(provider string) {
	if provider != "codex" {
		codexSub = false
		codexAccountID = ""
	}
}

// modelFlag is a repeatable, comma-friendly model list. Keeping each selected
// model explicit makes a free pool deterministic while still allowing the
// convenient `--free-model a,b,c` spelling.
type modelFlag []string

func (f *modelFlag) String() string { return strings.Join(*f, ",") }

func (f *modelFlag) Set(value string) error {
	for _, id := range strings.Split(value, ",") {
		if id = strings.TrimSpace(id); id != "" {
			*f = append(*f, id)
		}
	}
	return nil
}

// applySavedFreePool makes the TUI's last saved rotation the default for a
// direct model launch too. Explicit --free-model and --worker flags remain
// authoritative; an interactive launch gets the same state from tui.Run.
func applySavedFreePool(freeModels modelFlag, modelID string, cliWorkerRequested bool) (modelFlag, bool) {
	if len(freeModels) > 0 || modelID == "" || cliWorkerRequested {
		return freeModels, len(freeModels) > 0
	}
	for _, route := range tui.LoadFreePool() {
		_ = freeModels.Set(route.String())
	}
	return freeModels, len(freeModels) > 0
}

// tuiLaunchArgs records the finalized interactive choice rather than the raw
// argv that opened the picker. Without this, a TUI launch records no model and
// resume either opens the picker again or replays the model on the wrong
// default provider.
func tuiLaunchArgs(model, provider, worker, fast string, freeModels modelFlag, port, openRouterRPM int) []string {
	args := []string{model, "--provider", provider}
	if worker != "" {
		args = append(args, "--worker", worker)
	}
	// "auto" records as nothing: it is the default, and replaying an explicit
	// auto from an old session whose catalog has changed could pick differently
	// than the original launch did. "none" and explicit ids record verbatim.
	if fast != "" && fast != "auto" {
		args = append(args, "--fast-model", fast)
	}
	for _, route := range freeModels {
		args = append(args, "--free-model", route)
	}
	if port != 0 {
		args = append(args, "--port", strconv.Itoa(port))
	}
	if openRouterRPM != 20 {
		args = append(args, "--openrouter-rpm", strconv.Itoa(openRouterRPM))
	}
	return args
}

// splitFreeModelSpec accepts provider-qualified free routes while keeping bare
// OpenRouter model IDs backward compatible. The BYO-key providers
// (modelscope/groq/cerebras/huggingface/cohere/saia) mirror models.FreeTierProviders;
// codex is recognized but its models are subscription-backed (Free:false) and
// are rejected by addRoute. Examples:
//
//	opencode:deepseek-v4-flash-free
//	openrouter:qwen/qwen3-coder:free
//	modelscope:deepseek-ai/DeepSeek-V4-Flash
//	openrouter/free
func splitFreeModelSpec(value string) (provider, model string, err error) {
	value = strings.TrimSpace(value)
	switch {
	case strings.HasPrefix(value, "opencode:"):
		provider, model = "opencode-go", strings.TrimPrefix(value, "opencode:")
	case strings.HasPrefix(value, "opencode-go:"):
		provider, model = "opencode-go", strings.TrimPrefix(value, "opencode-go:")
	case strings.HasPrefix(value, "openrouter:"):
		provider, model = "openrouter", strings.TrimPrefix(value, "openrouter:")
	case strings.HasPrefix(value, "modelscope:"):
		provider, model = "modelscope", strings.TrimPrefix(value, "modelscope:")
	case strings.HasPrefix(value, "groq:"):
		provider, model = "groq", strings.TrimPrefix(value, "groq:")
	case strings.HasPrefix(value, "cerebras:"):
		provider, model = "cerebras", strings.TrimPrefix(value, "cerebras:")
	case strings.HasPrefix(value, "huggingface:"):
		provider, model = "huggingface", strings.TrimPrefix(value, "huggingface:")
	case strings.HasPrefix(value, "cohere:"):
		provider, model = "cohere", strings.TrimPrefix(value, "cohere:")
	case strings.HasPrefix(value, "saia:"):
		provider, model = "saia", strings.TrimPrefix(value, "saia:")
	case strings.HasPrefix(value, "codex:"):
		provider, model = "codex", strings.TrimPrefix(value, "codex:")
	default:
		provider, model = "openrouter", value
	}
	if strings.TrimSpace(model) == "" {
		return "", "", fmt.Errorf("free model specification %q has no model id", value)
	}
	return provider, model, nil
}

// freeTierModelsFor lists a provider's free models ordered for rotation:
// smartest-first when an Artificial Analysis score matches (ggrun's published
// catalog, refreshed daily), recency-first for models no score covers. The
// ranking feeds the automatic pool's per-source cap, so the smartest free
// models are the ones that make it into rotation.
func freeTierModelsFor(list []models.Model, provider string) []models.Model {
	free := make([]models.Model, 0, len(list))
	for _, model := range list {
		if model.Free {
			free = append(free, model)
		}
	}
	return models.SortFreeByIntelligence(models.SortByRecent(free, models.LoadRecent()), provider)
}

// freeTierModels keeps the provider-agnostic ordering (recency) for callers
// that are not building the rotation pool.
func freeTierModels(list []models.Model) []models.Model {
	free := make([]models.Model, 0, len(list))
	for _, model := range list {
		if model.Free {
			free = append(free, model)
		}
	}
	return models.SortByRecent(free, models.LoadRecent())
}

// advertisedModel is one provider/model pair advertised at /v1/models.
type advertisedModel struct {
	provider string
	m        models.Model
}

// buildAdvertisedCatalog merges the full model catalogs of every reachable
// provider into (a) the list Claude Code's /model command shows (cfg.Models)
// and (b) the selectable upstreams that make each advertised model routable.
// The primary provider's catalog comes first; OpenRouter, opencode Zen, the
// ChatGPT subscription, then the BYO free tiers follow. This deliberately
// widens the advertised/routable set beyond the capped automatic-rotation pool
// so /model no longer hides a provider's models — while leaving the rotation
// pool (cfg.Fallbacks) unchanged.
//
// primaryProvider is the active provider, selectedID the launch model the caller
// already routes via its primary Upstream. The selected model is omitted from
// the selectable set (it stays owned solely by the primary route so launch-time
// routing, incl. the orchestrator/worker split, is preserved). primaryKind and
// accountID carry the primary wire protocol + ChatGPT account id, inherited by
// the primary provider's other selectable models (codex-sub needs both). The
// free catalogs (zen/openrouter/BYO tiers) are already restricted to free models
// by their List functions, so no further free-filtering is applied here.
func buildAdvertisedCatalog(
	primaryProvider, selectedID string,
	primaryList, zenList, openRouterList []models.Model,
	freeTierLists map[string][]models.Model,
	byoProviders []string,
	key, zenKey, openRouterKey string,
	freeTierKeys map[string]string,
	primaryKind, accountID string,
	codexList []models.Model, codexKey, codexAccountID string,
) ([]proxy.ModelInfo, []proxy.Upstream) {
	var advs []advertisedModel
	seen := map[string]bool{}
	keyOf := func(p, id string) string { return p + "\x00" + id }
	add := func(p string, list []models.Model) {
		if list == nil {
			return
		}
		for _, m := range list {
			if k := keyOf(p, m.ID); seen[k] {
				continue
			}
			seen[keyOf(p, m.ID)] = true
			advs = append(advs, advertisedModel{provider: p, m: m})
		}
	}

	// Primary catalog first (paid + free; reachable with the primary key).
	add(primaryProvider, primaryList)
	// Each other provider's own free catalog, with its separately stored key.
	if primaryProvider != "opencode-go" {
		add("opencode-go", zenList)
	}
	if primaryProvider != "openrouter" {
		add("openrouter", openRouterList)
	}
	// The ChatGPT subscription, when the codex CLI is logged in. It is not a
	// free tier (Free is false), so it never enters the rotation pool — but it
	// must be advertised so /model and `uz switch` can reach it from a session
	// that was launched on another provider.
	if primaryProvider != "codex" {
		add("codex", codexList)
	}
	for _, p := range byoProviders {
		if p == primaryProvider {
			continue // already merged via primaryList
		}
		add(p, freeTierLists[p])
	}

	routeKey := func(p string) string {
		switch {
		case p == primaryProvider:
			return key
		case p == "opencode-go":
			return zenKey
		case p == "openrouter":
			return openRouterKey
		case p == "codex":
			return codexKey
		default:
			return freeTierKeys[p]
		}
	}

	modelInfos := make([]proxy.ModelInfo, 0, len(advs))
	selectable := make([]proxy.Upstream, 0, len(advs))
	for _, a := range advs {
		modelInfos = append(modelInfos, proxy.ModelInfo{
			ID: a.m.ID, Name: a.m.Name, Provider: a.provider, ContextLength: a.m.ContextLength, Free: a.m.Free,
		})
		if a.provider == primaryProvider && a.m.ID == selectedID {
			continue // primary model: owned solely by the primary route
		}
		u := proxy.Upstream{
			Provider: a.provider, BaseURL: a.m.Base, APIKey: routeKey(a.provider),
			Model: a.m.ID, ContextLength: a.m.ContextLength,
		}
		switch {
		case a.provider == primaryProvider:
			u.Kind = primaryKind
			u.AccountID = accountID
		case a.provider == "codex":
			// The Responses wire protocol + account header are per-backend, not
			// per-provider-name: without them an advertised codex model would be
			// posted to /chat/completions unauthenticated.
			u.Kind = proxy.UpstreamResponses
			u.AccountID = codexAccountID
		}
		selectable = append(selectable, u)
	}
	return modelInfos, selectable
}

// loadTUIProvider switches the primary backend when the all-provider start
// screen selects a model outside the provider main initially loaded. The TUI
// only offers providers whose credentials were discovered, so this path never
// opens another prompt; it resolves the same flag/env/store/auth precedence as
// the normal startup path and verifies the model list again before launch.
// resolveAgainstFullCatalog finds modelID in the already-loaded list and, on
// a miss, retries against the provider's COMPLETE catalog before giving up.
//
// list is narrowed, and not only for the TUI: without --all-models every
// entry point loads the Zen and BYO free tiers only, and caps OpenRouter's
// paid block to the most-used hundred of four hundred odd. So a perfectly
// real model — one the search screen just showed priced and listed, or one
// typed straight onto the command line — is routinely absent from it.
//
// Getting this wrong is worse than a bad error message. main's pool-promotion
// branch treats a missing primary as a dead route and silently launches
// something else, so a user who asked for xiaomi/mimo-v2.6-pro got a session
// on GLM-5.2 without being told. Only a model that is genuinely not served
// should ever reach that fallback.
//
// reload is called at most once, and only on a miss; a reload error leaves
// the original list and key untouched, because a transient catalog failure
// must not also destroy the list the caller already had.
func resolveAgainstFullCatalog(list []models.Model, key, modelID string, reload func() ([]models.Model, string, error)) (*models.Model, []models.Model, string) {
	if found := models.Find(list, modelID); found != nil {
		return found, list, key
	}
	if reload == nil {
		return nil, list, key
	}
	full, fullKey, err := reload()
	if err != nil {
		return nil, list, key
	}
	found := models.Find(full, modelID)
	if found == nil {
		return nil, list, key
	}
	return found, full, fullKey
}

func loadTUIProvider(client *http.Client, provider, authPath, openRouterFlag, apiFlag string, allModels bool) ([]models.Model, string, error) {
	switch {
	// Both spellings reach the ChatGPT subscription: the TUI names it
	// "codex-sub", the rest of the program (advertised ids, usage rows,
	// session records, RecordRecentRoute) uses the canonical "codex". Without
	// this case a TUI pick of a "codex" row — e.g. from "Recently used" after
	// a --provider codex launch — aborts with `unknown TUI provider "codex"`.
	case provider == "codex-sub", provider == "codex":
		// Re-detect the ChatGPT subscription (same path as the --provider codex
		// startup); sets the global flags so the proxy gets the Responses kind
		// and account id.
		auth, ok := codex.Detect()
		if !ok {
			return nil, "", fmt.Errorf("codex login is no longer available; run `codex login`")
		}
		if auth.NeedsRefresh() {
			if err := codex.Refresh(client, auth); err == nil {
				auth, _ = codex.Detect()
			}
		}
		codexSub = true
		codexAccountID = auth.AccountID
		list, err := models.ListCodexSub(client, models.CodexSubBase, auth.AccessToken, auth.AccountID, codexClientVersion())
		if err != nil {
			cached, cacheErr := models.ListCodexModelsFromCache(models.CodexSubBase)
			if cacheErr != nil {
				return nil, "", err
			}
			list = cached
		}
		return list, auth.AccessToken, nil
	case provider == "openrouter":
		key := models.ProviderKey(provider, openRouterFlag, "")
		if key == "" {
			return nil, "", fmt.Errorf("OpenRouter key is no longer available")
		}
		// Must match the primary fetch so a model picked in the picker (paid or
		// ranked) is found here too — otherwise models.Find returns nil and the
		// launch fails. Default = ranked with the free tier uncapped and the
		// paid weekly top capped; --all-models = full.
		if allModels {
			list, err := models.ListOpenRouterAll(client, key)
			return list, key, err
		}
		ranked, err := models.ListOpenRouterRanked(client, key)
		if err != nil {
			return nil, "", err
		}
		return models.CapOpenRouterPicker(ranked), key, nil
	case provider == "opencode-go":
		key := keys.Load("opencode-go")
		if key == "" {
			store, err := auth.Load(authPath)
			if err != nil {
				return nil, "", err
			}
			key, err = auth.KeyFor(store, "opencode-go")
			if err != nil {
				return nil, "", err
			}
		}
		list, err := models.List(client, key)
		return list, key, err
	default:
		_, ok := models.FreeTierProviders[provider]
		if !ok {
			return nil, "", fmt.Errorf("unknown TUI provider %q", provider)
		}
		key := models.ProviderKey(provider, apiFlag, "")
		if key == "" {
			return nil, "", fmt.Errorf("%s key is no longer available", provider)
		}
		list, err := models.ListFreeTierProvider(client, provider, key)
		return list, key, err
	}
}

func main() {
	// Subcommand dispatch (before flag parsing, which would choke on the
	// subcommand). `workflow-hook` is invoked by Claude Code's PreToolUse hook
	// to deterministically rewrite Workflow agent() scripts with a safe stallMs.
	if len(os.Args) > 1 && os.Args[1] == "workflow-hook" {
		workflow.RunHook()
		return
	}
	// `sessions` lists recorded resumable Claude Code sessions for this
	// directory; `resume` reopens one, replaying the launch it was recorded
	// under. See session.go.
	if len(os.Args) > 1 && (os.Args[1] == "sessions" || os.Args[1] == "resume") {
		cmdSessions(os.Args[1], os.Args[2:])
		return
	}
	// `keys` manages the persistent API-key store without the TUI. See keys.go.
	if len(os.Args) > 1 && os.Args[1] == "keys" {
		cmdKeys(os.Args[2:])
		return
	}
	// `switch` retargets the model of the session running in this directory,
	// without restarting Claude Code. See switch.go.
	if len(os.Args) > 1 && os.Args[1] == "switch" {
		cmdSwitch(os.Args[2:])
		return
	}
	// `usage` (alias `statusline`) prints a one-line per-provider usage snapshot
	// for Claude Code's statusline from the running proxy. Missing proxy => print
	// "no running ultra-zen proxy" and exit 0 so the statusline never error-spams.
	if len(os.Args) > 1 && (os.Args[1] == "usage" || os.Args[1] == "statusline") {
		cmdUsage()
		return
	}
	// `setup` installs the binary + `uz` symlink system-wide, verifies PATH,
	// and initialises the shared key store at /etc/ultra-zen/keys;
	// `setup providers` shows the per-provider key status table and adds
	// missing keys. See setup.go and setup_providers.go.
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		cmdSetup(os.Args[2:])
		return
	}
	// `update` upgrades the running binary to the latest release from GitHub.
	if len(os.Args) > 1 && os.Args[1] == "update" {
		cmdUpdate(os.Args[2:])
		return
	}

	// Self-heal: make sure a `uz` symlink exists next to the running binary so
	// the launcher is on PATH after any install path (go install, make install,
	// curl-pipe) that only drops the binary. Best-effort; never blocks a launch.
	ensureUZSymlink()

	// Redirect the proxy's log output (log.Printf in internal/proxy) to a file
	// instead of stderr. Claude Code's TUI owns stderr, so any log line written
	// there leaks into the front-end as garbled text. Write to
	// ~/.cache/ultra-zen/proxy.log so diagnostics are still available.
	redirectProxyLog()

	// The raw invocation, before flag parsing rewrites it, is what a later
	// `ultra-zen resume` replays to reproduce this exact launch.
	originalArgs := stripResumeArgs(os.Args[1:])

	var freeModels modelFlag
	var (
		authPath      = flag.String("auth", "", "path to opencode auth.json (default: auto)")
		provider      = flag.String("provider", "opencode-go", "backend provider: opencode-go, openrouter, saia, codex, or another supported free-tier provider")
		openRouterKey = flag.String("openrouter-key", "", "OpenRouter API key (or set OPENROUTER_API_KEY)")
		codexBaseURL  = flag.String("codex-url", "", "Codex endpoint base URL (or set CODEX_BASE_URL), e.g. http://127.0.0.1:8000/v1")
		codexKey      = flag.String("codex-key", "", "Codex endpoint API key (or set CODEX_API_KEY)")
		apiKey        = flag.String("api-key", "", "API key for --provider saia/groq/cerebras/huggingface/cohere/modelscope (or set that provider's env var)")
		workerModel   = flag.String("worker", "", "cheaper model for background sub-agents (orchestrator/worker split)")
		fastModel     = flag.String("fast-model", "", "cheap model for Claude Code's small-fast tier (permission classifier etc.); default auto-picks a flash-tier model from the same provider, \"none\" keeps every tier on the main model")
		openRouterRPM = flag.Int("openrouter-rpm", 20, "pace OpenRouter free requests per minute (0 disables pacing)")
		port          = flag.Int("port", 0, "local proxy listen port (0 = pick a free port per instance)")
		listOnly      = flag.Bool("list", false, "list available models and exit")
		allModels     = flag.Bool("all-models", false, "expose EVERY model (paid+free) from every provider; default shows every free OpenRouter model plus the top 100 most-used paid ones (by real usage)")
		proxyOnly     = flag.Bool("proxy-only", false, "start the proxy and block (for testing)")
		showVer       = flag.Bool("version", false, "print version and exit")
		resumeSession = flag.String("resume-session", "", "reopen a recorded ultra-zen session (session-id or \"latest\"); see `ultra-zen resume`")
	)
	flag.Var(&freeModels, "free-model", "free fallback as [openrouter:|opencode:]model; repeat or comma-separate (replaces --worker)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "ultra-zen — run Claude Code on opencode Zen or OpenRouter models")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Usage:")
		fmt.Fprintln(os.Stderr, "  ultra-zen                 # pick a model, then launch claude")
		fmt.Fprintln(os.Stderr, "  ultra-zen <model>         # use this model id")
		fmt.Fprintln(os.Stderr, "  ultra-zen <model> -- <args>   # pass args through to claude")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Providers:")
		fmt.Fprintln(os.Stderr, "  --provider opencode-go   Zen gateway go + free tier (default, reads opencode auth)")
		fmt.Fprintln(os.Stderr, "  --provider openrouter    OpenRouter free models (set OPENROUTER_API_KEY)")
		fmt.Fprintln(os.Stderr, "  --provider saia          GWDG Academic Cloud SAIA (set SAIA_API_KEY or store a user key)")
		fmt.Fprintln(os.Stderr, "  --provider codex         Codex: auto-detect the ChatGPT subscription (codex login) or a local endpoint")
		fmt.Fprintln(os.Stderr, "  --provider groq          Groq free tier (set GROQ_API_KEY or --api-key)")
		fmt.Fprintln(os.Stderr, "  --provider cerebras      Cerebras free tier (set CEREBRAS_API_KEY or --api-key)")
		fmt.Fprintln(os.Stderr, "  --provider huggingface   HuggingFace Inference router (set HF_TOKEN or --api-key)")
		fmt.Fprintln(os.Stderr, "  --provider cohere        Cohere free trial tier (set COHERE_API_KEY or --api-key)")
		fmt.Fprintln(os.Stderr, "  --provider modelscope    ModelScope API-Inference free tier (set MODELSCOPE_API_KEY or --api-key)")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Resilient free-model pool (recommended for free sessions):")
		fmt.Fprintln(os.Stderr, "  --free-model <route>     Add [openrouter:|opencode:]model fallback (repeatable)")
		fmt.Fprintln(os.Stderr, "  --openrouter-rpm <n>     Pace shared OpenRouter traffic (default 20)")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Legacy orchestrator/worker split:")
		fmt.Fprintln(os.Stderr, "  --worker <model>         Use a cheaper model for background sub-agents")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Small-fast tier (permission classifier):")
		fmt.Fprintln(os.Stderr, "  --fast-model <model>     Cheap model for Claude Code's small-fast tier")
		fmt.Fprintln(os.Stderr, "                           (default: auto-pick a flash-tier model; \"none\" = main model)")
		fmt.Fprintln(os.Stderr, "")
		flag.PrintDefaults()
	}
	flag.Parse()
	cliWorkerRequested := false
	cliFastRequested := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "worker" {
			cliWorkerRequested = true
		}
		if f.Name == "fast-model" {
			cliFastRequested = true
		}
	})

	if *showVer {
		fmt.Printf("ultra-zen %s\n", Version)
		return
	}

	rest := flag.Args()
	var modelID string
	var claudeArgs []string
	if len(rest) > 0 {
		modelID = rest[0]
		if len(rest) > 1 {
			claudeArgs = rest[1:]
		}
	}

	// Go's flag.Parse() stops at the first positional arg, so flags placed
	// after the model name (e.g. `ultra-zen glm-5.1 --provider openrouter`)
	// land in claudeArgs instead of being parsed. Re-scan those trailing args
	// for our own flags so ordering is irrelevant.
	for i := 0; i < len(claudeArgs); {
		arg := claudeArgs[i]
		switch {
		case arg == "--provider" && i+1 < len(claudeArgs):
			*provider = claudeArgs[i+1]
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--provider="):
			*provider = strings.TrimPrefix(arg, "--provider=")
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--worker" && i+1 < len(claudeArgs):
			*workerModel = claudeArgs[i+1]
			cliWorkerRequested = true
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--worker="):
			*workerModel = strings.TrimPrefix(arg, "--worker=")
			cliWorkerRequested = true
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--fast-model" && i+1 < len(claudeArgs):
			*fastModel = claudeArgs[i+1]
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--fast-model="):
			*fastModel = strings.TrimPrefix(arg, "--fast-model=")
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--free-model" && i+1 < len(claudeArgs):
			_ = freeModels.Set(claudeArgs[i+1])
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--free-model="):
			_ = freeModels.Set(strings.TrimPrefix(arg, "--free-model="))
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--openrouter-rpm" && i+1 < len(claudeArgs):
			value, err := strconv.Atoi(claudeArgs[i+1])
			if err != nil {
				die(fmt.Errorf("invalid --openrouter-rpm %q", claudeArgs[i+1]))
			}
			*openRouterRPM = value
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--openrouter-rpm="):
			raw := strings.TrimPrefix(arg, "--openrouter-rpm=")
			value, err := strconv.Atoi(raw)
			if err != nil {
				die(fmt.Errorf("invalid --openrouter-rpm %q", raw))
			}
			*openRouterRPM = value
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--openrouter-key" && i+1 < len(claudeArgs):
			*openRouterKey = claudeArgs[i+1]
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--openrouter-key="):
			*openRouterKey = strings.TrimPrefix(arg, "--openrouter-key=")
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--codex-url" && i+1 < len(claudeArgs):
			*codexBaseURL = claudeArgs[i+1]
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--codex-url="):
			*codexBaseURL = strings.TrimPrefix(arg, "--codex-url=")
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--codex-key" && i+1 < len(claudeArgs):
			*codexKey = claudeArgs[i+1]
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--codex-key="):
			*codexKey = strings.TrimPrefix(arg, "--codex-key=")
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--port" && i+1 < len(claudeArgs):
			*port, _ = strconv.Atoi(claudeArgs[i+1])
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--port="):
			*port, _ = strconv.Atoi(strings.TrimPrefix(arg, "--port="))
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--proxy-only":
			*proxyOnly = true
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--resume-session" && i+1 < len(claudeArgs):
			*resumeSession = claudeArgs[i+1]
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--resume-session="):
			*resumeSession = strings.TrimPrefix(arg, "--resume-session=")
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		case arg == "--api-key" && i+1 < len(claudeArgs):
			*apiKey = claudeArgs[i+1]
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+2:]...)
		case strings.HasPrefix(arg, "--api-key="):
			*apiKey = strings.TrimPrefix(arg, "--api-key=")
			claudeArgs = append(claudeArgs[:i], claudeArgs[i+1:]...)
		default:
			i++
		}
	}

	// Normalize provider aliases AFTER the trailing-arg rescan, which may have
	// overwritten --provider (e.g. `uz glm-5.3 --provider codex-sub`). The
	// canonical name for the auto-detected ChatGPT subscription is "codex";
	// "codex-sub" is the TUI's spelling of the same backend.
	switch *provider {
	case "codex-sub":
		*provider = "codex"
	}

	freeModels, freePoolRequested := applySavedFreePool(freeModels, modelID, cliWorkerRequested)
	// A free pool can be the complete launch specification: the first model is
	// the primary and the remainder are ordered fallbacks on OpenRouter.
	if modelID == "" && freePoolRequested {
		poolProvider, poolModel, err := splitFreeModelSpec(freeModels[0])
		if err != nil {
			die(err)
		}
		*provider = poolProvider
		modelID = poolModel
		freeModels = freeModels[1:]
	}
	if *openRouterRPM < 0 {
		die(fmt.Errorf("--openrouter-rpm must be zero or greater"))
	}

	httpClient := &http.Client{Timeout: 20 * time.Second}
	var list []models.Model
	var key string

	// interactive is true when no model was named on the CLI, so it's safe to
	// open a TUI prompt for a missing key rather than exiting.
	interactive := modelID == "" && !*listOnly

	// First-run system setup: if system-wide access (uz + shared keys for all
	// users) isn't set up yet, ask the user once whether to run it now. Only
	// fires on a real interactive launch, never on --list/subcommands/scripts.
	if interactive {
		if exe, err := os.Executable(); err == nil {
			if promptSystemSetup(exe) {
				// setup ran (possibly with a password prompt). Continue the
				// launch regardless; the system store now exists for future runs.
				fmt.Fprintln(os.Stderr, "\nultra-zen: system-wide setup complete — continuing launch.")
			}
		}
	}

	switch def, isFreeTier := models.FreeTierProviders[*provider]; {
	case isFreeTier:
		k := *apiKey
		if k == "" {
			k = os.Getenv(def.EnvKey)
		}
		if k == "" {
			k = keys.Load(*provider)
		}
		if k == "" && interactive {
			// Open the complete launcher with an empty primary catalog. Its key
			// manager can configure this or any other provider without requiring
			// the user to know a CLI flag first.
			break
		}
		if k == "" {
			die(fmt.Errorf("%s requires an API key: set %s or pass --api-key\nGet one at %s", *provider, def.EnvKey, def.KeyHint))
		}
		key = k
		var err error
		list, err = models.ListFreeTierProvider(httpClient, *provider, key)
		if err != nil {
			die(fmt.Errorf("%s: %w", *provider, err))
		}
	case *provider == "openrouter":
		k := *openRouterKey
		if k == "" {
			k = os.Getenv("OPENROUTER_API_KEY")
		}
		if k == "" {
			k = keys.Load("openrouter")
		}
		if k == "" && interactive {
			break
		}
		if k == "" {
			die(fmt.Errorf("OpenRouter requires an API key: set OPENROUTER_API_KEY or pass --openrouter-key\nGet one at https://openrouter.ai/keys"))
		}
		key = k
		var err error
		if *allModels {
			list, err = models.ListOpenRouterAll(httpClient, key)
		} else {
			// Default: the usage-ranked catalog (free block first, ordered by
			// the weekly rankings) with the paid "most used" block capped so the
			// picker stays usable — every :free model is kept.
			var ranked []models.Model
			ranked, err = models.ListOpenRouterRanked(httpClient, key)
			if err == nil {
				list = models.CapOpenRouterPicker(ranked)
			}
		}
		if err != nil {
			die(err)
		}
	case *provider == "codex":
		base := *codexBaseURL
		if base == "" {
			base = os.Getenv("CODEX_BASE_URL")
		}
		ck := *codexKey
		if ck == "" {
			ck = os.Getenv("CODEX_API_KEY")
		}
		var codexErr error
		if base == "" {
			// No explicit local endpoint: fall back to the ChatGPT subscription
			// auto-detected from the installed codex CLI's login. This is the
			// zero-setup path — no CODEX_BASE_URL, no ChatMock, no key.
			if auth, ok := codex.Detect(); ok {
				if auth.NeedsRefresh() {
					if err := codex.Refresh(httpClient, auth); err == nil {
						auth, _ = codex.Detect()
					}
				}
				codexSub = true
				codexAccountID = auth.AccountID
				base = models.CodexSubBase
				key = auth.AccessToken
				list, codexErr = models.ListCodexSub(httpClient, base, auth.AccessToken, auth.AccountID, codexClientVersion())
				if codexErr != nil {
					// The live catalog may be unreachable (network / rate limit);
					// fall back to the codex CLI's own cached catalog.
					cached, cacheErr := models.ListCodexModelsFromCache(base)
					if cacheErr != nil {
						die(fmt.Errorf("codex-sub: %w", codexErr))
					}
					list = cached
					codexErr = nil
				}
				break
			}
			if interactive {
				base = tui.PromptKey("Codex endpoint base URL", "e.g. http://127.0.0.1:8000/v1 (ChatMock)", false)
			}
		}
		if base == "" {
			die(fmt.Errorf("codex provider requires a base URL: set CODEX_BASE_URL or pass --codex-url\nPoint it at a local Codex endpoint (e.g. ChatMock on http://127.0.0.1:8000/v1), or `codex login` for the ChatGPT subscription"))
		}
		if ck == "" {
			ck = "codex" // ChatMock ignores the key
		}
		key = ck
		var err error
		list, err = models.ListCodex(httpClient, base, ck)
		if err != nil {
			die(fmt.Errorf("codex: %w", err))
		}
	case *provider == "opencode-go":
		storedKey := keys.Load("opencode-go")
		if storedKey != "" {
			key = storedKey
			var err error
			if *allModels {
				list, err = models.ListZenAll(httpClient, key)
			} else {
				list, err = models.List(httpClient, key)
			}
			if err != nil {
				die(err)
			}
			break
		}
		store, err := auth.Load(*authPath)
		if err != nil {
			// With no opencode login, still open the complete TUI. Background
			// discovery will show every provider that already has a key, and k
			// can configure one when none are present.
			if interactive {
				break
			}
			die(err)
		}
		key, err = auth.KeyFor(store, *provider)
		if err != nil {
			die(err)
		}
		if *allModels {
			list, err = models.ListZenAll(httpClient, key)
		} else {
			list, err = models.List(httpClient, key)
		}
		if err != nil {
			die(err)
		}
	default:
		die(fmt.Errorf("unknown provider %q", *provider))
	}
	if len(list) == 0 && !interactive {
		die(fmt.Errorf("no models available for provider %q", *provider))
	}

	if *listOnly {
		for i, m := range list {
			tag := ""
			if m.Free {
				tag = " (free)"
			}
			ctx := ""
			if m.ContextLength > 0 {
				ctx = fmt.Sprintf("  [%dk]", m.ContextLength/1024)
			}
			fmt.Printf("%2d. %-28s  %s%s%s\n", i+1, m.ID, m.Base, tag, ctx)
		}
		return
	}

	var tuiFreePool []tui.FreeRoute
	launchedFromTUI := false
	if modelID == "" {
		var workerPick, fastPick, resumeID, tuiProvider string
		var quit bool
		res := tui.Run(list, *provider, buildResumeOptions(), *allModels)
		modelID, tuiProvider, workerPick, fastPick, resumeID, quit = res.Choice, res.Provider, res.Worker, res.Fast, res.ResumeSessionID, res.Quit
		tuiFreePool = res.FreePool
		if resumeID != "" {
			cmdSessionResume(resumeID, nil)
			return
		}
		if quit || modelID == "" {
			return
		}
		launchedFromTUI = true
		if tuiProvider != "" && (tuiProvider != *provider || len(list) == 0 || key == "") {
			var err error
			list, key, err = loadTUIProvider(httpClient, tuiProvider, *authPath, *openRouterKey, *apiKey, *allModels)
			if err != nil {
				die(fmt.Errorf("load TUI provider %s: %w", tuiProvider, err))
			}
			// The TUI names the auto-detected subscription "codex-sub"; the rest
			// of the program uses the canonical "codex" name so advertised ids
			// (claude-codex-*), usage rows and session records stay identical to a
			// CLI launch.
			if tuiProvider == "codex-sub" {
				tuiProvider = "codex"
			}
			*provider = tuiProvider
		}
		// CLI --worker flag overrides TUI pick; TUI pick fills the default.
		if *workerModel == "" && workerPick != "" && !freePoolRequested {
			*workerModel = workerPick
		}
		// CLI --fast-model flag overrides TUI pick ("none"/explicit id/auto);
		// the TUI's "" (Esc = auto) only fills when no flag was passed.
		if !cliFastRequested && fastPick != "" {
			*fastModel = fastPick
		}
	}
	// A TUI-configured pool (from the 'f' screen) is folded into freeModels when
	// no --free-model flags were given (explicit CLI flags win, most explicit).
	if !freePoolRequested && !cliWorkerRequested && len(tuiFreePool) > 0 {
		for _, route := range tuiFreePool {
			_ = freeModels.Set(route.String())
		}
		freePoolRequested = true
		// The fallback pool is the TUI replacement for the legacy combo worker.
		// A combo selected after configuring the pool must not re-enable both.
		*workerModel = ""
	}
	var selected *models.Model
	selected, list, key = resolveAgainstFullCatalog(list, key, modelID, func() ([]models.Model, string, error) {
		return loadTUIProvider(httpClient, *provider, *authPath, *openRouterKey, *apiKey, true)
	})
	if selected == nil && len(freeModels) > 0 {
		// The configured primary is no longer served by its provider (e.g. a
		// stale saved pool route). Promote the first still-available route
		// from the pool instead of aborting the launch; the dead route is
		// pruned from the saved pool below.
		for _, raw := range freeModels {
			poolProvider, poolModel, err := splitFreeModelSpec(raw)
			if err != nil {
				die(err)
			}
			plist, pkey := list, key
			if poolProvider != *provider {
				plist, pkey, err = loadTUIProvider(httpClient, poolProvider, *authPath, *openRouterKey, *apiKey, *allModels)
				if err != nil {
					continue
				}
			}
			candidate := models.Find(plist, poolModel)
			if candidate == nil || !candidate.Free {
				continue
			}
			warn("primary model %q is no longer available; promoting pool route %s", modelID, raw)
			list, key = plist, pkey
			*provider = poolProvider
			selected = candidate
			modelID = candidate.ID
			break
		}
	}
	if selected == nil {
		die(fmt.Errorf("model %q not found; run `ultra-zen --list` to see available models", modelID))
	}
	models.RecordRecentRoute(*provider, selected.ID)
	models.RecordCombo(selected.ID, *workerModel)

	// Build a provider-aware free pool. Permanent daily/free-allocation limits
	// switch providers (OpenRouter <-> opencode Zen), while temporary throttles
	// may still try another model within the active provider.
	explicitFreePool := freePoolRequested
	if explicitFreePool && *workerModel != "" {
		die(fmt.Errorf("--free-model replaces the orchestrator/worker split and cannot be combined with --worker"))
	}

	var fallbackRoutes []proxy.Upstream
	var openRouterList []models.Model
	openRouterPoolKey := *openRouterKey
	if openRouterPoolKey == "" {
		openRouterPoolKey = os.Getenv("OPENROUTER_API_KEY")
	}
	if openRouterPoolKey == "" {
		openRouterPoolKey = keys.Load("openrouter")
	}
	openRouterLoaded := false
	if *provider == "openrouter" {
		openRouterPoolKey, openRouterList, openRouterLoaded = key, list, true
	}
	ensureOpenRouter := func(prompt bool) error {
		if openRouterLoaded {
			return nil
		}
		if openRouterPoolKey == "" && prompt && interactive {
			openRouterPoolKey = tui.PromptKey("OpenRouter API key for the free pool", "get one at https://openrouter.ai/keys", true)
			if openRouterPoolKey != "" {
				_ = keys.Save("openrouter", openRouterPoolKey) // remember for next time
			}
		}
		if openRouterPoolKey == "" {
			return fmt.Errorf("set OPENROUTER_API_KEY or pass --openrouter-key")
		}
		var err error
		if *allModels {
			openRouterList, err = models.ListOpenRouterAll(httpClient, openRouterPoolKey)
		} else {
			openRouterList, err = models.ListOpenRouter(httpClient, openRouterPoolKey)
		}
		if err != nil {
			return err
		}
		openRouterLoaded = true
		return nil
	}

	// ensureFreeTier lazily loads the free-model list for a BYO-key free-tier
	// provider (modelscope/groq/cerebras/huggingface/cohere/saia). Caches per
	// provider. Requires the key to already exist (flag/env/keys store) — no
	// interactive prompt, because a TUI-configured pool already implies the user
	// saw a key prompt in the picker.
	freeTierLists := map[string][]models.Model{}
	freeTierKeys := map[string]string{}
	ensureFreeTier := func(p string) error {
		if _, ok := freeTierLists[p]; ok {
			return nil
		}
		def, ok := models.FreeTierProviders[p]
		if !ok {
			return fmt.Errorf("unknown free-tier provider %q", p)
		}
		k := ""
		if p == *provider {
			k = key
		} else {
			k = models.ProviderKey(p, "", "")
		}
		if k == "" {
			return fmt.Errorf("no key for %s; set %s or --api-key", p, def.EnvKey)
		}
		freeTierKeys[p] = k
		var list []models.Model
		var err error
		if *allModels {
			list, err = models.ListFreeTierProviderAll(httpClient, p, k)
		} else {
			list, err = models.ListFreeTierProvider(httpClient, p, k)
		}
		if err != nil {
			return err
		}
		freeTierLists[p] = list
		return nil
	}

	var zenList []models.Model
	var zenPoolKey string
	zenLoaded := false
	if *provider == "opencode-go" {
		zenPoolKey, zenList, zenLoaded = key, list, true
	}

	// ensureCodex lazily loads the ChatGPT subscription catalog when the codex
	// CLI is logged in, so an opencode-go/OpenRouter/BYO session can offer the
	// subscription's models at /model and route to them via `uz switch`. It never
	// prompts and never fails the launch: no login (or an unreadable catalog)
	// simply leaves codex out of the catalog. A live catalog fetch is preferred;
	// the codex CLI's own models_cache.json is the offline fallback.
	var codexCatalog []models.Model
	var codexToken, codexAcct string
	codexLoaded := false
	if *provider == "codex" && codexSub {
		codexToken, codexAcct, codexCatalog, codexLoaded = key, codexAccountID, list, true
	}
	ensureCodex := func() error {
		if codexLoaded {
			return nil
		}
		cred, ok := codex.Detect()
		if !ok {
			return fmt.Errorf("codex CLI is not logged in to a ChatGPT subscription")
		}
		if cred.NeedsRefresh() {
			if err := codex.Refresh(httpClient, cred); err == nil {
				cred, _ = codex.Detect()
			}
		}
		fetched, err := models.ListCodexSub(httpClient, models.CodexSubBase, cred.AccessToken, cred.AccountID, codexClientVersion())
		if err != nil {
			cached, cacheErr := models.ListCodexModelsFromCache(models.CodexSubBase)
			if cacheErr != nil {
				return err
			}
			fetched = cached
		}
		codexToken, codexAcct, codexCatalog, codexLoaded = cred.AccessToken, cred.AccountID, fetched, true
		return nil
	}

	ensureZen := func() error {
		if zenLoaded {
			return nil
		}
		zenPoolKey = keys.Load("opencode-go")
		if zenPoolKey != "" {
			var err error
			if *allModels {
				zenList, err = models.ListZenAll(httpClient, zenPoolKey)
			} else {
				zenList, err = models.ListZenFree(httpClient, zenPoolKey)
			}
			if err != nil {
				return err
			}
			zenLoaded = true
			return nil
		}
		store, err := auth.Load(*authPath)
		if err != nil {
			return err
		}
		zenPoolKey, err = auth.KeyFor(store, "opencode-go")
		if err != nil {
			return err
		}
		if *allModels {
			zenList, err = models.ListZenAll(httpClient, zenPoolKey)
		} else {
			zenList, err = models.ListZenFree(httpClient, zenPoolKey)
		}
		if err != nil {
			return err
		}
		zenLoaded = true
		return nil
	}

	seenRoutes := map[string]bool{selected.Base + "\x00" + selected.ID: true}
	addRoute := func(provider string, model *models.Model, routeKey string) {
		if model == nil || !model.Free {
			return
		}
		key := model.Base + "\x00" + model.ID
		if seenRoutes[key] {
			return
		}
		seenRoutes[key] = true
		fallbackRoutes = append(fallbackRoutes, proxy.Upstream{
			Provider:      provider,
			BaseURL:       model.Base,
			APIKey:        routeKey,
			Model:         model.ID,
			ContextLength: model.ContextLength,
		})
	}

	// staleRoutes remembers pool entries that are permanently gone from their
	// provider's live catalog. They are skipped with a warning instead of
	// aborting the launch, and pruned from the saved pool afterwards so the
	// next launch starts clean.
	var staleRoutes []string

	// With no explicit remainder (including a one-model --free-model launch),
	// discover free routes from every provider whose credentials already exist
	// on the machine. No extra credential prompt is introduced for an automatic
	// alternate. Free models are rotation: they back a paid primary as
	// fallbacks, and a free primary gets the other providers' free routes.
	//
	// Each source contributes at most autoSourceMaxRoutes so a large catalog
	// (e.g. OpenRouter's hundreds of :free models) cannot bury the cross-provider
	// routes that actually survive an exhausted account. The active provider's
	// own free catalog is probed first, then opencode Zen, then OpenRouter, then
	// any other BYO free tier whose key is already stored. Every skipped source
	// is reported so a silently empty pool is never launched without feedback.
	automaticPool := !explicitFreePool || len(freeModels) == 0
	if automaticPool && *workerModel == "" {
		var skipped []string
		route := func(p string, model *models.Model, poolKey string) {
			if model == nil || !model.Free {
				return
			}
			addRoute(p, model, poolKey)
		}

		// 1. The active provider's own free catalog (BYO free tiers mark every
		// model Free). The primary is excluded from its own provider's siblings.
		own := freeTierModelsFor(list, *provider)
		for i := range own {
			if i >= autoSourceMaxRoutes {
				break
			}
			route(*provider, &own[i], key)
		}
		// When the active provider IS the source, its own siblings already filled
		// up to autoSourceMaxRoutes — that alone is a pool, so stop early.

		// 2. opencode Zen free tier (if not the active provider).
		if *provider != "opencode-go" {
			if err := ensureZen(); err == nil {
				free := freeTierModelsFor(zenList, "opencode-go")
				for i := range free {
					if i >= autoSourceMaxRoutes {
						break
					}
					route("opencode-go", &free[i], zenPoolKey)
				}
			} else {
				skipped = append(skipped, "opencode Zen: "+err.Error())
			}
		}
		// 3. OpenRouter free router (if not the active provider).
		if *provider != "openrouter" {
			if err := ensureOpenRouter(false); err == nil && selected.ID != "openrouter/free" {
				route("openrouter", models.Find(openRouterList, "openrouter/free"), openRouterPoolKey)
			} else if err != nil {
				skipped = append(skipped, "OpenRouter: "+err.Error())
			}
		}
		// 4. Other BYO free tiers whose keys are already stored. Never prompts
		// for a new credential — ProviderKey returns "" when no key exists.
		for _, p := range autoSourceOrder {
			if p == *provider || p == "opencode-go" || p == "openrouter" {
				continue
			}
			if err := ensureFreeTier(p); err != nil {
				skipped = append(skipped, p+": "+err.Error())
				continue
			}
			free := freeTierModelsFor(freeTierLists[p], p)
			for i := range free {
				if i >= autoSourceMaxRoutes {
					break
				}
				route(p, &free[i], freeTierKeys[p])
			}
		}

		// Report every skipped source so an empty pool is never silent.
		if len(fallbackRoutes) == 0 && len(skipped) > 0 {
			for _, s := range skipped {
				warn("automatic free rotation unavailable — %s", s)
			}
			warn("no automatic free rotation configured; set an OpenRouter/Zen key or run the TUI 'f' (Free cycle) screen")
		}
	} else if explicitFreePool {
		for _, raw := range freeModels {
			poolProvider, id, err := splitFreeModelSpec(raw)
			if err != nil {
				die(err)
			}
			switch poolProvider {
			case "openrouter":
				if err := ensureOpenRouter(true); err != nil {
					warn("skip OpenRouter free fallback %q: %v", id, err)
					continue
				}
				fallback := models.Find(openRouterList, id)
				if fallback == nil || !fallback.Free {
					warn("OpenRouter free fallback %q is no longer available; skipping", id)
					staleRoutes = append(staleRoutes, raw)
					continue
				}
				addRoute("openrouter", fallback, openRouterPoolKey)
			case "opencode-go":
				if err := ensureZen(); err != nil {
					warn("skip opencode Zen free fallback %q: %v", id, err)
					continue
				}
				fallback := models.Find(zenList, id)
				if fallback == nil || !fallback.Free {
					warn("opencode Zen free fallback %q is no longer available; skipping", id)
					staleRoutes = append(staleRoutes, raw)
					continue
				}
				addRoute("opencode-go", fallback, zenPoolKey)
			case "modelscope", "groq", "cerebras", "huggingface", "cohere", "saia":
				if err := ensureFreeTier(poolProvider); err != nil {
					warn("skip %s free fallback %q: %v", poolProvider, id, err)
					continue
				}
				fallback := models.Find(freeTierLists[poolProvider], id)
				if fallback == nil || !fallback.Free {
					warn("%s free fallback %q is no longer available; skipping", poolProvider, id)
					staleRoutes = append(staleRoutes, raw)
					continue
				}
				addRoute(poolProvider, fallback, freeTierKeys[poolProvider])
			case "codex":
				die(fmt.Errorf("codex model %q cannot be used as a free fallback; codex endpoints are subscription-backed", id))
			default:
				die(fmt.Errorf("unknown free fallback provider %q", poolProvider))
			}
		}
	}

	// A free cycle must never collapse to a single provider (or zero routes):
	// one daily-limit exhaust on that provider would leave routeOrder empty and
	// the proxy would answer every request with the 429 "every configured free
	// model is exhausted". When an explicit pool assembles to fewer than two
	// distinct providers, fall back to automatic cross-provider discovery so the
	// session always has an independent escape hatch.
	if len(fallbackRoutes) > 0 {
		providers := map[string]bool{}
		for _, route := range fallbackRoutes {
			providers[route.Provider] = true
		}
		if len(providers) < 2 && *workerModel == "" {
			warn("free cycle has only %d provider(s) after filtering; adding auto-discovered free routes for resilience", len(providers))
			// Mirror the automaticPool branch above: add openrouter/free (when
			// the primary isn't already OpenRouter) plus the zen *-free list, so
			// the pool spans at least two providers. Each addRoute dedups on
			// base+model, so existing routes are not duplicated.
			if selected.Base != models.OpenRouterBase {
				if err := ensureOpenRouter(false); err == nil && selected.ID != "openrouter/free" {
					addRoute("openrouter", models.Find(openRouterList, "openrouter/free"), openRouterPoolKey)
				}
			}
			if err := ensureZen(); err == nil {
				free := freeTierModels(zenList)
				for i := range free {
					addRoute("opencode-go", &free[i], zenPoolKey)
				}
			}
		}
	}

	// Refresh the saved pool on every launch: drop routes that no longer exist
	// in a provider's live catalog so a dead entry can never block a launch.
	if len(staleRoutes) > 0 {
		dead := make(map[string]bool, len(staleRoutes))
		for _, r := range staleRoutes {
			dead[r] = true
		}
		var keep []tui.FreeRoute
		for _, route := range tui.LoadFreePool() {
			if !dead[route.String()] {
				keep = append(keep, route)
			}
		}
		if err := tui.SaveFreePool(keep); err != nil {
			warn("could not prune stale routes from saved free pool: %v", err)
		}
	}

	// Build the /v1/models catalog (Claude Code's /model command) from the FULL
	// catalog of every provider ultra-zen can reach, not just the primary plus
	// the capped automatic-rotation pool. Each advertised model is also made
	// selectable (routable) so /model shows — and honors — every available model.
	//
	// The ensure* closures load a provider's catalog only when a key exists and
	// return immediately when already loaded, so this is safe and repeatable
	// regardless of which free-pool branch ran above. A provider with no key is
	// simply absent from the catalog.
	// codexSub/codexAccountID are package globals set whenever the ChatGPT
	// subscription was detected — including by an earlier `--provider codex`
	// attempt that a later TUI pick or free-pool promotion replaced (both
	// reassign *provider after the codex branch ran). They must describe the
	// FINAL provider: a non-codex primary that inherited them would be posted
	// to {OpenRouter|Zen base}/responses with the Responses wire protocol and
	// the ChatGPT-Account-ID header — every turn fails while the banner still
	// reports a normal launch. Clear them here, after every *provider change
	// and before the kind/account are read below.
	resetCodexGlobalsForProvider(*provider)
	primaryKind := ""
	if codexSub {
		primaryKind = proxy.UpstreamResponses
	}
	_ = ensureZen()
	_ = ensureOpenRouter(false)
	for _, p := range autoSourceOrder {
		if p != *provider {
			_ = ensureFreeTier(p)
		}
	}
	if *provider != "codex" {
		_ = ensureCodex()
	}
	modelInfos, selectable := buildAdvertisedCatalog(
		*provider, selected.ID,
		list, zenList, openRouterList, freeTierLists, autoSourceOrder,
		key, zenPoolKey, openRouterPoolKey, freeTierKeys,
		primaryKind, codexAccountID,
		codexCatalog, codexToken, codexAcct,
	)

	// Start the proxy.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	primaryUp := proxy.Upstream{
		Provider:      *provider,
		BaseURL:       selected.Base,
		APIKey:        key,
		Model:         selected.ID,
		Kind:          primaryKind,
		AccountID:     codexAccountID,
		ContextLength: selected.ContextLength,
	}
	upstreams := make([]proxy.Upstream, 0, 1+len(fallbackRoutes)+len(selectable))
	upstreams = append(upstreams, primaryUp)
	upstreams = append(upstreams, fallbackRoutes...)
	upstreams = append(upstreams, selectable...)

	srv := proxy.New(proxy.Config{
		Provider:      *provider,
		BaseURL:       selected.Base,
		APIKey:        key,
		Model:         selected.ID,
		Kind:          primaryKind,
		AccountID:     codexAccountID,
		WorkerModel:   *workerModel,
		Fallbacks:     fallbackRoutes,
		OpenRouterRPM: *openRouterRPM,
		Port:          *port,
		Models:        modelInfos,
		Upstreams:     upstreams,
		AllModels:     *allModels,
		ContextLength: selected.ContextLength,
		OnUnavailable: func(route proxy.Upstream) {
			// Subscription-backed codex models are not account-gated free tiers;
			// a transient denial should not hide them from future launches.
			if codexSub && route.Provider == *provider {
				return
			}
			if err := models.MarkUnavailable(route.Provider, route.Model); err != nil {
				log.Printf("ultra-zen: could not remember unavailable %s model %s: %v", route.Provider, route.Model, err)
			}
		},
	})
	if err := srv.Start(ctx); err != nil {
		die(fmt.Errorf("start proxy: %w", err))
	}
	if err := waitForHealth(srv.BaseURL(), 5*time.Second); err != nil {
		cancel()
		die(err)
	}

	// Pre-write Claude Code's /model gateway-models cache so the picker shows the
	// full catalog immediately, without depending on Claude Code's own (fragile,
	// startup-race-prone) discovery fetch. The ids must be the claude-prefixed
	// advertised ids so they survive the /(claude|anthropic)/i picker filter.
	gatewayModels := make([]claude.GatewayCacheModel, 0, len(modelInfos))
	for _, m := range modelInfos {
		display := proxy.ModelDisplayName(m.Name, m.Provider)
		if *allModels {
			if m.Free {
				display = display + " (free)"
			} else {
				display = display + " (paid)"
			}
		}
		// Free-tier OpenRouter models get a " (free)" marker in every view —
		// the quota is account-wide and :free requests are capped per day, so
		// the picker should make that tier obvious. Free-ness is authoritative
		// from the catalog (m.Free, derived from the ":free" id suffix or the
		// openrouter/free router by models.ListOpenRouter*), never from the
		// display name. WithFreeMarker keeps this idempotent, so an entry the
		// --all-models branch above already suffixed never double-marks. The ID
		// is untouched: Claude Code and the proxy route by it, byte-identical.
		if m.Provider == "openrouter" && m.Free {
			display = claude.WithFreeMarker(display)
		}
		gatewayModels = append(gatewayModels, claude.GatewayCacheModel{
			ID:          proxy.ClaudeModelID(m.Provider, m.ID),
			DisplayName: display,
		})
	}
	if err := claude.WriteGatewayCache(srv.BaseURL(), gatewayModels); err != nil {
		warn("could not pre-write /model gateway cache: %v", err)
	}

	// Re-poll denied models while the session runs so a model that comes back
	// (daily free limit reset, access restored) shows up again without waiting
	// out the full 24h TTL in unavailable-models.json. Stops with ctx on exit.
	models.StartRecheckPoller(ctx, httpClient, key)
	srv.StartUsagePoller(ctx, httpClient)

	if *proxyOnly {
		fmt.Fprintf(os.Stderr, "ultra-zen proxy ready on %s (model=%s, upstream=%s)\n", srv.BaseURL(), selected.ID, selected.Base)
		<-ctx.Done()
		return
	}

	// Launch banner: plain stderr, NO ANSI (it interleaves with Claude Code's
	// own colored banner). One fact per line, labels aligned — the summary of
	// what is about to run.
	fast := resolveFastModel(*fastModel, *provider, selected, list)
	fmt.Fprintf(os.Stderr, "ultra-zen · %s\n", selected.ID)
	if *workerModel != "" {
		fmt.Fprintf(os.Stderr, "  worker     %s\n", *workerModel)
	}
	switch {
	case fast != "" && fast != selected.ID:
		fmt.Fprintf(os.Stderr, "  fast       %s\n", fast)
	case fastTierCollapsed(*fastModel, fast, selected.ID):
		// Tier-collapse guard: without a distinct fast model the permission
		// classifier hammers the primary's rate limit right next to the main
		// loop — say so instead of leaving it a silent mystery.
		fmt.Fprintf(os.Stderr, "  fast       - same as primary: classifier shares the main rate limit\n")
	}
	switch {
	case len(fallbackRoutes) == 0:
	case routeChain(fallbackRoutes) != "":
		fmt.Fprintf(os.Stderr, "  fallbacks  %s\n", routeChain(fallbackRoutes))
	default:
		fmt.Fprintf(os.Stderr, "  fallbacks  %d routes\n", len(fallbackRoutes))
	}
	fmt.Fprintf(os.Stderr, "  proxy      %s\n\n", srv.BaseURL())

	// Forward SIGINT/SIGTERM to claude and tear down the proxy.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		cancel()
	}()

	// Best-effort background refresh of the AA intelligence table (ggrun's
	// published catalog, 24h TTL). Feeds the NEXT launch's free-pool ranking;
	// never blocks or fails the launch.
	go models.RefreshIntelligenceMaybe(nil)

	env := claude.Env(srv.BaseURL(), selected.ID, fast, selected.ContextLength)
	// A stale ANTHROPIC_MODEL inherited from the launching shell must not shadow
	// the model the user just picked. Claude Code reads that variable in
	// preference to the model saved by /model and reports it as "new sessions use
	// that while it is set" — so a variable left over from an earlier session
	// silently pins every session launched from that shell, and the user's pick
	// appears not to take effect. ultra-zen sets ANTHROPIC_MODEL to the selected
	// model for the claude child (see claude.Env); the *launcher's* own
	// environment is what leaks, so clear it here for the proxy and this process
	// too, and say so when one was found.
	if stale := os.Getenv("ANTHROPIC_MODEL"); stale != "" && stale != selected.ID {
		fmt.Fprintf(os.Stderr, "  note       ignored inherited ANTHROPIC_MODEL=%s (this session uses %s)\n", stale, selected.ID)
		_ = os.Unsetenv("ANTHROPIC_MODEL")
	}

	// Resolve the ultra-zen binary path so the Workflow PreToolUse hook can
	// invoke `ultra-zen workflow-hook` by absolute path (works even if ultra-zen
	// is not on PATH). Fall back to "ultra-zen" if the path can't be resolved.
	hookBin := "ultra-zen"
	if exe, err := os.Executable(); err == nil {
		hookBin = exe
	}
	args := claude.Args(selected.ID, hookBin, claudeArgs)

	cacheDir := sessionCacheDir()
	sessionLaunchArgs := originalArgs
	if launchedFromTUI {
		sessionLaunchArgs = tuiLaunchArgs(selected.ID, *provider, *workerModel, *fastModel, freeModels, *port, *openRouterRPM)
	}
	sessionSpec, sessionErr := resolveLaunchSession(cacheDir, *resumeSession, *provider, selected.ID, *workerModel, *fastModel, *port, sessionLaunchArgs)
	if sessionErr != nil {
		cancel()
		die(fmt.Errorf("resume: %w", sessionErr))
	}
	sessionArgs, err := sessionClaudeArgs(sessionSpec, claudeArgs, args)
	if err != nil {
		cancel()
		die(err)
	}
	args = sessionArgs
	if summary := describeSessionResume(sessionSpec); summary != "" {
		fmt.Fprintln(os.Stderr, summary)
	}
	// The resume instruction goes last so it becomes Claude's opening turn.
	if prompt := sessionResumePrompt(sessionSpec); prompt != "" && sessionSpec.Resume {
		args = append(args, prompt)
	}

	claudePath, err := exec.LookPath("claude")
	if err != nil {
		cancel()
		die(fmt.Errorf("claude not found in PATH; install Claude Code first: %w", err))
	}

	cmd := exec.Command(claudePath, args...)
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// A live launch records its proxy so `uz switch` can find THIS conversation's
	// proxy rather than whichever one wrote the shared cache file last.
	if sessionSpec != nil {
		markSessionLive(cacheDir, sessionSpec.ID, srv.BaseURL())
	}
	runErr := cmd.Run()
	if sessionSpec != nil {
		if sw := srv.LastModelSwitch(); sw != nil {
			fmt.Fprintf(os.Stderr, "[ultra-zen] model switched during the session: %s (%s). `uz resume` will reopen on it.\n", sw.Model, sw.Provider)
			sessionLaunchArgs = applySwitchToLaunchArgs(sessionLaunchArgs, selected.ID, sw.Model, sw.Provider)
			selected.ID = sw.Model
			*provider = sw.Provider
		}
	}
	// Record on exit as well as on launch: the workflow run ID is assigned
	// inside Claude Code, so only now is the resume handle complete.
	refreshSessionRecord(cacheDir, sessionSpec, *provider, selected.ID, *workerModel, *fastModel, *port, sessionLaunchArgs)
	if runErr != nil {
		cancel()
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		die(runErr)
	}
	cancel()
}

// resolveFastModel picks the model for Claude Code's small-fast tier (the
// permission classifier and other cheap background calls), so those calls stop
// competing with the main loop on the primary model's rate limit.
//
//   - "none" (or "off") returns "" → Env keeps every tier on the main model
//     (the pre-fast-model behavior).
//   - An explicit model id resolves against the provider catalog and dies on an
//     unknown id — a typo'd --fast-model should fail loudly, not silently fall
//     back to a frontier model for every permission check.
//   - Empty (the default) auto-picks the cheapest-looking model from the same
//     provider's catalog: a speed-tier keyword in the id or name — flash,
//     lightning, mini, lite, nano, tiny, small, xs (covering both opencode
//     Zen's "glm-5.3-flash" and OpenRouter's free-catalog names like
//     "nemotron-3.5-lightning" and "north-mini-code") — preferring free
//     variants, and never the primary itself. If nothing matches — or the
//     only candidate IS the primary — the main model is kept.
//
// When the resolved tier ends up equal to the primary (an explicit
// --fast-model naming it, or an auto-pick that found no flash/mini/lite
// sibling), fastTierCollapsed reports true so the launch banner warns that
// every tier now shares one rate limit. "none" never warns: it is the
// deliberate legacy choice, not a silent collapse.
//
// Deliberately NOT auto-substituting a cross-provider flash model here:
// modelRoute (internal/proxy buildModelRoute) registers a route only for
// models present in a loaded provider catalog, and none of those catalogs
// contain a provably-routable cross-provider substitute that resolveFastModel
// can see — an unroutable fast model would hard-fail every classifier call,
// where the collapse merely shares the primary's quota. That trade is worse,
// so the guard warns instead of substituting.
//
// The returned id is a plain gateway id; Env only emits env vars, and the proxy's
// modelRoute resolves both plain and claude-prefixed spellings.
func resolveFastModel(flagValue, provider string, primary *models.Model, list []models.Model) string {
	switch strings.ToLower(strings.TrimSpace(flagValue)) {
	case "", "auto":
	case "none", "off":
		return ""
	default:
		m := models.Find(list, flagValue)
		if m == nil {
			die(fmt.Errorf("fast model %q not found in %s catalog; run `ultra-zen --list` to see available models", flagValue, provider))
		}
		return m.ID
	}
	if primary == nil || len(list) == 0 {
		return ""
	}
	best := ""
	bestScore := -1
	for _, m := range list {
		if m.ID == primary.ID {
			continue // never demote the classifier to the primary itself via auto-pick
		}
		// Segment match, not substring: "minimax-m3" contains "mini" but is a
		// huge model — a plain Contains would misroute the classifier to it.
		// Splitting on non-alphanumerics makes "glm-5.3-flash" → [glm 5.3 flash]
		// while "minimax-m3" → [minimax m3] matches nothing.
		hay := strings.ToLower(m.ID + " " + m.Name)
		segs := strings.FieldsFunc(hay, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
		})
		var score int
		for _, seg := range segs {
			switch {
			case seg == "flash", seg == "lightning":
				score = 100
			case seg == "mini", seg == "lite":
				if score < 80 {
					score = 80
				}
			case seg == "nano", seg == "tiny", seg == "small", seg == "xs":
				if score < 70 {
					score = 70
				}
			}
		}
		if score == 0 {
			continue
		}
		if m.Free {
			score += 10 // free variants spare the paid quota too
		}
		if score > bestScore {
			best, bestScore = m.ID, score
		}
	}
	return best
}

// fastTierCollapsed reports whether the resolved fast model leaves Claude
// Code's small-fast tier on the primary model: either the auto-pick found no
// flash/mini/lite sibling ("" → Env keeps every tier on the main model) or an
// explicit --fast-model named the primary itself. In both cases the permission
// classifier silently shares the main rate limit — worth surfacing at launch
// so a hammered model is explainable. flagValue "none"/"off" is the deliberate
// legacy choice and never warns; an explicit fast model that is not the
// primary never warns either.
func fastTierCollapsed(flagValue, fast, primaryID string) bool {
	switch strings.ToLower(strings.TrimSpace(flagValue)) {
	case "none", "off":
		return false
	}
	if primaryID == "" {
		return false
	}
	return fast == "" || fast == primaryID
}

// waitForHealth polls the proxy health endpoint until it responds or the
// timeout elapses.
func waitForHealth(base string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/health")
		if err == nil && resp.StatusCode == 200 {
			resp.Body.Close()
			return nil
		}
		if resp != nil {
			resp.Body.Close()
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("proxy health check timed out after %v: %w", timeout, lastErr)
}

func die(err error) {
	fmt.Fprintf(os.Stderr, "ultra-zen: %v\n", err)
	os.Exit(1)
}

// routeChain renders the fallback pool as one arrow-joined line for the
// launch banner. It returns "" when the chain would exceed 78 columns — the
// banner then falls back to a route count instead of wrapping.
func routeChain(routes []proxy.Upstream) string {
	parts := make([]string, 0, len(routes))
	for _, r := range routes {
		parts = append(parts, r.Model)
	}
	chain := strings.Join(parts, " → ")
	if len(chain) > 78 {
		return ""
	}
	return chain
}

// warn reports a non-fatal problem to stderr (e.g. a stale free-pool route
// that is skipped instead of aborting the launch).
func warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ultra-zen: "+format+"\n", args...)
}

// redirectProxyLog points the standard logger (used by internal/proxy via
// log.Printf) at ~/.cache/ultra-zen/proxy.log so diagnostic output never
// leaks into Claude Code's TUI (which owns stderr). If the file can't be
// created, fall back to discarding logs — never stderr.
func redirectProxyLog() {
	dir := filepath.Join(os.Getenv("HOME"), ".cache", "ultra-zen")
	f, err := os.OpenFile(filepath.Join(dir, "proxy.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		_ = os.MkdirAll(dir, 0755)
		f, err = os.OpenFile(filepath.Join(dir, "proxy.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	}
	if err != nil {
		log.SetOutput(io.Discard)
		return
	}
	log.SetOutput(f)
	log.SetFlags(log.LstdFlags)
}
