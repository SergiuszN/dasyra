package httpd

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"dasyra/internal/app/llm"
	"dasyra/internal/dom"
)

// checkAI accepts only the key "good"
func checkAI(_ context.Context, p dom.AIProvider) error {
	if p.Key != "good" {
		return errors.New("HTTP 401 Unauthorized")
	}
	return nil
}

func suggestPrices(_ context.Context, models []string) (map[string]dom.AIPrice, error) {
	out := map[string]dom.AIPrice{}
	for _, m := range models {
		if m == "glm-5.2" {
			out[m] = dom.AIPrice{Model: m, Input: 0.6, CacheRead: 0.11, Output: 2.2}
		}
	}
	return out, nil
}

// A role missing on the page would be reset to its default by the next save.
func TestEveryRoleIsOnThePage(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/ai")
	for _, m := range llm.Models {
		if !strings.Contains(page, `name="model_`+m.Role+`"`) {
			t.Errorf("no role %s", m.Role)
		}
	}
	if !strings.Contains(page, "$0.0123") {
		t.Error("the chat role shows what it cost")
	}
}

func TestProvidersKeepKeysOffThePage(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/ai")
	token := csrf(t, page)

	status, body := post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {token}, "name": {"GLM"}, "kind": {"openai"}, "key": {"sk-secret-1234"}})
	if status != http.StatusBadRequest || !strings.Contains(body, "needs a base URL") || !strings.Contains(body, `value="GLM"`) {
		t.Fatalf("missing base URL: %d", status)
	}
	_, body = post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {token}, "name": {"GLM"}, "kind": {"openai"},
		"base_url": {"https://api.z.ai/api/paas/v4/"}, "key": {"sk-secret-1234"}})
	if !strings.Contains(body, "Provider saved.") || !strings.Contains(body, "••••1234") || strings.Contains(body, "sk-secret") {
		t.Fatalf("saved provider page: %s", body)
	}

	// A blank key keeps the saved one, the check gets it too
	_, body = post(t, c, s.URL+"/panel/ai/providers/check", url.Values{"csrf": {token}, "id": {"1"}, "name": {"GLM 2"}, "kind": {"openai"}, "base_url": {"https://api.z.ai/api/paas/v4"}})
	if !strings.Contains(body, `value="GLM 2"`) || !strings.Contains(body, "<details class=\"provider\" open>") {
		t.Fatal("a check must keep the form as it was sent")
	}
	if !strings.Contains(body, "GLM 2: no answer: HTTP 401") {
		t.Fatalf("check with the saved key: %s", body)
	}
	_, body = post(t, c, s.URL+"/panel/ai/providers/check", url.Values{"csrf": {token}, "id": {"1"}, "name": {"GLM"}, "kind": {"openai"}, "base_url": {"https://api.z.ai/api/paas/v4"}, "key": {"good"}})
	if !strings.Contains(body, "GLM: answers /models") || !strings.Contains(body, "••••1234") {
		t.Fatalf("a check must not save: %s", body)
	}
	if status, _ := post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {"forged"}, "name": {"X"}, "kind": {"openrouter"}, "key": {"k"}}); status != http.StatusForbidden {
		t.Fatalf("forged csrf: %d", status)
	}
}

func TestRolesNeedAModelOffOpenRouterAndResetOnDelete(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/ai")
	token := csrf(t, page)
	post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {token}, "name": {"Ollama"}, "kind": {"openai"}, "base_url": {"http://ollama:11434/v1"}})

	roles := url.Values{"csrf": {token}, "provider_dasyra": {"1"}, "provider_reflection": {"0"}, "model_reflection": {"openai/gpt-6-luna"}, "effort_reflection": {"low"}}
	status, body := post(t, c, s.URL+"/panel/ai/roles", roles)
	if status != http.StatusBadRequest || !strings.Contains(body, "Chat: set a model for the provider Ollama.") {
		t.Fatalf("role without a model: %d", status)
	}
	if !strings.Contains(body, `name="model_reflection" value="openai/gpt-6-luna"`) || !strings.Contains(body, `data-track="draft"`) {
		t.Fatal("a refused form must keep what was typed")
	}
	roles.Set("model_dasyra", "qwen3:32b")
	if _, body = post(t, c, s.URL+"/panel/ai/roles", roles); !strings.Contains(body, "Roles saved") || !strings.Contains(body, `value="qwen3:32b"`) ||
		!strings.Contains(body, "runs Chat") || !strings.Contains(body, `<option value="low" selected>`) {
		t.Fatalf("saved roles: %s", body)
	}

	if _, body = post(t, c, s.URL+"/panel/ai/providers/delete", url.Values{"csrf": {token}, "id": {"1"}}); !strings.Contains(body, "Provider deleted") || strings.Contains(body, "qwen3:32b") {
		t.Fatalf("delete must reset its roles: %s", body)
	}
	if !strings.Contains(body, `value="openai/gpt-6-luna"`) {
		t.Fatal("other roles stay")
	}
}

