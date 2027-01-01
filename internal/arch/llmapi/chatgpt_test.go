package llmapi

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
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
func (s *accounts) Host(context.Context) (string, error) { return "urn:uuid:host", nil }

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

func TestChatGPTCallsWithAPriceKeepItApartFromTheCost(t *testing.T) {
	r, _, usage := subscription(t, working(), func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, toolReply) })
	s := r.Settings.(settings)
	s.prices = []dom.AIPrice{{ProviderID: 1, Model: "gpt-6-luna", Input: 1e6, CacheRead: 1e5, CacheWrite: 2e6, Output: 1e7}}
	r.Settings = s
	if _, err := r.Chat(context.Background(), llm.Request{Model: llm.Dasyra}); err != nil {
		t.Fatal(err)
	}
	if u := usage.records[0]; u.Cost != 0 || u.Estimated || u.ListCost == nil || *u.ListCost != 10+8+20+200 {
		t.Fatalf("usage %+v", u)
	}
}

func working() *dom.AIAccount {
	return &dom.AIAccount{ProviderID: 1, AccessToken: "a1", RefreshToken: "r1", ClientID: "oaiapp_1", Subject: "user", Email: "alex@example.com", ExpiresAt: time.Now().Add(time.Hour)}
}

const toolReply = `event: response.output_item.done
data: {"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc"}}

: keep-alive

data: {"type":"response.output_item.done","item":{"id":"msg_1","status":"completed","type":"message","role":"assistant","content":[{"type":"output_text","text":"Let me look."}]}}

data: {"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"c1","namespace":"dasyra","name":"web_search","arguments":"{\"query\":\"x\"}"}}

data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":80,"cache_write_tokens":10},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":15}}}}

`

