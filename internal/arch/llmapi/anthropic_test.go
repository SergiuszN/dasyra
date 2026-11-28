package llmapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dasyra/internal/app/llm"
	"dasyra/internal/dom"
)

// wireOf is the request as the API gets it.
func wireOf(t *testing.T, r llm.Request) map[string]any {
	t.Helper()
	raw, err := json.Marshal(encodeClaude(r))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func blocksOf(turn any) []map[string]any {
	var out []map[string]any
	for _, b := range turn.(map[string]any)["content"].([]any) {
		out = append(out, b.(map[string]any))
	}
	return out
}

func TestAnthropicRequestHasSystemApartAndToolResultsInOneUserTurn(t *testing.T) {
	thinking := json.RawMessage(`[{"type":"thinking","thinking":"","signature":"sig"}]`)
	req := wireOf(t, llm.Request{
		Model: llm.Model{ID: "claude-haiku-5-5", Effort: "high"},
		Tools: []llm.Tool{{Name: "web_search", Description: "Search", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Messages: []llm.Message{
			llm.System("persona").Cached(),
			llm.User("calendar").Cached(),
			llm.User("history"),
			{Role: "assistant", Text: "Looking", Reasoning: thinking, ToolCalls: []llm.ToolCall{{ID: "t1", Name: "web_search", Arguments: `{"query":"x"}`}, {ID: "t2", Name: "web_search", Arguments: ""}}},
			{Role: "tool", ToolCallID: "t1", Text: "one"},
			{Role: "tool", ToolCallID: "t2", Text: "two"},
		},
	})

	system := req["system"].([]any)[0].(map[string]any)
	if system["text"] != "persona" || system["cache_control"] == nil {
		t.Fatalf("system %v", system)
	}
	if req["max_tokens"] == nil || req["thinking"].(map[string]any)["type"] != "adaptive" || req["output_config"].(map[string]any)["effort"] != "high" {
		t.Fatalf("request %v", req)
	}
	if tool := req["tools"].([]any)[0].(map[string]any); tool["name"] != "web_search" || tool["input_schema"] == nil {
		t.Fatalf("tool %v", tool)
	}

	turns := req["messages"].([]any)
	if len(turns) != 3 {
		t.Fatalf("user, assistant, user expected: %v", turns)
	}
	user := blocksOf(turns[0])
	if len(user) != 2 || user[0]["cache_control"] == nil || user[1]["cache_control"] != nil || user[1]["text"] != "history" {
		t.Fatalf("joined user turn %v", user)
	}
	assistant := blocksOf(turns[1])
	if len(assistant) != 4 || assistant[0]["signature"] != "sig" || assistant[1]["text"] != "Looking" ||
		assistant[2]["input"].(map[string]any)["query"] != "x" || assistant[3]["input"] == nil {
		t.Fatalf("assistant turn %v", assistant)
	}
	results := blocksOf(turns[2])
	if turns[2].(map[string]any)["role"] != "user" || len(results) != 2 || results[0]["type"] != "tool_result" || results[0]["tool_use_id"] != "t1" ||
		results[0]["cache_control"] != nil || results[1]["content"] != "two" || results[1]["cache_control"] == nil {
		t.Fatalf("tool results %v", results)
	}
}

func TestAnthropicEffortNoneTurnsThinkingOffAndForeignReasoningIsLeftOut(t *testing.T) {
	req := wireOf(t, llm.Request{Model: llm.Model{ID: "claude-haiku-5-5", Effort: "none"}, Messages: []llm.Message{
		{Role: "user", Text: "Photos", Images: []string{"data:image/jpeg;base64,AA", "https://example.com/a.png"}},
		{Role: "assistant", Text: "nice", Reasoning: json.RawMessage(`[{"type":"reasoning.text","text":"hm"}]`)},
		llm.User(""),
		llm.User("and?"),
	}})
	if req["thinking"].(map[string]any)["type"] != "disabled" || req["output_config"] != nil || req["system"] != nil {
		t.Fatalf("request %v", req)
	}
	turns := req["messages"].([]any)
	photos := blocksOf(turns[0])
	if src := photos[1]["source"].(map[string]any); src["type"] != "base64" || src["media_type"] != "image/jpeg" || src["data"] != "AA" {
		t.Fatalf("photo %v", photos[1])
	}
	if src := photos[2]["source"].(map[string]any); src["type"] != "url" || src["url"] != "https://example.com/a.png" {
		t.Fatalf("linked image %v", photos[2])
	}
	if a := blocksOf(turns[1]); len(a) != 1 || a[0]["text"] != "nice" {
		t.Fatalf("OpenRouter's reasoning_details must not go to Anthropic: %v", a)
	}
	if last := blocksOf(turns[2]); len(last) != 1 || last[0]["text"] != "and?" || last[0]["cache_control"] == nil {
		t.Fatalf("an empty message makes no block: %v", last)
	}
}

func TestAnthropicChatDecodesAndCountsTheCost(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/messages" || r.Header.Get("x-api-key") != "sk-ant" || r.Header.Get("anthropic-version") != anthropicVersion || r.Header.Get("Authorization") != "" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = w.Write([]byte(`{"type":"message","role":"assistant","stop_reason":"tool_use","content":[
			{"type":"thinking","thinking":"","signature":"sig"},{"type":"text","text":"Let me look."},
			{"type":"tool_use","id":"toolu_1","name":"web_search","input":{"query":"x"}}],
			"usage":{"input_tokens":100000,"cache_creation_input_tokens":200000,"cache_read_input_tokens":700000,"output_tokens":100000,"output_tokens_details":{"thinking_tokens":40000}}}`))
	}))
	defer server.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	usage := &usageLog{}
	r := &Router{Log: log, Default: &Client{Usage: usage, Log: log}, Settings: settings{
		providers: map[int64]dom.AIProvider{3: {ID: 3, Name: "Anthropic", Kind: dom.ProviderAnthropic, BaseURL: server.URL, Key: "sk-ant"}},
		roles:     map[string]dom.AIRole{llm.RoleDasyra: {Role: llm.RoleDasyra, ProviderID: 3, Model: "claude-haiku-5-5"}},
		prices:    []dom.AIPrice{{ProviderID: 3, Model: "claude-haiku-5-5", Input: 1, CacheRead: 0.1, CacheWrite: 1.25, Output: 5}},
	}}
	m, err := r.Chat(llm.For(context.Background(), 7, llm.PurposeChat), llm.Request{Model: llm.Dasyra, Messages: []llm.Message{llm.User("hi")}})
	if err != nil || m.Text != "Let me look." || len(m.ToolCalls) != 1 || m.ToolCalls[0].ID != "toolu_1" || m.ToolCalls[0].Arguments != `{"query":"x"}` {
		t.Fatalf("message %+v %v", m, err)
	}
	if blocks := thinkingBlocks(m.Reasoning); len(blocks) != 1 || !strings.Contains(string(blocks[0]), `"signature":"sig"`) {
		t.Fatalf("thinking must come back as it was: %s", m.Reasoning)
	}
	if body["model"] != "claude-haiku-5-5" || body["output_config"].(map[string]any)["effort"] != "high" {
		t.Fatalf("request %v", body)
	}
	u := usage.records[0]
	if u.UserID != 7 || u.PromptTokens != 1000000 || u.CachedTokens != 700000 || u.CacheWriteTokens != 200000 || u.CompletionTokens != 100000 || u.ReasoningTokens != 40000 {
		t.Fatalf("usage %+v", u)
	}
	if !u.Estimated || math.Abs(u.Cost-(0.1+0.07+0.25+0.5)) > 1e-9 {
		t.Fatalf("cost %+v", u)
	}
}

func TestAnthropicRefusalIsNotAskedAgain(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"type":"message","stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber"},"content":[],"usage":{"input_tokens":10,"output_tokens":0}}`))
	}))
	defer server.Close()
	retryPauseForTest(t)
	c := &Client{Kind: dom.ProviderAnthropic, Key: "k", BaseURL: server.URL, Usage: &usageLog{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	_, err := c.Chat(context.Background(), llm.Request{Model: llm.Model{ID: "claude-haiku-5-5"}, Messages: []llm.Message{llm.User("hi")}})
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "cyber") || calls != 1 {
		t.Fatalf("error %v after %d calls", err, calls)
	}
}

