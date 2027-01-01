package llmapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"dasyra/internal/app/llm"
)

// The Responses API as a ChatGPT subscription gets it: always streamed, nothing stored there, so the model's own
// items (its encrypted reasoning too) are sent back in the tool loop.

// A reply that takes longer is given up. The stream shows that the model is alive, so it may think longer than
// chatTimeout allows
const respondTimeout = 5 * time.Minute

// A stream silent for this long hangs: while the model thinks, the backend sends a keep-alive every few seconds
var streamSilence = 30 * time.Second

type responsesRequest struct {
	Model         string            `json:"model"`
	Instructions  string            `json:"instructions"`
	Input         []any             `json:"input"` // items, and the model's own ones as raw JSON
	Tools         []toolGroup       `json:"tools,omitempty"`
	ToolChoice    string            `json:"tool_choice"`
	ParallelCalls bool              `json:"parallel_tool_calls"`
	Reasoning     map[string]string `json:"reasoning,omitempty"`
	Include       []string          `json:"include"`
	Store         bool              `json:"store"`
	Stream        bool              `json:"stream"`
	CacheKey      string            `json:"prompt_cache_key"`
}

type inputItem struct {
	Type      string        `json:"type"` // message, function_call, function_call_output
	Role      string        `json:"role,omitempty"`
	Content   []contentPart `json:"content,omitempty"`
	CallID    string        `json:"call_id,omitempty"`
	Name      string        `json:"name,omitempty"`
	Arguments string        `json:"arguments,omitempty"`
	Output    *string       `json:"output,omitempty"` // required in a result, an empty one too
}

type contentPart struct {
	Type     string `json:"type"` // input_text, output_text, input_image
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// toolGroup holds our tools: a subscription takes functions only inside a namespace.
type toolGroup struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Tools       []responsesTool `json:"tools"`
}

type responsesTool struct {
	Type string `json:"type"`
	llm.Tool
	Strict bool `json:"strict"`
}

type responsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	InputDetails struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens  int `json:"output_tokens"`
	OutputDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u responsesUsage) usage() usage {
	out := usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens}
	out.PromptDetails.CachedTokens, out.PromptDetails.CacheWriteTokens = u.InputDetails.CachedTokens, u.InputDetails.CacheWriteTokens
	out.CompletionDetails.ReasoningTokens = u.OutputDetails.ReasoningTokens
	return out
}

func (c *Client) respond(ctx context.Context, r llm.Request) (llm.Message, error) {
	if c.ChatGPT == nil {
		return llm.Message{}, fmt.Errorf("%w: logins are not set up here", errSubscription)
	}
	// One cache per person and kind of work: the calls that share a prompt prefix
	payer := llm.PayerOf(ctx)
	session := fmt.Sprintf("dasyra-%d-%s", payer.UserID, payer.Purpose)
	body, err := json.Marshal(encodeResponses(r, session))
	if err != nil {
		return llm.Message{}, err
	}
	c.Log.Debug("AI request", "provider", c.name(), "model", r.Model.ID, "body", string(body))

	items, used, err := c.ChatGPT.stream(ctx, c.ProviderID, session, body)
	if used != nil {
		c.record(ctx, r.Model.ID, used.usage())
	}
	if err != nil {
		return llm.Message{}, err
	}
	return decodeItems(items)
}

// stream runs one call and returns the finished items of the reply.
func (g *ChatGPT) stream(ctx context.Context, providerID int64, session string, body []byte) ([]json.RawMessage, *responsesUsage, error) {
	ctx, cancelTimeout := context.WithTimeout(ctx, respondTimeout)
	defer cancelTimeout()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var silence *time.Timer // starts with the request: a token refresh before it has its own timeout
	defer func() {
		if silence != nil {
			silence.Stop()
		}
	}()
	res, err := g.call(ctx, providerID, session, func(ctx context.Context) (*http.Request, error) {
		if silence != nil {
			silence.Stop()
		}
		silence = time.AfterFunc(streamSilence, func() {
			cancel(fmt.Errorf("ChatGPT has been silent for %s", streamSilence))
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url("/responses"), bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
		}
		return req, err
	})
	if err != nil {
		return nil, nil, because(ctx, err)
	}
	defer res.Body.Close()

	var items []json.RawMessage
	lines := bufio.NewReader(res.Body)
	for {
		line, err := lines.ReadBytes('\n')
		silence.Reset(streamSilence)
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			var e event
			if json.Unmarshal(data, &e) == nil {
				switch e.Type {
				case "response.output_item.done":
					items = append(items, e.Item)
				case "response.completed":
					return items, e.Response.Usage, nil
				case "response.incomplete":
					return nil, e.Response.Usage, fmt.Errorf("the ChatGPT reply is incomplete: %s", e.Response.Incomplete.Reason)
				case "response.failed", "error":
					return nil, e.Response.Usage, e.failure()
				}
			}
		}
		if err == io.EOF {
			return nil, nil, errors.New("the ChatGPT stream ended before the reply was complete")
		}
		if err != nil {
			return nil, nil, because(ctx, err)
		}
	}
}

