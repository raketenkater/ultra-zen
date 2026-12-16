// Package proxy — responses.go adapts the OpenAI Responses API (which the
// ChatGPT subscription backend at chatgpt.com/backend-api/codex serves) to the
// Chat Completions wire format the rest of the proxy already translates to and
// from Anthropic. The proxy keeps talking one internal language — OpenAI Chat
// Completions — and this file bridges that language to the Responses API on the
// upstream side, so every hardened Anthropic<->chat-completions translation in
// request.go/response.go/stream.go applies unchanged to ChatGPT models.
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Responses base path is joined to the upstream BaseURL (CodexSubBase). The
// backend serves inference at {base}/responses and does not offer
// chat/completions.
const responsesPath = "/responses"

// ---------------------------------------------------------------------------
// Request translation: openAIRequest (chat completions) -> Responses API body.
// ---------------------------------------------------------------------------

// responsesRequest is the subset of the Responses API request body ultra-zen
// needs. It mirrors what llm-openai-via-codex sends to the same backend and is
// deliberately minimal: the codex backend rejects unknown fields (e.g.
// store:true), so anything we do not use is left out.
type responsesRequest struct {
	Model        string            `json:"model"`
	Input        []json.RawMessage `json:"input"`
	Instructions string            `json:"instructions,omitempty"`
	Tools        []json.RawMessage `json:"tools,omitempty"`
	ToolChoice   json.RawMessage   `json:"tool_choice,omitempty"`
	Store        bool              `json:"store"` // always false; backend rejects true
	Stream       bool              `json:"stream"`
	Reasoning    *responsesReason  `json:"reasoning,omitempty"`

	// MaxOutputTokens is forwarded so a long agent turn is not cut short by the
	// backend's own invisible default. Measured live 2026-11-25: shape validation
	// accepts any value here (1, 8, 15, 0 and even negative numbers all pass
	// validation and reach the quota check), so no minimum gate is needed; only a
	// non-positive budget is dropped, since "no budget" is what
	// max_output_tokens:0 would mean to a reader.
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`

	// Include always carries reasoning.encrypted_content on the codex path so
	// the backend returns reasoning summary deltas (mirrors the codex CLI).
	Include []string `json:"include,omitempty"`
}

type responsesReason struct {
	Effort  string `json:"effort,omitempty"`  // low|medium|high|... (model's ladder)
	Summary string `json:"summary,omitempty"` // auto|concise|detailed|none
	Context string `json:"context,omitempty"` // auto|current_turn|all_turns
}

// toResponses translates a chat-completions request (already produced from
// Anthropic by anthropicRequest.toOpenAI) into a Responses API request body.
//
// Chat-completions message roles map to Responses input items:
//
//	system        -> instructions (joined, single string)
//	user          -> {"role":"user","content":[...]}
//	assistant     -> {"role":"assistant","content":[...]}
//	tool          -> {"type":"function_call_output","call_id":...,"output":...}
//
// Assistant tool_calls map to a single {"type":"function_call","call_id","name",
// "arguments"} item. Responses API requires function_calls to be grouped after
// the assistant text (they are not separate messages), and function_call_output
// items must reference a call_id the backend has seen.
func toResponses(req *openAIRequest) ([]byte, error) {
	body := responsesRequest{
		Model:        req.Model,
		Instructions: instructionsFrom(req),
		Store:        false,
		Stream:       true, // the codex backend requires stream:true upstream
		// Temperature is NOT forwarded: the ChatGPT backend rejects it outright
		// (verified live: {"detail":"Unsupported parameter: temperature"} for
		// any value, including 0). Sending it failed every turn that carried
		// Claude Code's default temperature.
	}
	// Forward the output budget so a long agent turn is not cut short by the
	// backend's invisible default. Measured live 2026-11-25: the backend accepts
	// any max_output_tokens value that passes shape validation, so the only guard
	// is a non-positive budget (which would read as "no budget").
	if req.MaxTokens > 0 {
		body.MaxOutputTokens = req.MaxTokens
	}

	// Reasoning: every codex model defaults to default_reasoning_summary:"none",
	// so without an explicit summary request the backend emits no
	// response.reasoning_summary_text.delta at all — the reasoning branch in
	// responsesEventToChatChunks was unreachable and a turn that only thought
	// looked like dead air. Ask for a summary; the adapter buffers it in
	// stream.go and only surfaces it when no real answer arrives.
	body.Reasoning = &responsesReason{
		Summary: "auto",
		Context: "current_turn",
	}
	// The codex CLI always asks for encrypted reasoning content; the backend
	// includes the summary deltas we translate when this is present.
	body.Include = []string{"reasoning.encrypted_content"}
	if len(req.Tools) > 0 {
		var raw []json.RawMessage
		if err := json.Unmarshal(req.Tools, &raw); err == nil && len(raw) > 0 {
			tools := make([]json.RawMessage, 0, len(raw))
			for _, t := range raw {
				tools = append(tools, convertTool(t))
			}
			if len(tools) > 0 {
				body.Tools = tools
				// tool_choice is only legal alongside tools. Send the FLAT Responses
				// shape: measured live 2026-11-25 the backend accepts both the flat
				// {type,name} form and a nested {type,function:{name}} one, so this
				// is not a rejection fix — the flat form is what the Responses API
				// (and the codex CLI) document, and it round-trips unambiguously.
				// Nothing is sent when there are no tools, since a named choice with
				// no matching tool cannot resolve.
				if len(req.ToolChoice) > 0 {
					if tc := convertToolChoice(req.ToolChoice); len(tc) > 0 {
						body.ToolChoice = tc
					}
				}
			}
		}
	}

	var input []json.RawMessage
	var pendingCallIDs []string // function_calls awaiting a function_call_output
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			// Already folded into Instructions; system messages mid-conversation
			// are rare and the backend only accepts one instructions string.
			continue
		case "user":
			item := map[string]any{
				"role":    "user",
				"content": contentToResponses(m.Content),
			}
			raw, _ := json.Marshal(item)
			input = append(input, raw)
		case "assistant":
			// Emit the assistant text, then any function_calls. The Responses API
			// wants them as separate items but in the same turn.
			text := contentString(m.Content)
			if text != "" {
				item := map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"type": "output_text", "text": text}},
				}
				raw, _ := json.Marshal(item)
				input = append(input, raw)
			}
			for _, tc := range m.ToolCalls {
				args := tc.Function.Arguments
				if args == "" {
					args = "{}"
				}
				// NOTE: role is omitted on function_call items. Measured live
				// 2026-11-25, the backend accepts role:"assistant" here too, so this
				// is not a rejection fix — the Responses API models function calls as
				// standalone items (call_id/name/arguments), not as messages, and
				// omitting the role keeps the item in that documented shape.
				// responsesEventToChatChunks tracks pending call_ids so matching
				// outputs to calls still works.
				item := map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": args,
				}
				raw, _ := json.Marshal(item)
				input = append(input, raw)
				if tc.ID != "" {
					pendingCallIDs = append(pendingCallIDs, tc.ID)
				}
			}
		case "tool":
			// Chat-completions "tool" message -> function_call_output. If the
			// call_id was never announced (compaction dropped the assistant
			// turn), the backend would reject the orphan; drop it instead.
			if m.ToolCallID == "" || !contains(pendingCallIDs, m.ToolCallID) {
				continue
			}
			item := map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  contentString(m.Content),
			}
			raw, _ := json.Marshal(item)
			input = append(input, raw)
		}
	}
	body.Input = input
	// A conversation can translate to zero items — e.g. a continuation whose only
	// message was a system prompt that folded into instructions. Measured live
	// 2026-11-25 the backend accepts an empty or absent input, but an explicit
	// single user turn keeps the request self-describing and avoids relying on the
	// backend's own empty-input fallback.
	if len(body.Input) == 0 {
		raw, _ := json.Marshal(map[string]any{
			"role":    "user",
			"content": []map[string]any{{"type": "input_text", "text": "continue"}},
		})
		body.Input = []json.RawMessage{raw}
	}

	return json.Marshal(body)
}

// instructionsFrom collects the system message into a single instructions
// string, as the Responses API expects.
func instructionsFrom(req *openAIRequest) string {
	var parts []string
	for _, m := range req.Messages {
		if m.Role == "system" {
			if s := contentString(m.Content); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// contentToResponses converts a chat-completions content value (string or
// blocks) into the Responses "content" array shape. The backend accepts both a
// plain string and an array of {type,input_text,text} items; using the array
// keeps the door open for future image support.
func contentToResponses(content any) any {
	s := contentString(content)
	if s == "" {
		return []map[string]any{{"type": "input_text", "text": ""}}
	}
	return []map[string]any{{"type": "input_text", "text": s}}
}

// convertTool maps a chat-completions tool (already the {type:"function",
// function:{name,parameters}} shape) into a Responses API function tool. The
// two shapes differ only in that Responses tools carry name/description/
// parameters at the top level rather than nested under function.
func convertTool(raw json.RawMessage) json.RawMessage {
	var t struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &t); err != nil || t.Function.Name == "" {
		return raw // pass through; the backend will reject unknown shapes visibly
	}
	params := t.Function.Parameters
	if len(params) == 0 {
		params = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	out := map[string]any{
		"type":       "function",
		"name":       t.Function.Name,
		"parameters": params,
		"strict":     false,
	}
	if t.Function.Description != "" {
		out["description"] = t.Function.Description
	}
	b, _ := json.Marshal(out)
	return b
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// convertToolChoice re-shapes a chat-completions tool_choice into the FLAT
// Responses form. The chat-completions named form nests the name under
// "function" ({"type":"function","function":{"name":X}}); the Responses API
// documents {"type":"function","name":X}. Both are accepted live (2026-11-25),
// but the flat form is canonical here so the body never depends on the
// backend's tolerance. The string forms ("auto", "required", "none") are
// identical in both APIs and pass through untouched. Anything unrecognised is
// dropped: a malformed tool_choice fails the whole turn, and losing the
// constraint is better than losing the answer.
func convertToolChoice(raw json.RawMessage) json.RawMessage {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil
	}
	if raw[0] == '"' {
		switch s {
		case `"auto"`, `"required"`, `"none"`:
			return raw
		case `"any"`:
			return json.RawMessage(`"required"`)
		default:
			return nil
		}
	}
	var tc struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil {
		return nil
	}
	if tc.Type != "function" && tc.Type != "tool" {
		return nil
	}
	name := tc.Name
	if name == "" && tc.Function != nil {
		name = tc.Function.Name
	}
	if name == "" {
		return nil
	}
	b, err := json.Marshal(map[string]any{"type": "function", "name": name})
	if err != nil {
		return nil
	}
	return b
}

// ---------------------------------------------------------------------------
// Upstream transport: POST {base}/responses with Bearer + ChatGPT-Account-ID.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Response translation: Responses SSE -> Chat Completions SSE chunks.
// ---------------------------------------------------------------------------

// newScanner returns a line scanner configured for large SSE lines (tool
// arguments can be big).
func newScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	return sc
}

// responsesSSEStream converts the Responses API SSE stream into the
// chat-completions SSE chunk stream the rest of the proxy expects. It is the
// inverse of toResponses and lets streamTranslate consume a codex-sub response
// unchanged.
// responsesEventTerminal reports whether an event ends the Responses turn. The
// backend treats response.completed / response.incomplete / response.failed as
// the last event of a stream, but it does NOT necessarily close the socket
// afterwards — and before this check the translator kept scanning for a
// connection close that never came. Because the client's body is only closed
// when the relay returns, every codex turn hung until the 120s idle watchdog
// fired (measured: 4s+ blocked, indefinitely on a real backend). The turn must
// end on the terminal event, exactly as the chat path ends on [DONE].
func responsesEventTerminal(payload string) bool {
	var ev responsesEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return false
	}
	switch ev.Type {
	case "response.completed", "response.incomplete", "response.failed", "error":
		return true
	}
	return false
}

// responsesSSEStream translates a Responses SSE stream into chat-completions
// chunks. It closes the upstream body when the terminal event arrives: the
// backend may hold the socket open after the turn is finished, and only a
// closed body releases the connection (and lets net/http cancel the request
// context) instead of parking the relay until the idle watchdog.
func responsesSSEStream(ctx context.Context, body io.Reader) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		sc := newScanner(body)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			// A terminal failure event must abort the relay even though the HTTP
			// status was already 200: the backend streams errors as events, and
			// silently skipping them (as this path once did) turns a failed turn
			// into a clean-looking empty answer.
			if msg, failed := responsesEventFailure(payload); failed {
				pw.CloseWithError(fmt.Errorf("codex backend: %s", msg))
				return
			}
			chunks, ok := responsesEventToChatChunks(payload)
			if !ok {
				continue
			}
			for _, c := range chunks {
				raw, err := json.Marshal(c)
				if err != nil {
					continue
				}
				select {
				case <-ctx.Done():
					return // relay abandoned downstream; stop feeding a dead pipe
				default:
				}
				if _, err := pw.Write([]byte("data: " + string(raw) + "\n\n")); err != nil {
					return // reader gone (e.g. scanner aborted past 8MB line)
				}
			}
			if responsesEventTerminal(payload) {
				// The turn is over. Emit the [DONE] sentinel the chat relay
				// expects and stop reading: the backend may keep the socket
				// open, and waiting for that close is what hung every codex
				// turn until the 120s idle watchdog.
				_, _ = io.WriteString(pw, "data: [DONE]\n\n")
				if closer, ok := body.(io.Closer); ok {
					closer.Close()
				}
				return
			}
		}
		if err := sc.Err(); err != nil {
			// Upstream broke mid-stream: propagate the error through the pipe so
			// streamTranslate aborts with an error event. Writing [DONE] here —
			// as this path once did unconditionally — would mask every mid-stream
			// cut as a clean completion and Claude Code would accept a half answer.
			pw.CloseWithError(err)
			return
		}
		// Terminate the chat-completions stream like any gateway would.
		_, _ = io.WriteString(pw, "data: [DONE]\n\n")
	}()
	return pr
}

// responsesEventToChatChunks maps one Responses SSE event payload to zero or
// more chat-completions stream chunks. It returns ok=false when the event
// carries nothing the chat-completions shape needs (e.g. a response.created
// or error-session event).
func responsesEventToChatChunks(payload string) ([]chatChunk, bool) {
	var ev responsesEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return nil, false
	}
	switch ev.Type {
	case "response.output_text.delta":
		if ev.Delta == "" {
			return nil, false
		}
		return []chatChunk{{
			ID: "msg_codex",
			Choices: []chatChoice{{
				Index: 0,
				Delta: chatDelta{Content: ev.Delta},
			}},
		}}, true
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		// The codex models think before answering. Relay the summary as
		// reasoning_content: stream.go buffers it and only surfaces it when no
		// real answer arrives, so a reasoning-only turn is not an empty one and
		// a normal turn is not cluttered with the model's scratchpad. Without
		// this the thinking phase looked like dead air (and, for a turn that
		// only thought, like a degenerate empty completion).
		if ev.Delta == "" {
			return nil, false
		}
		return []chatChunk{{
			ID: "msg_codex",
			Choices: []chatChoice{{
				Index: 0,
				Delta: chatDelta{ReasoningContent: ev.Delta},
			}},
		}}, true
	case "response.output_item.done":
		if ev.Item.Type != "function_call" {
			return nil, false
		}
		args := ev.Item.Arguments
		if args == "" {
			args = "{}"
		}
		return []chatChunk{{
			ID: "msg_codex",
			Choices: []chatChoice{{
				Index: 0,
				Delta: chatDelta{ToolCalls: []chatTool{{
					Index: 0,
					ID:    ev.Item.CallID,
					Type:  "function",
					Function: chatToolFunction{
						Name:      ev.Item.Name,
						Arguments: args,
					},
				}}},
			}},
		}}, true
	case "response.completed":
		if ev.Response == nil {
			return nil, false
		}
		return []chatChunk{{
			ID: "msg_codex",
			Choices: []chatChoice{{
				Index:        0,
				Delta:        chatDelta{},
				FinishReason: "stop",
			}},
			Usage: &chatUsage{
				PromptTokens:     ev.Response.Usage.InputTokens,
				CompletionTokens: ev.Response.Usage.OutputTokens,
			},
		}}, true
	case "response.incomplete":
		// The backend ended the turn early (output budget exhausted, content
		// filter, ...) and reports it here instead of response.completed. This
		// event was previously dropped, so a truncated turn looked exactly like a
		// clean one and Claude Code accepted a half answer. Emit a finish chunk
		// carrying finish_reason=length, which streamTranslate maps to the
		// Anthropic "max_tokens" stop_reason and routes through its
		// continuation logic.
		finish := "length"
		usage := &chatUsage{}
		if ev.Response != nil {
			usage.PromptTokens = ev.Response.Usage.InputTokens
			usage.CompletionTokens = ev.Response.Usage.OutputTokens
			if ev.Response.IncompleteDetails != nil {
				switch ev.Response.IncompleteDetails.Reason {
				case "content_filter":
					finish = "content_filter"
				case "max_output_tokens", "":
					finish = "length"
				default:
					finish = "length"
				}
			}
		}
		return []chatChunk{{
			ID: "msg_codex",
			Choices: []chatChoice{{
				Index:        0,
				Delta:        chatDelta{},
				FinishReason: finish,
			}},
			Usage: usage,
		}}, true
	default:
		return nil, false
	}
}

// responsesEventFailure reports whether an SSE payload is a terminal failure
// event and, if so, the message to surface. The ChatGPT backend reports errors
// inside a 200 OK SSE stream (response.failed, and bare error events), so the
// relay must inspect events rather than rely on the HTTP status.
func responsesEventFailure(payload string) (string, bool) {
	var ev responsesEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return "", false
	}
	switch ev.Type {
	case "response.failed":
		if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
			return ev.Response.Error.Message, true
		}
		return "response failed upstream", true
	case "error":
		if ev.Message != "" {
			return ev.Message, true
		}
		if ev.Error != nil && ev.Error.Message != "" {
			return ev.Error.Message, true
		}
		if ev.Code != "" {
			return "error " + ev.Code, true
		}
		return "error event from codex backend", true
	}
	return "", false
}

// chatChunk / chatChoice / chatDelta / chatTool / chatUsage mirror the
// chat-completions streaming chunk shape streamState already parses.
type chatChunk struct {
	ID      string       `json:"id"`
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage,omitempty"`
}

