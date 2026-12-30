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
