package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSwitchRetargetsARunningSession is the end-to-end form of the thing that
// did not work: change the model of a session that is already running, and
// have the next turn actually served by the new model.
//
// The pieces only meet here. The launch exports ANTHROPIC_MODEL, the client
// keeps sending that id on every request, and the proxy must read it as "no
// pick" after a switch rather than as a pin — otherwise the switch silently
// does nothing, which is exactly the bug this covers.
func TestSwitchRetargetsARunningSession(t *testing.T) {
	e := newEnv(t)
	fp := newFakeProvider(t, "fake-model-a", "fake-model-b")
	record := e.fakeClaudeBlocking()

	_, buf, stop := e.startBackground(fakeArgs(fp, "fake-model-a")...)
	defer stop()

	// The client's own environment names the proxy: that is where a launch
	// publishes it to a real client, and it is what a user's switch retargets.
	base := waitForBaseURL(t, record, buf)

	// What Claude Code sends: the launch model id, every turn.
	if got := chat(t, base, "fake-model-a"); !strings.Contains(got, "served by fake-model-a") {
		t.Fatalf("before switch: %q", got)
	}

	// The switch itself, typed the way a user types it, with no session id and
	// no port: the session for this directory must be found on its own.
	if r := e.run(short, "switch", "fake-model-b"); r.code != 0 {
		t.Fatalf("uz switch exited %d:\n%s", r.code, r.out())
	}

	// The client still sends the launch id; the new model must serve it.
	if got := chat(t, base, "fake-model-a"); !strings.Contains(got, "served by fake-model-b") {
		t.Fatalf("after switch, the launch id was served by %q, want fake-model-b", got)
	}
	// And a request naming nothing lands on the new primary too.
	if got := chat(t, base, ""); !strings.Contains(got, "served by fake-model-b") {
		t.Fatalf("after switch, an empty model was served by %q", got)
	}
}

// TestSwitchRefusesAnUnservedModel: a typo must not move the session onto a
// route that cannot answer, and must say why.
func TestSwitchRefusesAnUnservedModel(t *testing.T) {
	e := newEnv(t)
	fp := newFakeProvider(t, "fake-model-a")
	record := e.fakeClaudeBlocking()

	_, buf, stop := e.startBackground(fakeArgs(fp, "fake-model-a")...)
	defer stop()
	base := waitForBaseURL(t, record, buf)

	r := e.run(short, "switch", "not-a-model")
	if r.code == 0 {
		t.Fatalf("uz switch accepted an unserved model:\n%s", r.out())
	}
	requireContains(t, r.out(), "not-a-model", "error names the model")
	// The session must still be on the model it started with.
	if got := chat(t, base, "fake-model-a"); !strings.Contains(got, "served by fake-model-a") {
		t.Fatalf("a refused switch moved the session: %q", got)
	}
}

// TestSwitchRequiresALiveSession: with nothing running, `uz switch` explains
// instead of pretending to have switched something.
func TestSwitchRequiresALiveSession(t *testing.T) {
	e := newEnv(t)
	r := e.run(short, "switch", "anything")
	if r.code == 0 {
		t.Fatalf("switch with no session exited 0:\n%s", r.out())
	}
	requireContains(t, r.out(), "no live ultra-zen session", "missing-session message")
}

// TestLaunchNotesAStaleAnthropicModel is the other half of the original bug: an
// ANTHROPIC_MODEL left in the launching shell outranks every /model pick, so a
// new session silently ran on the stale model. The launch must say it ignored
// it and must not hand it to the client.
func TestLaunchNotesAStaleAnthropicModel(t *testing.T) {
	e := newEnv(t)
	fp := newFakeProvider(t, "fake-model-a")
	record := e.fakeClaude()
	e.set("ANTHROPIC_MODEL", "stale-model-from-another-shell")

	r := e.run(launchTimeout, fakeArgs(fp, "fake-model-a")...)
	if r.code != 0 {
		t.Fatalf("launch exited %d:\n%s", r.code, r.out())
	}
	requireContains(t, r.out(), "ignored inherited ANTHROPIC_MODEL=stale-model-from-another-shell", "stale-env note")

	got := strings.Join(readFileLines(t, record), "\n")
	if strings.Contains(got, "ANTHROPIC_MODEL=stale-model-from-another-shell") {
		t.Fatalf("the stale variable reached the client:\n%s", got)
	}
	requireContains(t, got, "ANTHROPIC_MODEL=fake-model-a", "client env")
}