func TestAnthropicProviderNeedsAKeyAndServesOnlyChatRoles(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/ai")
	token := csrf(t, page)

	status, body := post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {token}, "name": {"Claude"}, "kind": {"anthropic"}})
	if status != http.StatusBadRequest || !strings.Contains(body, "Anthropic needs a key.") {
		t.Fatalf("without a key: %d", status)
	}
	// No base URL: it is Anthropic's own
	if _, body = post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {token}, "name": {"Claude"}, "kind": {"anthropic"}, "key": {"good"}}); !strings.Contains(body, "Provider saved.") {
		t.Fatalf("saved provider page: %s", body)
	}
	if _, body = post(t, c, s.URL+"/panel/ai/providers/check", url.Values{"csrf": {token}, "id": {"1"}, "name": {"Claude"}, "kind": {"anthropic"}}); !strings.Contains(body, "Claude: key accepted") {
		t.Fatalf("check: %s", body)
	}

	roles := url.Values{"csrf": {token}, "provider_transcription": {"1"}, "model_transcription": {"whisper"}}
	if status, body = post(t, c, s.URL+"/panel/ai/roles", roles); status != http.StatusBadRequest || !strings.Contains(body, "Anthropic has no transcription or embedding models.") {
		t.Fatalf("transcription on Anthropic: %d", status)
	}
	roles = url.Values{"csrf": {token}, "provider_dasyra": {"1"}, "model_dasyra": {"claude-haiku-5-5"}}
	if _, body = post(t, c, s.URL+"/panel/ai/roles", roles); !strings.Contains(body, "Roles saved") || !strings.Contains(body, "No price for 1 model") {
		t.Fatalf("saved roles, the model waits for its price: %s", body)
	}
}

// fakeChatGPT logs in with the address "good".
type fakeChatGPT struct {
	login   *dom.AILogin
	account *dom.AIAccount
}

func (f *fakeChatGPT) Account(context.Context, int64) (*dom.AIAccount, error) { return f.account, nil }
func (f *fakeChatGPT) StartLogin(context.Context, int64) error {
	f.login = &dom.AILogin{URL: "https://auth.example/authorize?state=s"}
	return nil
}
func (f *fakeChatGPT) Login(int64) *dom.AILogin { return f.login }
func (f *fakeChatGPT) FinishLogin(_ context.Context, _ int64, address string) error {
	if address != "good" {
		return errors.New("wrong address")
	}
	f.login, f.account = nil, &dom.AIAccount{AccessToken: "secret-token", Email: "alex@example.com"}
	return nil
}
func (f *fakeChatGPT) CancelLogin(int64) { f.login = nil }
func (f *fakeChatGPT) Models(context.Context, int64) ([]string, error) {
	if f.account == nil {
		return nil, errors.New("not logged in")
	}
	return []string{"gpt-6-luna", "gpt-6-sol"}, nil
}

