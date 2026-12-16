package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestToResponsesBasic(t *testing.T) {
	oreq := &openAIRequest{
		Model:     "gpt-5.6-sol",
		MaxTokens: 1024,
		Messages: []openAIMessage{
			{Role: "system", Content: "You are helpful."},
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "hello"},
		},
	}
	body, err := toResponses(oreq)
	if err != nil {
		t.Fatalf("toResponses: %v", err)
	}
	var r responsesRequest
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if r.Model != "gpt-5.6-sol" || r.Instructions != "You are helpful." {
		t.Fatalf("model/instructions = %q / %q", r.Model, r.Instructions)
	}
	if !r.Stream || r.Store {
		t.Fatalf("stream=%v store=%v, want stream:true store:false", r.Stream, r.Store)
	}
	if len(r.Input) != 2 {
		t.Fatalf("input = %d items, want 2 (system folded into instructions)", len(r.Input))
	}
	// first input is the user message
	var first map[string]any
	_ = json.Unmarshal(r.Input[0], &first)
	if first["role"] != "user" {
		t.Fatalf("first input role = %v", first["role"])
	}
}

func TestToResponsesToolsAndToolResults(t *testing.T) {
	// tools: pass as already-built JSON
	tools := json.RawMessage(`[
		{"type":"function","function":{"name":"search","description":"find","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}
	]`)
	oreq := &openAIRequest{
		Model: "gpt-5.6-sol",
		Tools: tools,
		Messages: []openAIMessage{
			{Role: "user", Content: "search now"},
			{Role: "assistant", Content: "", ToolCalls: []openAITool{{
				ID: "call_1", Type: "function",
				Function: openAIToolFunc{Name: "search", Arguments: `{"q":"x"}`},
			}}},
			{Role: "tool", ToolCallID: "call_1", Content: "result"},
		},
	}
	body, err := toResponses(oreq)
	if err != nil {
		t.Fatalf("toResponses: %v", err)
	}
	var r responsesRequest
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(r.Tools) != 1 {
		t.Fatalf("tools = %d, want 1", len(r.Tools))
	}
	var tool map[string]any
	_ = json.Unmarshal(r.Tools[0], &tool)
	if tool["name"] != "search" || tool["type"] != "function" {
		t.Fatalf("tool = %+v", tool)
	}
	if tool["strict"] != false {
		t.Fatalf("tool strict = %v, want false", tool["strict"])
	}
	// 3 input items: user, function_call (empty assistant text emits no text
	// item), function_call_output.
	if len(r.Input) != 3 {
		t.Fatalf("input = %d items, want 3", len(r.Input))
	}
	// The middle item is the function_call.
	var call map[string]any
	_ = json.Unmarshal(r.Input[1], &call)
	if call["type"] != "function_call" || call["name"] != "search" || call["call_id"] != "call_1" {
		t.Fatalf("function_call item = %+v", call)
	}
	var last map[string]any
	_ = json.Unmarshal(r.Input[len(r.Input)-1], &last)
	if last["type"] != "function_call_output" || last["call_id"] != "call_1" {
		t.Fatalf("last input = %+v, want function_call_output call_1", last)
	}
}

func TestResponsesEventToChatChunks(t *testing.T) {
	cases := []struct {
		name string
		ev   string
		want string // substring the chunk should contain
	}{
		{"text", `{"type":"response.output_text.delta","delta":"Hello"}`, `"content":"Hello"`},
		{"tool", `{"type":"response.output_item.done","item":{"type":"function_call","call_id":"c1","name":"search","arguments":"{\"q\":\"x\"}"}}`, `"name":"search"`},
		{"completed", `{"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":10,"output_tokens":20}}}`, `"prompt_tokens":10`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			chunks, ok := responsesEventToChatChunks(c.ev)
			if !ok {
				t.Fatalf("responsesEventToChatChunks returned ok=false")
			}
			if len(chunks) == 0 {
				t.Fatalf("no chunks")
			}
			raw, _ := json.Marshal(chunks[0])
			if !strings.Contains(string(raw), c.want) {
				t.Fatalf("chunk %s missing %q", raw, c.want)
			}
		})
	}
}

func TestResponsesSSEStreamTranslation(t *testing.T) {
	sse := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"
	out := responsesSSEStream(t.Context(), strings.NewReader(sse))
	data, _ := io.ReadAll(out)
	s := string(data)
	if !strings.Contains(s, `"content":"Hello"`) {
		t.Fatalf("translated stream missing text: %s", s)
	}
	if !strings.Contains(s, `"prompt_tokens":1`) {
		t.Fatalf("translated stream missing usage: %s", s)
	}
	if !strings.Contains(s, "[DONE]") {
		t.Fatalf("translated stream missing [DONE] terminator")
	}
}

