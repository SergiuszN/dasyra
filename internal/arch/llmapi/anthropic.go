package llmapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"dasyra/internal/app/llm"
)

// The Anthropic Messages API, spoken natively: the system prompt apart from the messages, content as typed blocks,
// tool results in a user turn, thinking blocks passed back as they came.

const (
	anthropicURL     = "https://api.anthropic.com/v1"
	anthropicVersion = "2026-10-21"
	// Required by the API, thinking counts into it. More would not fit into chatTimeout without streaming anyway
	anthropicMaxTokens = 16000
)

// errRefused is a reply declined by the model's safety checks: asking again gives the same.
var errRefused = errors.New("the model refused to answer")

type claudeRequest struct {
	Model        string            `json:"model"`
	MaxTokens    int               `json:"max_tokens"`
	System       []any             `json:"system,omitempty"`
	Messages     []turn            `json:"messages"`
	Tools        []claudeTool      `json:"tools,omitempty"`
	Thinking     map[string]string `json:"thinking,omitempty"`
	OutputConfig map[string]string `json:"output_config,omitempty"`
}

type turn struct {
	Role    string `json:"role"`
	Content []any  `json:"content"` // blocks, and thinking blocks as the raw JSON they came in
}

type block struct {
	Type         string            `json:"type"`
	Text         string            `json:"text,omitempty"`
	Source       *imageSource      `json:"source,omitempty"`
	ID           string            `json:"id,omitempty"` // tool_use
	Name         string            `json:"name,omitempty"`
	Input        json.RawMessage   `json:"input,omitempty"`
	ToolUseID    string            `json:"tool_use_id,omitempty"` // tool_result
	Content      string            `json:"content,omitempty"`
	CacheControl map[string]string `json:"cache_control,omitempty"`
}