type chatChoice struct {
	Index        int       `json:"index"`
	Delta        chatDelta `json:"delta"`
	FinishReason string    `json:"finish_reason,omitempty"`
}

type chatDelta struct {
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []chatTool `json:"tool_calls,omitempty"`
}

type chatTool struct {
	Index    int              `json:"index"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function chatToolFunction `json:"function"`
}

type chatToolFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// responsesEvent is one SSE event from the Responses API. Only the fields the
// chat-completions translation needs are modeled; unknown fields are ignored.
type responsesEvent struct {
	Type string `json:"type"`
	// response.output_text.delta
	Delta string `json:"delta"`
	// response.output_item.done
	Item struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"item"`
	// bare "error" events
	Code    string `json:"code"`
	Message string `json:"message"`
	Error   *struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	// response.completed / response.incomplete / response.failed
	Response *struct {
		ID                string            `json:"id"`
		Status            string            `json:"status"`
		IncompleteDetails *incompleteDetail `json:"incomplete_details"`
		Error             *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"response"`
}

type incompleteDetail struct {
	Reason string `json:"reason"`
}

// sendResponses posts a translated Responses request to the upstream and
// returns the raw HTTP response (streamed). Used only by the codex-sub kind.
//
// The codex-specific header is set on the request itself rather than through a
// per-request http.Transport: a fresh Transport per call shares no connection
// pool, so every turn paid for a new TCP+TLS handshake against the backend.
func sendResponses(ctx context.Context, upstream Upstream, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.BaseURL+responsesPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+upstream.APIKey)
	req.Header.Set("Content-Type", "application/json")
	// The backend streams; ask for SSE so it does not buffer.
	req.Header.Set("Accept", "text/event-stream")
	if upstream.AccountID != "" {
		req.Header.Set("ChatGPT-Account-ID", upstream.AccountID)
	}
	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	// The codex backend always streams; if a non-2xx status comes back, read and
	// return the body so the caller can classify it.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
	}
	return resp, nil
}