// because names why the context was cancelled instead of the bare "context canceled".
func because(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil && errors.Is(err, context.Canceled) {
		return cause
	}
	return err
}

type event struct {
	Type     string          `json:"type"`
	Item     json.RawMessage `json:"item"`
	Response struct {
		Usage      *responsesUsage `json:"usage"`
		Error      apiError        `json:"error"`
		Incomplete struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
	Error apiError `json:"error"` // of an "error" event, which may also carry the fields itself
	apiError
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e event) failure() error {
	for _, f := range []apiError{e.Response.Error, e.Error, e.apiError} {
		if err := refusal(f.Code); err != nil {
			return err
		}
		if f != (apiError{}) {
			return fmt.Errorf("ChatGPT: %s: %s", f.Code, f.Message)
		}
	}
	return errors.New("ChatGPT failed without a reason")
}

// encodeResponses builds the request. The leading system messages are the instructions, the prompt order (stable
// first) stays, so the backend caches the prefix.
func encodeResponses(r llm.Request, session string) responsesRequest {
	out := responsesRequest{Model: r.Model.ID, Input: []any{}, ToolChoice: "auto", ParallelCalls: true,
		Include: []string{"reasoning.encrypted_content"}, Stream: true, CacheKey: session}
	if r.Model.Effort != "" {
		out.Reasoning = map[string]string{"effort": r.Model.Effort}
	}
	if len(r.Tools) > 0 {
		group := toolGroup{Type: "namespace", Name: "dasyra", Description: "Everything you can do"}
		for _, t := range r.Tools {
			group.Tools = append(group.Tools, responsesTool{Type: "function", Tool: t})
		}
		out.Tools = []toolGroup{group}
	}
	var instructions []string
	for _, m := range r.Messages {
		if m.Role == "system" && len(out.Input) == 0 {
			instructions = append(instructions, m.Text)
			continue
		}
		out.Input = append(out.Input, inputItems(m)...)
	}
	out.Instructions = strings.Join(instructions, "\n\n")
	return out
}

func inputItems(m llm.Message) []any {
	if m.Role == "tool" {
		return []any{inputItem{Type: "function_call_output", CallID: m.ToolCallID, Output: &m.Text}}
	}
	if own := ownItems(m.Reasoning); m.Role == "assistant" && len(own) > 0 {
		return own // text and calls are among them, in the order the model made them
	}
	role, textType := m.Role, "input_text"
	switch m.Role {
	case "assistant":
		textType = "output_text"
	case "system":
		role = "developer"
	}
	var parts []contentPart
	if m.Text != "" {
		parts = append(parts, contentPart{Type: textType, Text: m.Text})
	}
	for _, url := range m.Images {
		parts = append(parts, contentPart{Type: "input_image", ImageURL: url})
	}
	var out []any
	if len(parts) > 0 {
		out = append(out, inputItem{Type: "message", Role: role, Content: parts})
	}
	for _, c := range m.ToolCalls {
		out = append(out, inputItem{Type: "function_call", CallID: c.ID, Name: c.Name, Arguments: c.Arguments})
	}
	return out
}

var ownTypes = []string{"reasoning", "message", "function_call"}

// ownItems are the items of an earlier reply. Reasoning kept from another provider is in another format, then
// there are none.
func ownItems(reasoning json.RawMessage) []any {
	var items []json.RawMessage
	if json.Unmarshal(reasoning, &items) != nil {
		return nil
	}
	var out []any
	for _, raw := range items {
		var kind struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &kind) != nil || !slices.Contains(ownTypes, kind.Type) {
			return nil
		}
		out = append(out, raw)
	}
	return out
}

func decodeItems(items []json.RawMessage) (llm.Message, error) {
	out := llm.Message{Role: "assistant"}
	var texts []string
	var kept []map[string]json.RawMessage
	for _, raw := range items {
		var item struct {
			Type    string `json:"type"`
			Content []struct {
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		var fields map[string]json.RawMessage
		if err := errors.Join(json.Unmarshal(raw, &item), json.Unmarshal(raw, &fields)); err != nil {
			return out, fmt.Errorf("invalid response from AI: %w", err)
		}
		switch item.Type {
		case "message":
			text := ""
			for _, c := range item.Content {
				text += c.Text + c.Refusal
			}
			if text != "" {
				texts = append(texts, text)
			}
		case "function_call":
			out.ToolCalls = append(out.ToolCalls, llm.ToolCall{ID: item.CallID, Name: item.Name, Arguments: item.Arguments})
		case "reasoning":
		default:
			continue
		}
		// Nothing is stored there, so an id would point at nothing
		delete(fields, "id")
		delete(fields, "status")
		kept = append(kept, fields)
	}
	if len(texts) == 0 && len(out.ToolCalls) == 0 {
		return out, errors.New("invalid response from AI: no message")
	}
	out.Text = strings.Join(texts, "\n\n")
	var err error
	out.Reasoning, err = json.Marshal(kept)
	return out, err
}