func TestChatGPTProviderLogsInWithAnAddressAndNeedsNoPrice(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/ai")
	token := csrf(t, page)
	provider := url.Values{"csrf": {token}, "id": {"1"}, "name": {"My plan"}, "kind": {"chatgpt"}}

	if _, body := post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {token}, "name": {"My plan"}, "kind": {"chatgpt"}}); !strings.Contains(body, "Provider saved.") || !strings.Contains(body, "Connect ChatGPT</button>") {
		t.Fatalf("saved without a key: %s", body)
	}
	if _, body := post(t, c, s.URL+"/panel/ai/providers/check", provider); !strings.Contains(body, "not logged in") {
		t.Fatal("a check before the login")
	}
	if status, _ := post(t, c, s.URL+"/panel/ai/providers/login", url.Values{"csrf": {"forged"}, "id": {"1"}}); status != http.StatusForbidden {
		t.Fatalf("forged login: %d", status)
	}
	if _, body := post(t, c, s.URL+"/panel/ai/providers/login", provider); !strings.Contains(body, `href="https://auth.example/authorize?state=s"`) || !strings.Contains(body, "Finish the login") {
		t.Fatalf("no link: %s", body)
	}
	finish := func(csrf, address string) (int, string) {
		return post(t, c, s.URL+"/panel/ai/providers/login/finish", url.Values{"csrf": {csrf}, "id": {"1"}, "address": {address}})
	}
	if status, _ := finish("forged", "good"); status != http.StatusForbidden {
		t.Fatalf("forged finish: %d", status)
	}
	if _, body := finish(token, "bad"); !strings.Contains(body, "not connected: wrong address") || !strings.Contains(body, "Finish the login") {
		t.Fatalf("a wrong address: %s", body)
	}
	if _, body := finish(token, "good"); !strings.Contains(body, "alex@example.com") || !strings.Contains(body, "Log in again") || strings.Contains(body, "secret-token") {
		t.Fatalf("connected: %s", body)
	}
	if _, body := post(t, c, s.URL+"/panel/ai/providers/check", provider); !strings.Contains(body, "Models: gpt-6-luna, gpt-6-sol.") {
		t.Fatal("the check lists the models")
	}

	roles := url.Values{"csrf": {token}, "provider_embedding": {"1"}, "model_embedding": {"x"}}
	if status, _ := post(t, c, s.URL+"/panel/ai/roles", roles); status != http.StatusBadRequest {
		t.Fatalf("embeddings on a subscription: %d", status)
	}
	roles = url.Values{"csrf": {token}, "provider_dasyra": {"1"}, "model_dasyra": {"gpt-6-luna"}}
	if _, body := post(t, c, s.URL+"/panel/ai/roles", roles); !strings.Contains(body, "Roles saved") || strings.Contains(body, "No price for") {
		t.Fatal("a subscription needs no price")
	}

	// It may have one, to show what the calls would cost
	if _, body := get(t, c, s.URL+"/panel/prices"); !strings.Contains(body, "My plan · Chat") || !strings.Contains(body, "Waiting for a price") {
		t.Fatalf("the model is offered a price: %s", body)
	}
}

func TestOpenRouterRoleRouting(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/ai")
	token := csrf(t, page)
	form := url.Values{
		"csrf":                         {token},
		"routing_dasyra_order":         {"deepinfra/turbo, together"},
		"routing_dasyra_quantizations": {"fp8, bf16"},
		"routing_dasyra_no_fallbacks":  {"1"},
		"routing_dasyra_prompt":        {"0"},
		"routing_dasyra_max_latency":   {`{"p90":2}`},
	}
	status, body := post(t, c, s.URL+"/panel/ai/roles", form)
	if status != http.StatusOK || !strings.Contains(body, `name="routing_dasyra_order" value="deepinfra/turbo, together"`) ||
		!strings.Contains(body, `name="routing_dasyra_quantizations" value="fp8, bf16"`) ||
		!strings.Contains(body, `name="routing_dasyra_prompt" value="0"`) ||
		!strings.Contains(body, `name="routing_dasyra_no_fallbacks" value="1" checked`) {
		t.Fatalf("routing did not round-trip, status %d", status)
	}
	form.Set("routing_dasyra_quantizations", "typo")
	status, body = post(t, c, s.URL+"/panel/ai/roles", form)
	if status != http.StatusBadRequest || !strings.Contains(body, "unknown OpenRouter quantization") ||
		!strings.Contains(body, `name="routing_dasyra_quantizations" value="typo"`) {
		t.Fatalf("invalid quantization did not keep the draft, status %d", status)
	}
	_, body = get(t, c, s.URL+"/panel/ai")
	if !strings.Contains(body, `name="routing_dasyra_quantizations" value="fp8, bf16"`) {
		t.Fatal("invalid draft replaced the saved quantizations")
	}
	_, body = post(t, c, s.URL+"/panel/ai/roles", url.Values{"csrf": {token}})
	if !strings.Contains(body, `name="routing_dasyra_order" value=""`) {
		t.Fatal("clearing the form did not reset the routing")
	}
}

func TestEndpointPricesByCacheRead(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	status, body := get(t, c, s.URL+"/panel/ai?endpoint_model=vendor/model")
	if status != http.StatusOK {
		t.Fatalf("endpoint lookup returned status %d", status)
	}
	free, paid, unknown := strings.Index(body, "free-provider"), strings.Index(body, "paid-provider"), strings.Index(body, "unknown-provider")
	if free < 0 || paid <= free || unknown <= paid {
		t.Fatal("endpoints should be sorted by cache read price with unpublished prices last")
	}
}
