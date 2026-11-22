package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/raketenkater/ultra-zen/internal/session"
)

// cmdSwitch implements `uz switch <model>`: it retargets the model of the
// ultra-zen session running in this directory, without restarting Claude Code.
//
// Why this exists: a Claude Code session's model is fixed at launch. /model
// writes the user's default for NEW sessions, and ANTHROPIC_MODEL (exported by
// ultra-zen and ignored by /model) pins every new session too, so a running
// conversation has no way to change the model that actually answers. The proxy
// already advertises and routes the whole reachable catalog; what it lacked was
// a way to say "this is my model now". `uz switch` posts to the proxy's
// /v1/switch-model, which rebinds the primary route for every subsequent turn
// of that session.
//
// The session is identified by (working directory, recorded proxy URL): the
// newest launch in this directory whose proxy still answers, or --session N /
// --port N to name it explicitly. The choice is also written back to the
// session record, so `uz resume` reopens on it.
func cmdSwitch(args []string) {
	var sessionID, portFlag string
	var model string
	var listFlag bool
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--list":
			listFlag = true
		case args[i] == "--session" && i+1 < len(args):
			i++
			sessionID = args[i]
		case strings.HasPrefix(args[i], "--session="):
			sessionID = strings.TrimPrefix(args[i], "--session=")
		case args[i] == "--port" && i+1 < len(args):
			i++
			portFlag = args[i]
		case strings.HasPrefix(args[i], "--port="):
			portFlag = strings.TrimPrefix(args[i], "--port=")
		case strings.HasPrefix(args[i], "-"):
			fmt.Fprintf(os.Stderr, "uz switch: unknown flag %s\n", args[i])
			os.Exit(2)
		default:
			model = args[i]
		}
	}
	if model == "" && !listFlag {
		fmt.Fprintln(os.Stderr, "Usage: uz switch <model> [--session <id>] [--port <port>]")
		fmt.Fprintln(os.Stderr, "  List the models this session can switch to: uz switch --list")
		os.Exit(2)
	}

	rec, baseURL, err := resolveLiveSession(sessionID, portFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uz switch: %v\n", err)
		os.Exit(1)
	}

	if listFlag {
		listModels(baseURL)
		return
	}

	res, err := postSwitch(baseURL, model)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uz switch: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("[ultra-zen] model now %s (%s)\n", res.Model, res.Provider)
	if rec != nil {
		// Persist so `uz resume` replays the model the user settled on. The
		// launch args are what a resume replays, so rewrite their leading model
		// token and the provider flag alongside it.
		saved := *rec
		saved.Model = res.Model
		saved.Provider = res.Provider
		saved.LaunchArgs = applySwitchToLaunchArgs(saved.LaunchArgs, rec.Model, res.Model, res.Provider)
		if u, err := url.Parse(baseURL); err == nil && u.Port() != "" {
			// Strip the recorded port: a resume must bind a fresh one, and the
			// old proxy still owns the recorded port.
			saved.Port = 0
		}
		if err := session.Save(sessionCacheDir(), saved); err != nil {
			fmt.Fprintf(os.Stderr, "uz switch: known-model switch applied, but could not update the session record: %v\n", err)
		}
	}
}

// switchResponse mirrors the proxy's /v1/switch-model reply.
type switchResponse struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	BaseURL  string `json:"baseURL"`
}

func postSwitch(baseURL, model string) (switchResponse, error) {
	body, _ := json.Marshal(map[string]string{"model": model})
	resp, err := http.Post(baseURL+"/v1/switch-model", "application/json", bytes.NewReader(body))
	if err != nil {
		return switchResponse{}, fmt.Errorf("connect to the session proxy at %s: %w", baseURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return switchResponse{}, fmt.Errorf("%s", msg)
	}
	var out switchResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return switchResponse{}, fmt.Errorf("unexpected reply from proxy: %w", err)
	}
	return out, nil
}

// listModels prints the models the running session can switch to.
func listModels(baseURL string) {
	resp, err := http.Get(baseURL + "/v1/models")
	if err != nil {
		fmt.Fprintf(os.Stderr, "uz switch: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var payload struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			Disabled    bool   `json:"disabled"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		fmt.Fprintf(os.Stderr, "uz switch: %v\n", err)
		os.Exit(1)
	}
	for _, m := range payload.Data {
		if m.Disabled {
			continue
		}
		name := m.DisplayName
		if name == "" {
			name = m.ID
		}
		fmt.Printf("%-52s %s\n", m.ID, name)
	}
}

// resolveLiveSession finds the running session for the current directory (or
// the explicitly named one) and the proxy URL it is talking to.
//
// It deliberately does not trust ~/.cache/ultra-zen/proxy.json: that file names
// whichever proxy wrote last, and with several sessions live it can point at
// another conversation's proxy — switching a model there would silently retarget
// the wrong session. The proxy URL is instead recovered per session: recorded
// in the session record when available, otherwise derived from the running
// claude process's ANTHROPIC_BASE_URL, and finally checked against the record.
func resolveLiveSession(sessionID, portFlag string) (*session.Record, string, error) {
	cacheDir := sessionCacheDir()
	workDir, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	recs, err := session.List(cacheDir, workDir, claudeProjectsDir())
	if err != nil {
		return nil, "", fmt.Errorf("read recorded sessions: %w", err)
	}
	if sessionID != "" {
		for i := range recs {
			if recs[i].SessionID == sessionID {
				base, err := proxyURLForSession(recs[i])
				return &recs[i], base, err
			}
		}
		return nil, "", fmt.Errorf("no recorded session %q in %s", sessionID, workDir)
	}
	// Newest first: the session a user is most likely switching is the most
	// recently launched one in this directory that still has a live proxy.
	for i := range recs {
		base, err := proxyURLForSession(recs[i])
		if err != nil {
			continue
		}
		return &recs[i], base, nil
	}
	if portFlag != "" {
		if _, err := strconv.Atoi(portFlag); err != nil {
			return nil, "", fmt.Errorf("--port %q is not a number", portFlag)
		}
		return nil, "http://127.0.0.1:" + portFlag, nil
	}
	return nil, "", fmt.Errorf("no live ultra-zen session for %s (start one with `uz`, or pass --port)", workDir)
}

// proxyURLForSession resolves the proxy address a recorded session is using:
// the explicitly recorded one, else the live claude process's
// ANTHROPIC_BASE_URL, then verifies it answers.
func proxyURLForSession(rec session.Record) (string, error) {
	if rec.ProxyURL != "" && proxyAlive(rec.ProxyURL) {
		return rec.ProxyURL, nil
	}
	if rec.Port > 0 {
		base := "http://127.0.0.1:" + strconv.Itoa(rec.Port)
		if proxyAlive(base) {
			return base, nil
		}
	}
	return "", fmt.Errorf("session %s has no reachable proxy", rec.SessionID)
}

// proxyAlive reports whether addr answers the proxy health endpoint.
func proxyAlive(addr string) bool {
	client := http.Client{Timeout: 400 * time.Millisecond}
	resp, err := client.Get(addr + "/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
