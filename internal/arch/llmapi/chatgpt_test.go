package llmapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dasyra/internal/app/llm"
	"dasyra/internal/dom"
)

// accounts keeps one login in memory.
type accounts struct {
	mu sync.Mutex
	a  *dom.AIAccount
}

func (s *accounts) Account(context.Context, int64) (*dom.AIAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.a == nil {
		return nil, nil
	}
	a := *s.a
	return &a, nil
}
func (s *accounts) SaveLogin(_ context.Context, a dom.AIAccount) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.a = &a
	return nil
}
func (s *accounts) ClaimRefresh(context.Context, dom.AIAccount, time.Time) (bool, error) {
	return true, nil
}
func (s *accounts) SaveRefresh(ctx context.Context, a dom.AIAccount, _ string) error {
	return s.SaveLogin(ctx, a)
}
func (s *accounts) SaveLimits(_ context.Context, _ int64, limits []dom.AILimit) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.a.Limits = limits
	return nil
}

func jwt(claims string) string {
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
}

// subscription is a ChatGPT whose backend and login server are both the handler.
func subscription(t *testing.T, a *dom.AIAccount, h http.HandlerFunc) (*Router, *accounts, *usageLog) {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	pause := retryPause
	retryPause = time.Millisecond
	t.Cleanup(func() { retryPause = pause })
	log, store, usage := slog.New(slog.NewTextHandler(io.Discard, nil)), &accounts{a: a}, &usageLog{}
	return &Router{Log: log, Default: &Client{Usage: usage, Log: log},
		ChatGPT: &ChatGPT{Accounts: store, Log: log, BaseURL: server.URL, AuthURL: server.URL},
		Settings: settings{
			providers: map[int64]dom.AIProvider{1: {ID: 1, Name: "My plan", Kind: dom.ProviderChatGPT}},
			roles:     map[string]dom.AIRole{llm.RoleDasyra: {Role: llm.RoleDasyra, ProviderID: 1, Model: "gpt-6-luna"}},
		}}, store, usage
}

func working() *dom.AIAccount {
	return &dom.AIAccount{ProviderID: 1, AccessToken: "a1", RefreshToken: "r1", AccountID: "acc", ExpiresAt: time.Now().Add(time.Hour)}
}

const toolReply = `event: response.output_item.done
data: {"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc"}}

: keep-alive

data: {"type":"response.output_item.done","item":{"id":"msg_1","status":"completed","type":"message","role":"assistant","content":[{"type":"output_text","text":"Let me look."}]}}

data: {"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"c1","name":"web_search","arguments":"{\"query\":\"x\"}"}}

data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":80},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":15}}}}

`