func TestChatGPTChatRefreshesARefusedTokenAndSendsItsItemsBack(t *testing.T) {
	var body map[string]any
	refreshes := 0
	r, store, usage := subscription(t, working(), func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/accounts/oauth/token" {
			refreshes++
			form, _ := url.ParseQuery(string(raw))
			if form.Get("refresh_token") != "r1" || form.Get("client_id") != "oaiapp_1" || form.Get("resource") != chatGPTURL {
				t.Errorf("refresh %s", raw)
			}
			_, _ = io.WriteString(w, `{"access_token":"a2","refresh_token":"r2","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer a1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer a2" || r.Header.Get("session_id") != "dasyra-7-chat" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		body = nil
		_ = json.Unmarshal(raw, &body)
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
	if refreshes != 1 || store.a.RefreshToken != "r2" || store.a.ClientID != "oaiapp_1" || time.Until(store.a.ExpiresAt) < 50*time.Minute {
		t.Fatalf("%d refreshes, account %+v", refreshes, store.a)
	}
	if u := usage.records[0]; u.PromptTokens != 100 || u.CachedTokens != 80 || u.CacheWriteTokens != 10 || u.CompletionTokens != 20 || u.ReasoningTokens != 15 || !u.Subscription || u.Cost != 0 || u.ListCost != nil {
		t.Fatalf("usage %+v", u)
	}
	if body["model"] != "gpt-6-luna" || body["instructions"] != "persona" || body["store"] != false || body["stream"] != true || body["reasoning"].(map[string]any)["effort"] != "high" {
		t.Fatalf("request %v", body)
	}
	group := body["tools"].([]any)[0].(map[string]any)
	if group["type"] != "namespace" || group["name"] != "dasyra" {
		t.Fatalf("tools %v", group)
	}
	if tool := group["tools"].([]any)[0].(map[string]any); tool["type"] != "function" || tool["name"] != "web_search" || tool["strict"] != false || tool["parameters"] == nil {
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
	if len(input) != len(types) || input[0].(map[string]any)["encrypted_content"] != "enc" || input[2].(map[string]any)["namespace"] != "dasyra" || input[3].(map[string]any)["output"] != "" {
		t.Fatalf("items %v", input)
	}
}

func TestChatGPTTroublesThatARetryDoesNotMend(t *testing.T) {
	calls := 0
	r, _, _ := subscription(t, working(), func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`)
	})
	if _, err := r.Chat(context.Background(), llm.Request{Model: llm.Dasyra}); !errors.Is(err, errSubscription) || !strings.Contains(err.Error(), chatGPTUsage) || calls != 1 {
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

// openAI is the login server: it signs an ID token with the claims the test sets.
func openAI(t *testing.T, claims *map[string]any, scope *string) http.HandlerFunc {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jwks.json":
			fmt.Fprintf(w, `{"keys":[{"kid":"k","kty":"RSA","n":%q,"e":%q}]}`, enc(key.N.Bytes()), enc(big.NewInt(int64(key.E)).Bytes()))
		case "/api/accounts/oauth/token":
			if r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("code") != "code" || r.PostFormValue("client_id") != "oaiapp_1" ||
				r.PostFormValue("code_verifier") == "" || r.PostFormValue("redirect_uri") != loginReturn || r.PostFormValue("resource") != chatGPTURL {
				t.Errorf("form %v", r.PostForm)
			}
			body, _ := json.Marshal(*claims)
			signed := enc([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + enc(body)
			sum := sha256.Sum256([]byte(signed))
			signature, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
			fmt.Fprintf(w, `{"access_token":"a","refresh_token":"r","id_token":%q,"expires_in":3600,"scope":%q}`, signed+"."+enc(signature), *scope)
		case "/models":
			_, _ = io.WriteString(w, `{"models":[{"slug":"b","visibility":"list"},{"slug":"hidden","visibility":"hide"},{"slug":"a","visibility":"list"}]}`)
		}
	}
}

func TestChatGPTLogin(t *testing.T) {
	ctx := context.Background()
	var claims map[string]any
	scope := "openid " + planScope
	r, store, _ := subscription(t, nil, openAI(t, &claims, &scope))
	g := r.ChatGPT
	// start begins a login and returns what the link asks for, with the claims OpenAI would answer with
	start := func() url.Values {
		t.Helper()
		if err := g.StartLogin(ctx, 1); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(g.Login(1).URL)
		if err != nil {
			t.Fatal(err)
		}
		claims = map[string]any{"iss": chatGPTAuthURL, "sub": "user", "aud": []string{"oaiapp_1"}, "exp": time.Now().Add(time.Hour).Unix(),
			"nonce": u.Query().Get("nonce"), "email": "alex@example.com"}
		return u.Query()
	}
	address := func(q url.Values) string {
		return loginReturn + "?code=code&client_id=oaiapp_1&state=" + q.Get("state")
	}

	q := start()
	if q.Get("client_id") != newClient || q.Get("agent_name_hint") != "Dasyra" || q.Get("ext_agent_host_id") != "urn:uuid:host" || q.Get("code_challenge") == "" {
		t.Fatalf("link %v", q)
	}
	for _, wrong := range []string{"", "hello", loginReturn + "?code=code&client_id=oaiapp_1&state=other"} {
		if err := g.FinishLogin(ctx, 1, wrong); err == nil || g.Login(1) == nil {
			t.Fatalf("address %q: %v", wrong, err)
		}
	}
	if err := g.FinishLogin(ctx, 1, " "+address(q)+"\n"); err != nil {
		t.Fatal(err)
	}
	if a := store.a; a.ClientID != "oaiapp_1" || a.Subject != "user" || a.Email != "alex@example.com" || a.AccessToken != "a" || a.RefreshToken != "r" || g.Login(1) != nil {
		t.Fatalf("account %+v", a)
	}
	if models, err := g.Models(ctx, 1); err != nil || strings.Join(models, " ") != "b a" {
		t.Fatalf("models %v %v", models, err)
	}

	// The next login keeps the client, and one that fails leaves the saved login alone
	if q := start(); q.Get("client_id") != "oaiapp_1" || q.Has("agent_name_hint") || q.Get("login_hint") != "alex@example.com" {
		t.Fatalf("second link %v", q)
	}
	g.CancelLogin(1)
	store.a.AccessToken = "saved"
	for name, spoil := range map[string]func(){
		"nonce": func() { claims["nonce"] = "other" }, "audience": func() { claims["aud"] = "oaiapp_2" }, "issuer": func() { claims["iss"] = "https://example.com" },
		"expired": func() { claims["exp"] = 1 }, "another user": func() { claims["sub"] = "other" }, "no plan": func() { scope = "openid" },
	} {
		q := start()
		spoil()
		if err := g.FinishLogin(ctx, 1, address(q)); err == nil || store.a.AccessToken != "saved" || g.Login(1) != nil {
			t.Errorf("%s: %v, account %+v", name, err, store.a)
		}
		scope = "openid " + planScope
	}
	if err := g.FinishLogin(ctx, 1, loginReturn+"?error=access_denied&state="+start().Get("state")); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("declined: %v", err)
	}
	start()
	g.logins[1].Until = time.Now()
	if l := g.Login(1); l.Error == "" {
		t.Error("a login waits for ever")
	}
}

func TestChatGPTForgedIDToken(t *testing.T) {
	claims, scope := map[string]any{"iss": chatGPTAuthURL, "sub": "user", "aud": "c", "exp": 4000000000, "nonce": "n"}, ""
	server := openAI(t, &claims, &scope)
	r, _, _ := subscription(t, nil, server)
	enc := base64.RawURLEncoding.EncodeToString
	body, _ := json.Marshal(claims)
	for _, head := range []string{`{"alg":"RS256","kid":"k"}`, `{"alg":"none"}`, `{"alg":"RS256","kid":"other"}`} {
		if _, err := r.ChatGPT.identity(context.Background(), enc([]byte(head))+"."+enc(body)+"."+enc(make([]byte, 256)), "c", "n"); err == nil {
			t.Errorf("accepted %s", head)
		}
	}
}