func TestNonStreamResponsesToAnthropic(t *testing.T) {
	// Simulate the buffered Responses SSE the backend returns for a non-stream
	// caller: text + completed usage.
	sse := `data: {"type":"response.output_text.delta","delta":"Hi"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":5,"output_tokens":3}}}` + "\n\n"
	chunks := collectChatChunks([]byte(sse))
	oresp := chunksToOpenAIResponse(chunks)
	anthropic := oresp.toAnthropic("gpt-5.6-sol")
	if anthropic.Content[0].Text != "Hi" {
		t.Fatalf("text = %q, want Hi", anthropic.Content[0].Text)
	}
	if anthropic.Usage.InputTokens != 5 || anthropic.Usage.OutputTokens != 3 {
		t.Fatalf("usage = %+v", anthropic.Usage)
	}
}

func TestForwardToResponsesKind(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("path = %q, want /responses", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("ChatGPT-Account-ID") != "acct" {
			t.Errorf("ChatGPT-Account-ID = %q", r.Header.Get("ChatGPT-Account-ID"))
		}
		var body responsesRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !body.Stream {
			t.Errorf("stream not true upstream")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	s := &Server{}
	up := Upstream{BaseURL: srv.URL, APIKey: "tok", AccountID: "acct", Kind: UpstreamResponses}
	oreq := &openAIRequest{Model: "gpt-5.6-sol", Messages: []openAIMessage{{Role: "user", Content: "hi"}}}
	_, resp, err := s.forwardTo(t.Context(), up, oreq)
	if err != nil {
		t.Fatalf("forwardTo: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(data), "response.output_text.delta") {
		t.Fatalf("upstream not hit: %s", data)
	}
}

// TestToResponsesRequestShape pins the live-verified Responses contract: no
// temperature (the backend rejects it), max_output_tokens forwarded, and
// tool_choice flattened to the Responses form.
func TestToResponsesRequestShape(t *testing.T) {
	temp := 0.7
	topP := 0.9
	oreq := &openAIRequest{
		Model:       "gpt-6.2-sol",
		MaxTokens:   8000,
		Temperature: &temp,
		TopP:        &topP,
		Stop:        []string{"\n\n"},
		Tools:       json.RawMessage(`[{"type":"function","function":{"name":"search","parameters":{"type":"object","properties":{}}}}]`),
		ToolChoice:  json.RawMessage(`{"type":"function","function":{"name":"search"}}`),
		Messages:    []openAIMessage{{Role: "user", Content: "hi"}},
	}
	body, err := toResponses(oreq)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"temperature", "top_p", "stop", "store_true"} {
		if _, ok := raw[banned]; ok {
			t.Fatalf("%q must not be sent to the Responses backend: %s", banned, body)
		}
	}
	if got := raw["max_output_tokens"]; got == nil || int(got.(float64)) != 8000 {
		t.Fatalf("max_output_tokens = %v, want 8000 (%s)", got, body)
	}
	tc, ok := raw["tool_choice"].(map[string]any)
	if !ok {
		t.Fatalf("tool_choice missing: %s", body)
	}
	if tc["type"] != "function" || tc["name"] != "search" {
		t.Fatalf("tool_choice must be flat {type:function,name:search}, got %v", tc)
	}
	if _, nested := tc["function"]; nested {
		t.Fatalf("tool_choice must not nest the name under function: %v", tc)
	}
}

// TestToResponsesForwardsSmallMaxTokens: live measurement (2026-11-25) shows the
// backend accepts any max_output_tokens at shape validation, so a small budget
// must be forwarded rather than silently dropped (dropping it meant the turn
// fell back to the backend's invisible default ceiling).
func TestToResponsesForwardsSmallMaxTokens(t *testing.T) {
	body, err := toResponses(&openAIRequest{Model: "m", MaxTokens: 4, Messages: []openAIMessage{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(body, &raw)
	got, ok := raw["max_output_tokens"]
	if !ok {
		t.Fatalf("a small budget must still be forwarded: %s", body)
	}
	if int(got.(float64)) != 4 {
		t.Fatalf("max_output_tokens = %v, want 4", got)
	}
}

// TestToResponsesReasoningSummary: every codex model defaults to
// default_reasoning_summary:"none", so the proxy must ask for a summary or the
// backend emits no reasoning deltas at all and the adapter's reasoning branch
// stays dead.
func TestToResponsesReasoningSummary(t *testing.T) {
	body, err := toResponses(&openAIRequest{Model: "m", Messages: []openAIMessage{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(body, &raw)
	r, ok := raw["reasoning"].(map[string]any)
	if !ok {
		t.Fatalf("reasoning block missing: %s", body)
	}
	if r["summary"] != "auto" {
		t.Fatalf("reasoning.summary = %v, want auto", r["summary"])
	}
	inc, ok := raw["include"].([]any)
	if !ok || len(inc) == 0 || inc[0] != "reasoning.encrypted_content" {
		t.Fatalf("include must carry reasoning.encrypted_content, got %v (%s)", raw["include"], body)
	}
}

// TestToResponsesSynthesizesEmptyInput: a system-only conversation must still
// produce one user item rather than an empty input array (the backend happens
// to accept both, but an explicit turn keeps the request self-describing and
// does not depend on the backend's own empty-input fallback).
func TestToResponsesSynthesizesEmptyInput(t *testing.T) {
	body, err := toResponses(&openAIRequest{Model: "m", Messages: []openAIMessage{{Role: "system", Content: "be brief"}}})
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Input []json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(body, &raw)
	if len(raw.Input) == 0 {
		t.Fatalf("input must never be empty: %s", body)
	}
}

func TestConvertToolChoice(t *testing.T) {
	cases := []struct{ in, want string }{
		{`"auto"`, `"auto"`},
		{`"required"`, `"required"`},
		{`"none"`, `"none"`},
		{`{"type":"function","function":{"name":"x"}}`, `{"name":"x","type":"function"}`},
		{`{"type":"tool","name":"y"}`, `{"name":"y","type":"function"}`},
	}
	for _, c := range cases {
		got := string(convertToolChoice(json.RawMessage(c.in)))
		if c.want == "" {
			if got != "" {
				t.Fatalf("convertToolChoice(%s) = %s, want empty", c.in, got)
			}
			continue
		}
		var g, w any
		_ = json.Unmarshal([]byte(got), &g)
		_ = json.Unmarshal([]byte(c.want), &w)
		if fmt.Sprint(g) != fmt.Sprint(w) {
			t.Fatalf("convertToolChoice(%s) = %s, want %s", c.in, got, c.want)
		}
	}
}

// TestResponsesIncompleteIsLength pins the truncation fix: an incomplete turn
// must surface as finish_reason=length so the relay reports max_tokens instead
// of a clean end_turn over a half answer.
func TestResponsesIncompleteIsLength(t *testing.T) {
	chunks, ok := responsesEventToChatChunks(`{"type":"response.incomplete","response":{"id":"r1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":4096}}}`)
	if !ok || len(chunks) == 0 {
		t.Fatalf("response.incomplete produced no chunks")
	}
	if chunks[0].Choices[0].FinishReason != "length" {
		t.Fatalf("finish_reason = %q, want length", chunks[0].Choices[0].FinishReason)
	}
	if chunks[0].Usage == nil || chunks[0].Usage.CompletionTokens != 4096 {
		t.Fatalf("usage not carried: %+v", chunks[0].Usage)
	}
}

// TestResponsesCompletionCarriesStop: a normal completion must end with
// finish_reason=stop, otherwise the relay treats the turn as unterminated.
func TestResponsesCompletionCarriesStop(t *testing.T) {
	chunks, ok := responsesEventToChatChunks(`{"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":1,"output_tokens":2}}}`)
	if !ok || chunks[0].Choices[0].FinishReason != "stop" {
		t.Fatalf("completed turn must finish with stop, got %+v", chunks)
	}
}

// TestResponsesFailureEvents: the backend streams failures inside a 200 SSE
// body, so they must be recognised rather than silently skipped.
func TestResponsesFailureEvents(t *testing.T) {
	cases := []string{
		`{"type":"error","message":"boom"}`,
		`{"type":"error","error":{"type":"server_error","message":"kaput"}}`,
		`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"down"}}}`,
	}
	for _, ev := range cases {
		msg, failed := responsesEventFailure(ev)
		if !failed || msg == "" {
			t.Fatalf("%s not recognised as a failure", ev)
		}
	}
	if _, failed := responsesEventFailure(`{"type":"response.created"}`); failed {
		t.Fatalf("response.created wrongly treated as a failure")
	}

	// A failed stream must abort the relay, not end with a fabricated [DONE].
	sse := `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n" +
		`data: {"type":"error","message":"quota exhausted"}` + "\n\n"
	_, err := io.ReadAll(responsesSSEStream(t.Context(), strings.NewReader(sse)))
	if err == nil {
		t.Fatalf("failed Responses stream ended without an error")
	}
}

// TestResponsesReasoningDeltas checks thinking text is relayed as
// reasoning_content so a reasoning-only turn is not a degenerate empty one.
func TestResponsesReasoningDeltas(t *testing.T) {
	chunks, ok := responsesEventToChatChunks(`{"type":"response.reasoning_summary_text.delta","delta":"thinking"}`)
	if !ok || chunks[0].Choices[0].Delta.ReasoningContent != "thinking" {
		t.Fatalf("reasoning delta not relayed: %+v", chunks)
	}
}