func TestChatGPTChatRefreshesARefusedTokenAndSendsItsItemsBack(t *testing.T) {
	var body map[string]any
	refreshes := 0
	r, store, usage := subscription(t, working(), func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/oauth/token" {
			refreshes++
			if !strings.Contains(string(raw), `"refresh_token":"r1"`) {
				t.Errorf("refresh %s", raw)
			}
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"r2"}`, jwt(`{"exp":4000000000}`))
			return
		}
		if r.Header.Get("Authorization") == "Bearer a1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/responses" || r.Header.Get("ChatGPT-Account-Id") != "acc" || r.Header.Get("session_id") != "dasyra-7-chat" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		body = nil
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("x-codex-primary-used-percent", "12.5")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", "4000000000")
		_, _ = io.WriteString(w, toolReply)
	})
	ctx := llm.For(context.Background(), 7, llm.PurposeChat)
	messages := []llm.Message{llm.System("persona").Cached(), llm.User("history"), {Role: "assistant", Text: "earlier"},
		{Role: "user", Text: "Photos", Images: []string{"data:image/jpeg;base64,AA"}}}
	req := llm.Request{Model: llm.Dasyra, Messages: messages, Tools: []llm.Tool{{Name: "web_search", Parameters: json.RawMessage(`{"type":"object"}`)}}}

	m, err := r.Chat(ctx, req)
	if err != nil || m.Text != "Let me look." || len(m.ToolCalls) != 1 || m.ToolCalls[0].ID != "c1" || m.ToolCalls[0].Arguments != `{"query":"x"}` {
		t.Fatalf("reply %+v %v", m, err)
	}
	if refreshes != 1 || store.a.RefreshToken != "r2" || store.a.AccountID != "acc" || store.a.Limits[0].UsedPercent != 12.5 || store.a.Limits[0].Minutes != 300 {
		t.Fatalf("%d refreshes, account %+v", refreshes, store.a)
	}
	if u := usage.records[0]; u.PromptTokens != 100 || u.CachedTokens != 80 || u.CompletionTokens != 20 || u.ReasoningTokens != 15 || !u.Subscription || u.Cost != 0 {
		t.Fatalf("usage %+v", u)
	}
	if body["model"] != "gpt-6-luna" || body["instructions"] != "persona" || body["store"] != false || body["stream"] != true || body["reasoning"].(map[string]any)["effort"] != "high" {
		t.Fatalf("request %v", body)
	}
	if tool := body["tools"].([]any)[0].(map[string]any); tool["type"] != "function" || tool["name"] != "web_search" || tool["strict"] != false || tool["parameters"] == nil {
		t.Fatalf("tool %v", tool)
	}
	input := body["input"].([]any)
	kinds := ""
	for _, i := range input {
		for _, p := range i.(map[string]any)["content"].([]any) {
			kinds += p.(map[string]any)["type"].(string) + " "
		}
	}
	if kinds != "input_text output_text input_text input_image " {
		t.Fatalf("parts %s", kinds)
	}

	req.Messages = append(messages, m, llm.Message{Role: "tool", ToolCallID: "c1", Text: ""})
	if _, err := r.Chat(ctx, req); err != nil {
		t.Fatal(err)
	}
	input = body["input"].([]any)[3:]
	types := []string{"reasoning", "message", "function_call", "function_call_output"}
	for i, want := range types {
		item := input[i].(map[string]any)
		if item["type"] != want || item["id"] != nil {
			t.Fatalf("item %d: %v", i, item)
		}
	}
	if len(input) != len(types) || input[0].(map[string]any)["encrypted_content"] != "enc" || input[3].(map[string]any)["output"] != "" {
		t.Fatalf("items %v", input)
	}
}

func TestChatGPTTroublesThatARetryDoesNotMend(t *testing.T) {
	calls := 0
	r, _, _ := subscription(t, working(), func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("x-codex-primary-used-percent", "100")
		w.Header().Set("x-codex-primary-reset-at", "4000000000")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached"}}`)
	})
	if _, err := r.Chat(context.Background(), llm.Request{Model: llm.Dasyra}); !errors.Is(err, errSubscription) || !strings.Contains(err.Error(), "resets at 2096") || calls != 1 {
		t.Fatalf("%d calls: %v", calls, err)
	}

	expired := working()
	expired.ExpiresAt = time.Now()
	r, store, _ := subscription(t, expired, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"refresh_token_reused"}}`)
	})
	if _, err := r.Chat(context.Background(), llm.Request{Model: llm.Dasyra}); !errors.Is(err, errSubscription) || store.a.Revoked != "refresh_token_reused" {
		t.Fatalf("revoked %q: %v", store.a.Revoked, err)
	}
}

func TestChatGPTCutAndSilentStreamsAreTriedAgain(t *testing.T) {
	silence := streamSilence
	streamSilence = 50 * time.Millisecond
	defer func() { streamSilence = silence }()
	calls := 0
	r, _, _ := subscription(t, working(), func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls%2 == 1 {
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
			w.(http.Flusher).Flush()
			if calls == 3 {
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			}
			return
		}
		_, _ = io.WriteString(w, toolReply)
	})
	for range 2 {
		if m, err := r.Chat(context.Background(), llm.Request{Model: llm.Dasyra}); err != nil || m.Text == "" {
			t.Fatalf("after %d calls: %+v %v", calls, m, err)
		}
	}
	if calls != 4 {
		t.Fatalf("%d calls", calls)
	}
}

func TestChatGPTLoginWithADeviceCode(t *testing.T) {
	polls := 0
	r, store, _ := subscription(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			_, _ = io.WriteString(w, `{"device_auth_id":"d","user_code":"ABCD-1234","interval":"0.01"}`)
		case "/api/accounts/deviceauth/token":
			if polls++; polls < 3 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `{"authorization_code":"code","code_verifier":"v"}`)
		case "/oauth/token":
			if r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("code") != "code" || r.PostFormValue("code_verifier") != "v" {
				t.Errorf("form %v", r.PostForm)
			}
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"r","id_token":%q}`, jwt(`{"exp":4000000000}`),
				jwt(`{"email":"alex@example.com","https://api.openai.com/auth":{"chatgpt_account_id":"acc","chatgpt_plan_type":"plus"}}`))
		case "/models":
			_, _ = io.WriteString(w, `{"models":[{"slug":"b","priority":2,"visibility":"list"},{"slug":"hidden","visibility":"hide"},{"slug":"a","priority":1}]}`)
		}
	})
	if err := r.ChatGPT.StartLogin(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if l := r.ChatGPT.Login(1); l != nil && l.Code != "ABCD-1234" {
		t.Fatalf("login %+v", l)
	}
	for end := time.Now().Add(5 * time.Second); r.ChatGPT.Login(1) != nil && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	a, _ := store.Account(context.Background(), 1)
	if a == nil || a.Email != "alex@example.com" || a.Plan != "plus" || a.AccountID != "acc" || a.RefreshToken != "r" || a.ExpiresAt.Unix() != 4000000000 {
		t.Fatalf("account %+v, login %+v", a, r.ChatGPT.Login(1))
	}
	if models, err := r.ChatGPT.Models(context.Background(), 1); err != nil || strings.Join(models, " ") != "a b" {
		t.Fatalf("models %v %v", models, err)
	}
}
