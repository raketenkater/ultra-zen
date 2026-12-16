package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/raketenkater/ultra-zen/internal/session"
)

// TestResolveLiveSessionUsesRecordedProxy is the reason ProxyURL exists: with
// several ultra-zen sessions live, the shared proxy.json names whichever wrote
// last, so a switch driven by it would retarget another conversation. The
// record's own proxy URL must win.
func TestResolveLiveSessionUsesRecordedProxy(t *testing.T) {
	restoreHome := setTempHome(t)
	defer restoreHome()
	workDir := setTempWorkDir(t)
	defer workDir()

	live := fakeProxy(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	other := session.Record{SessionID: "99999999-9999-4999-8999-999999999999", WorkDir: cwd, Model: "old", Recorded: time.Now().Add(-time.Hour)}
	if err := session.Save(sessionCacheDir(), other); err != nil {
		t.Fatal(err)
	}
	rec := session.Record{
		SessionID: "55555555-5555-4555-8555-555555555555",
		WorkDir:   cwd, Model: "glm-5.1",
		Recorded: time.Now(),
	}
	if err := session.Save(sessionCacheDir(), rec); err != nil {
		t.Fatal(err)
	}
	if err := session.MarkLive(sessionCacheDir(), rec.SessionID, live); err != nil {
		t.Fatalf("MarkLive: %v", err)
	}

	got, base, err := resolveLiveSession("", "")
	if err != nil {
		t.Fatalf("resolveLiveSession: %v", err)
	}
	if got.SessionID != rec.SessionID {
		t.Errorf("resolved session %s, want newest %s", got.SessionID, rec.SessionID)
	}
	if base != live {
		t.Errorf("proxy = %s, want the record's %s", base, live)
	}

	// A session named explicitly resolves to its own proxy, even though a newer
	// record exists.
	got, base, err = resolveLiveSession(other.SessionID, "")
	if err == nil && got.SessionID == other.SessionID {
		t.Fatalf("expected the dead session's proxy to be refused, got %s", base)
	}
}

// TestResolveLiveSessionFallsBackToRecordedPort keeps a resume working: a
// session record written before ProxyURL existed still names its port.
func TestResolveLiveSessionFallsBackToRecordedPort(t *testing.T) {
	restoreHome := setTempHome(t)
	defer restoreHome()
	workDir := setTempWorkDir(t)
	defer workDir()

	live := fakeProxy(t)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(live, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	var port int
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	cwd, _ := os.Getwd()
	rec := session.Record{
		SessionID: "66666666-6666-4666-8666-666666666666",
		WorkDir:   cwd, Model: "glm-5.1", Port: port,
		Recorded: time.Now(),
	}
	if err := session.Save(sessionCacheDir(), rec); err != nil {
		t.Fatal(err)
	}
	got, base, err := resolveLiveSession("", "")
	if err != nil {
		t.Fatalf("resolveLiveSession: %v", err)
	}
	if got.SessionID != rec.SessionID || base != live {
		t.Fatalf("resolved (%s, %s), want (%s, %s)", got.SessionID, base, rec.SessionID, live)
	}
}

// TestApplySwitchToLaunchArgsPersistsThePick covers the write-back: after
// `uz switch`, a later `uz resume` must replay the model the user settled on,
// not the one the session launched with.
func TestApplySwitchToLaunchArgsPersistsThePick(t *testing.T) {
	args := []string{"deepseek-v4-flash", "--fast-model", "hy4-flash-free", "--provider", "opencode-go"}
	got := applySwitchToLaunchArgs(args, "deepseek-v4-flash", "glm-4.7", "saia")
	want := []string{"glm-4.7", "--fast-model", "hy4-flash-free", "--provider", "saia"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v, want %v", got, want)
	}
	if args[0] != "deepseek-v4-flash" || args[len(args)-1] != "opencode-go" {
		t.Fatalf("input args were mutated: %v", args)
	}

	// No provider flag in the recorded launch yet: switch adds one.
	got = applySwitchToLaunchArgs([]string{"glm-5.1"}, "glm-5.1", "kimi-k2", "groq")
	if strings.Join(got, " ") != "kimi-k2 --provider groq" {
		t.Fatalf("got %v", got)
	}

	// A command-line launch records its flags verbatim, so the model can sit at
	// the end after valued flags — rewriting only position 0 would leave the
	// old model in place and silently resume onto it.
	cli := []string{"--provider", "codex", "--codex-url", "http://x/v1", "--codex-key", "k", "fake-model-a"}
	got = applySwitchToLaunchArgs(cli, "fake-model-a", "fake-model-b", "codex")
	if got[len(got)-1] != "fake-model-b" {
		t.Fatalf("model token not replaced: %v", got)
	}
	if strings.Join(got, " ") != "--provider codex --codex-url http://x/v1 --codex-key k fake-model-b" {
		t.Fatalf("other flags were disturbed: %v", got)
	}

	// An explicit --model flag is authoritative wherever it sits.
	got = applySwitchToLaunchArgs([]string{"pos", "--model", "old", "--provider", "p"}, "pos", "new", "q")
	if strings.Join(got, " ") != "pos --model new --provider q" {
		t.Fatalf("got %v", got)
	}
}

// fakeProxy starts a stub proxy whose health endpoint answers, and returns its
// base URL.
func fakeProxy(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestProxyURLForSessionRefusesDeadProxy: a recorded proxy that no longer
// answers must not be reused, or `uz switch` would silently no-op against a
// closed port.
func TestProxyURLForSessionRefusesDeadProxy(t *testing.T) {
	rec := session.Record{SessionID: "77777777-7777-4777-8777-777777777777", ProxyURL: "http://127.0.0.1:1"}
	if _, err := proxyURLForSession(rec); err == nil {
		t.Fatal("expected an error for an unreachable proxy")
	}
}

// TestRefreshSessionRecordKeepsASwitchOnResume: a resumed session takes a
// different path through the record (its original shape is preserved), so the
// switch write-back has to happen there too — otherwise the second resume
// reverts to whatever model the session first reopened with.
func TestRefreshSessionRecordKeepsASwitchOnResume(t *testing.T) {
	restoreHome := setTempHome(t)
	defer restoreHome()
	workDir := setTempWorkDir(t)
	defer workDir()

	cwd, _ := os.Getwd()
	rec := session.Record{
		SessionID:  "88888888-8888-4888-8888-888888888888",
		WorkDir:    cwd,
		Model:      "old-model",
		Provider:   "old-provider",
		LaunchArgs: []string{"old-model", "--provider", "old-provider", "--fast-model", "fast"},
		Recorded:   time.Now().Add(-time.Hour),
	}
	if err := session.Save(sessionCacheDir(), rec); err != nil {
		t.Fatal(err)
	}

	refreshSessionRecord(sessionCacheDir(), &sessionSpec{ID: rec.SessionID, Resume: true},
		"new-provider", "new-model", "", "fast", 0,
		[]string{"new-model", "--provider", "new-provider", "--fast-model", "fast"})

	got, err := session.Load(sessionCacheDir(), rec.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "new-model" || got.Provider != "new-provider" {
		t.Fatalf("record = %s/%s, want new-provider/new-model", got.Provider, got.Model)
	}
	joined := strings.Join(got.LaunchArgs, " ")
	if !strings.Contains(joined, "new-model") || strings.Contains(joined, "old-model") {
		t.Fatalf("launch args = %v", got.LaunchArgs)
	}
	if !strings.Contains(joined, "--fast-model fast") {
		t.Fatalf("unrelated flags were dropped: %v", got.LaunchArgs)
	}
	if got.ProxyURL != "" {
		t.Fatalf("a finished launch left its dead proxy URL behind: %q", got.ProxyURL)
	}
}