func TestAnthropicReplyCutAtMaxTokens(t *testing.T) {
	text := json.RawMessage(`{"type":"text","text":"a long answer"}`)
	call := json.RawMessage(`{"type":"tool_use","id":"t","name":"save","input":{}}`)
	if m, err := decodeClaude(claudeResponse{StopReason: "max_tokens", Content: []json.RawMessage{text}}); err != nil || m.Text != "a long answer" {
		t.Fatalf("a cut text is still an answer: %+v %v", m, err)
	}
	if _, err := decodeClaude(claudeResponse{StopReason: "max_tokens", Content: []json.RawMessage{text, call}}); err == nil {
		t.Fatal("a tool call may be cut in the middle")
	}
	if _, err := decodeClaude(claudeResponse{StopReason: "max_tokens"}); err == nil {
		t.Fatal("thinking alone is no answer")
	}
	if _, err := decodeClaude(claudeResponse{}); err == nil {
		t.Fatal("a response without a message must fail")
	}
}

func TestCheckAsksAnthropicForItsModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("x-api-key") != "good" || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "no", http.StatusUnauthorized)
		}
	}))
	defer server.Close()
	r := &Router{Default: &Client{}}
	if err := r.Check(context.Background(), dom.AIProvider{Kind: dom.ProviderAnthropic, BaseURL: server.URL, Key: "bad"}); err == nil {
		t.Fatal("a wrong key must fail")
	}
	if err := r.Check(context.Background(), dom.AIProvider{Kind: dom.ProviderAnthropic, BaseURL: server.URL, Key: "good"}); err != nil {
		t.Fatal(err)
	}
	if c := r.client(dom.AIProvider{Kind: dom.ProviderAnthropic}); c.url("/messages") != "https://api.anthropic.com/v1/messages" {
		t.Fatalf("default address %s", c.url("/messages"))
	}
}