// fakeClaudeBlocking installs a `claude` that records its environment and then
// stays alive, so a launch can be driven while "the user is in a session".
func (e *env) fakeClaudeBlocking() string {
	e.t.Helper()
	outFile := filepath.Join(e.bin, "claude-invocation.txt")
	script := "#!/bin/sh\n" +
		"env | grep -E '^ANTHROPIC_' | sort > " + shellQuote(outFile) + "\n" +
		// Block until the test tears the launch down. sleep is a child, so a
		// plain kill of the script would leave it running and the stop() call
		// would block on it; trap and reap it on the way out.
		"sleep 300 & SLEEP_PID=$!\n" +
		"trap 'kill $SLEEP_PID 2>/dev/null; exit 0' TERM INT\n" +
		"wait $SLEEP_PID || true\n"
	path := filepath.Join(e.bin, "claude")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		e.t.Fatal(err)
	}
	return outFile
}

// waitForBaseURL waits until the launched client has recorded its
// ANTHROPIC_BASE_URL and returns it.
func waitForBaseURL(t *testing.T, record string, buf *syncBuffer) string {
	t.Helper()
	deadline := time.Now().Add(launchTimeout)
	var last string
	for time.Now().Before(deadline) {
		if body, err := os.ReadFile(record); err == nil {
			for _, line := range strings.Split(string(body), "\n") {
				if strings.HasPrefix(line, "ANTHROPIC_BASE_URL=") {
					return strings.TrimSpace(strings.TrimPrefix(line, "ANTHROPIC_BASE_URL="))
				}
			}
			last = string(body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the client never received ANTHROPIC_BASE_URL; recorded env was:\n%s\nlauncher output:\n%s",
		last, buf.snapshot())
	return ""
}

// chat posts one Anthropic-shaped turn at the proxy and returns the reply text.
func chat(t *testing.T, base, model string) string {
	t.Helper()
	body := `{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(base+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/messages = %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("reply is not JSON: %v\n%s", err, raw)
	}
	if len(out.Content) == 0 {
		return ""
	}
	return out.Content[0].Text
}

// TestSwitchIsRecordedForResume closes the loop on the write-back: the model a
// session ended on must be the model `uz resume` reopens it with. Without this
// a user who switched mid-session silently returns to the launch model on the
// next resume.
func TestSwitchIsRecordedForResume(t *testing.T) {
	e := newEnv(t)
	fp := newFakeProvider(t, "fake-model-a", "fake-model-b")
	record := e.fakeClaudeBlocking()

	cmd, buf, stop := e.startBackground(fakeArgs(fp, "fake-model-a")...)
	waitForBaseURL(t, record, buf)

	if r := e.run(short, "switch", "fake-model-b"); r.code != 0 {
		t.Fatalf("uz switch exited %d:\n%s", r.code, r.out())
	}
	// Ending the session is what persists the choice.
	_ = cmd
	stop()

	// sessionCacheDir() hangs off HOME (not XDG_CACHE_HOME), like every other
	// ultra-zen record.
	dir := filepath.Join(e.home, ".cache", "ultra-zen", "claude-sessions")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no session record: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Model      string   `json:"model"`
		Provider   string   `json:"provider"`
		LaunchArgs []string `json:"launch_args"`
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("record is not JSON: %v\n%s", err, body)
	}
	if rec.Model != "fake-model-b" {
		t.Errorf("recorded model = %q, want fake-model-b (the model the session ended on)\n%s", rec.Model, body)
	}
	// The recorded launch is what a resume replays, so it must name the new
	// model and no longer move the session back onto the old one.
	var hasNew, hasOld bool
	for _, a := range rec.LaunchArgs {
		switch a {
		case "fake-model-b":
			hasNew = true
		case "fake-model-a":
			hasOld = true
		}
	}
	if !hasNew || hasOld {
		t.Errorf("recorded launch args = %v, want fake-model-b and not fake-model-a", rec.LaunchArgs)
	}
}