type imageSource struct {
	Type      string `json:"type"` // base64 or url
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type claudeTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"input_schema"`
}

type claudeResponse struct {
	Content     []json.RawMessage `json:"content"`
	StopReason  string            `json:"stop_reason"`
	StopDetails struct {
		Category string `json:"category"`
	} `json:"stop_details"`
	Usage *claudeUsage `json:"usage"`
}

type claudeUsage struct {
	InputTokens   int `json:"input_tokens"` // after the last cache breakpoint only
	CacheCreation int `json:"cache_creation_input_tokens"`
	CacheRead     int `json:"cache_read_input_tokens"`
	OutputTokens  int `json:"output_tokens"`
	OutputDetails struct {
		ThinkingTokens int `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

// usage counts the way the accounting does: cached tokens and cache writes are part of the prompt tokens.
func (u claudeUsage) usage() usage {
	out := usage{PromptTokens: u.InputTokens + u.CacheCreation + u.CacheRead, CompletionTokens: u.OutputTokens}
	out.PromptDetails.CachedTokens, out.PromptDetails.CacheWriteTokens = u.CacheRead, u.CacheCreation
	out.CompletionDetails.ReasoningTokens = u.OutputDetails.ThinkingTokens
	return out
}

func (c *Client) messages(ctx context.Context, r llm.Request) (llm.Message, error) {
	body, err := json.Marshal(encodeClaude(r))
	if err != nil {
		return llm.Message{}, err
	}
	c.Log.Debug("AI request", "provider", c.name(), "model", r.Model.ID, "body", string(body))

	var resp claudeResponse
	if err := c.post(ctx, c.url("/messages"), "application/json", bytes.NewReader(body), &resp); err != nil {
		return llm.Message{}, err
	}
	if resp.Usage != nil {
		c.record(ctx, r.Model.ID, resp.Usage.usage())
	}
	m, err := decodeClaude(resp)
	if err == nil && resp.StopReason == "max_tokens" {
		c.Log.Warn("AI reply cut at max_tokens", "provider", c.name(), "model", r.Model.ID)
	}
	return m, err
}

// encodeClaude builds the request. System messages go to the system prompt, the rest become user and assistant
// turns; neighbours of one role are joined, so the results of parallel tool calls come back in a single user turn,
// as the API wants. Cache breakpoints sit where they do for Anthropic models on OpenRouter: on the stable parts
// and on the last message. Effort none turns thinking off, any other runs adaptive thinking at that effort.
func encodeClaude(r llm.Request) claudeRequest {
	out := claudeRequest{Model: r.Model.ID, MaxTokens: anthropicMaxTokens}
	for _, t := range r.Tools {
		out.Tools = append(out.Tools, claudeTool{Name: t.Name, Description: t.Description, Schema: t.Parameters})
	}
	switch r.Model.Effort {
	case "":
	case "none":
		out.Thinking = map[string]string{"type": "disabled"}
	default:
		out.Thinking = map[string]string{"type": "adaptive"}
		out.OutputConfig = map[string]string{"effort": r.Model.Effort}
	}

	for i, m := range r.Messages {
		blocks := claudeBlocks(m)
		if len(blocks) == 0 {
			continue
		}
		if last, ok := blocks[len(blocks)-1].(block); ok && (m.Cache || i == len(r.Messages)-1) {
			last.CacheControl = ephemeral
			blocks[len(blocks)-1] = last
		}
		if m.Role == "system" {
			out.System = append(out.System, blocks...)
			continue
		}
		role := "user" // tool results too
		if m.Role == "assistant" {
			role = "assistant"
		}
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == role {
			out.Messages[n-1].Content = append(out.Messages[n-1].Content, blocks...)
			continue
		}
		out.Messages = append(out.Messages, turn{Role: role, Content: blocks})
	}
	return out
}

// claudeBlocks is the content of one message, in the order the model writes it: thinking, text, tool calls.
// An empty text block is refused by the API, so there is none.
func claudeBlocks(m llm.Message) []any {
	if m.Role == "tool" {
		return []any{block{Type: "tool_result", ToolUseID: m.ToolCallID, Content: m.Text}}
	}
	var out []any
	if m.Role == "assistant" {
		for _, raw := range thinkingBlocks(m.Reasoning) {
			out = append(out, raw)
		}
	}
	if m.Text != "" {
		out = append(out, block{Type: "text", Text: m.Text})
	}
	for _, url := range m.Images {
		out = append(out, imageBlock(url))
	}
	for _, c := range m.ToolCalls {
		input := json.RawMessage(c.Arguments)
		if !json.Valid(input) {
			input = json.RawMessage("{}")
		}
		out = append(out, block{Type: "tool_use", ID: c.ID, Name: c.Name, Input: input})
	}
	return out
}

// thinkingBlocks are the thinking blocks of an earlier reply, untouched: the model continues its reasoning from
// them after the tool results. Reasoning kept from another provider is in another format and is left out.
func thinkingBlocks(reasoning json.RawMessage) []json.RawMessage {
	var blocks []json.RawMessage
	if json.Unmarshal(reasoning, &blocks) != nil {
		return nil
	}
	for _, b := range blocks {
		var kind struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(b, &kind) != nil || (kind.Type != "thinking" && kind.Type != "redacted_thinking") {
			return nil
		}
	}
	return blocks
}

// imageBlock takes the data URL the photos come as, anything else is passed as a link.
func imageBlock(url string) block {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		if mediaType, data, ok := strings.Cut(rest, ";base64,"); ok {
			return block{Type: "image", Source: &imageSource{Type: "base64", MediaType: mediaType, Data: data}}
		}
	}
	return block{Type: "image", Source: &imageSource{Type: "url", URL: url}}
}

func decodeClaude(r claudeResponse) (llm.Message, error) {
	out := llm.Message{Role: "assistant"}
	var thinking []json.RawMessage
	for _, raw := range r.Content {
		var b struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(raw, &b); err != nil {
			return out, fmt.Errorf("invalid response from AI: %w", err)
		}
		switch b.Type {
		case "text":
			out.Text += b.Text
		case "tool_use":
			out.ToolCalls = append(out.ToolCalls, llm.ToolCall{ID: b.ID, Name: b.Name, Arguments: string(b.Input)})
		case "thinking", "redacted_thinking":
			thinking = append(thinking, raw)
		}
	}
	if len(thinking) > 0 {
		out.Reasoning, _ = json.Marshal(thinking)
	}

	switch r.StopReason {
	case "":
		return out, errors.New("invalid response from AI: no message")
	case "refusal":
		return out, fmt.Errorf("%w (%s)", errRefused, r.StopDetails.Category)
	case "max_tokens":
		// A long text is still an answer, a tool call may be cut in the middle of its arguments
		if out.Text == "" || len(out.ToolCalls) > 0 {
			return out, errors.New("the AI reply was cut at max_tokens before it was complete")
		}
	}
	return out, nil
}
