package sqlite

import (
	"strings"
	"testing"
	"time"

	"dasyra/internal/dom"
)

func TestAISettingsRoundTrip(t *testing.T) {
	ai := AISettings{openTest(t)}
	p := &dom.AIProvider{Name: "GLM", Kind: dom.ProviderOpenAI, BaseURL: "https://api.z.ai/api/paas/v4", Key: "k1"}
	must(t, ai.SaveProvider(ctx, p))
	p.Key = "k2"
	must(t, ai.SaveProvider(ctx, p))
	if got, _ := ai.Provider(ctx, p.ID); got == nil || got.Key != "k2" || got.Name != "GLM" {
		t.Fatalf("provider %+v", got)
	}

	must(t, ai.SaveRole(ctx, dom.AIRole{Role: "dasyra", ProviderID: p.ID, Model: " glm-5.2 "}))
	must(t, ai.SaveRole(ctx, dom.AIRole{Role: "reflection", Effort: "low"}))
	must(t, ai.SaveRole(ctx, dom.AIRole{Role: "text_reader", Model: "x"}))
	must(t, ai.SaveRole(ctx, dom.AIRole{Role: "text_reader"})) // back to defaults
	roles, err := ai.Roles(ctx)
	if err != nil || len(roles) != 2 || roles["dasyra"].Model != "glm-5.2" || roles["dasyra"].ProviderID != p.ID || roles["reflection"].ProviderID != 0 {
		t.Fatalf("roles %+v %v", roles, err)
	}

	must(t, ai.DeleteProvider(ctx, p.ID))
	roles, _ = ai.Roles(ctx)
	if gone, _ := ai.Provider(ctx, p.ID); gone != nil || len(roles) != 1 || roles["reflection"].Effort != "low" {
		t.Fatalf("after delete %+v %+v", gone, roles)
	}
}

func TestPricesAndEstimatedUsage(t *testing.T) {
	db := openTest(t)
	ai := AISettings{db}
	p := &dom.AIProvider{Name: "GLM", Kind: dom.ProviderOpenAI, BaseURL: "https://x"}
	must(t, ai.SaveProvider(ctx, p))
	must(t, ai.SavePrice(ctx, dom.AIPrice{ProviderID: p.ID, Model: "glm-5.2", Input: 1}))
	must(t, ai.SavePrice(ctx, dom.AIPrice{ProviderID: p.ID, Model: "glm-5.2", Input: 0.6, Output: 2.2}))
	if got, _ := ai.Price(ctx, p.ID, "glm-5.2"); got == nil || got.Input != 0.6 || got.Output != 2.2 {
		t.Fatalf("price %+v", got)
	}

	log := UsageLog{db}
	must(t, log.Record(ctx, dom.Usage{Purpose: "chat", Model: "glm-5.2", PromptTokens: 10, Cost: 0.001, Estimated: true}))
	must(t, log.Record(ctx, dom.Usage{Purpose: "chat", Model: "llama3", PromptTokens: 10}))
	must(t, log.Record(ctx, dom.Usage{Purpose: "chat", Model: "anthropic/x", PromptTokens: 10, Cost: 0.002}))
	totals, err := Report{db}.Totals(ctx, Filter{})
	if err != nil || totals.Estimated != 1 || totals.Unpriced != 1 || totals.Calls != 3 {
		t.Fatalf("totals %+v %v", totals, err)
	}

	must(t, ai.DeleteProvider(ctx, p.ID))
	if prices, _ := ai.Prices(ctx); len(prices) != 0 {
		t.Fatalf("prices of a deleted provider stay: %+v", prices)
	}
}

func TestAIAccountRefreshIsClaimedByOneAndLosesToANewLogin(t *testing.T) {
	db := openTest(t)
	ai, accounts := AISettings{db}, AIAccounts{db}
	must(t, accounts.SaveLogin(ctx, dom.AIAccount{ProviderID: 9, ClientID: "app", AccessToken: "a", RefreshToken: "r"}))
	if a, err := accounts.Account(ctx, 9); a != nil || err != nil {
		t.Fatalf("a login without its provider: %+v %v", a, err)
	}

	p := &dom.AIProvider{Name: "My plan", Kind: dom.ProviderChatGPT}
	must(t, ai.SaveProvider(ctx, p))
	old := dom.AIAccount{ProviderID: p.ID, ClientID: "app", Subject: "u", Email: "alex@example.com", AccessToken: "a1", RefreshToken: "r1", ExpiresAt: time.Unix(1000, 0)}
	must(t, accounts.SaveLogin(ctx, old))
	first, _ := accounts.ClaimRefresh(ctx, old, time.Now().Add(time.Minute))
	second, _ := accounts.ClaimRefresh(ctx, old, time.Now().Add(time.Minute))
	if !first || second {
		t.Fatalf("claims %v %v", first, second)
	}
	fresh := old
	fresh.AccessToken, fresh.RefreshToken = "a2", "r2"
	must(t, accounts.SaveRefresh(ctx, fresh, "r1"))
	must(t, accounts.SaveRefresh(ctx, old, "r1")) // late, the token is not r1 any more
	a, err := accounts.Account(ctx, p.ID)
	if err != nil || a.AccessToken != "a2" || !a.ExpiresAt.Equal(old.ExpiresAt) || a.ClientID != "app" || a.Subject != "u" || a.Email != "alex@example.com" {
		t.Fatalf("account %+v %v", a, err)
	}
	if free, _ := accounts.ClaimRefresh(ctx, *a, time.Now().Add(time.Minute)); !free {
		t.Fatal("a saved refresh ends the claim")
	}

	must(t, UsageLog{db}.Record(ctx, dom.Usage{Purpose: "chat", Model: "gpt-6-luna", PromptTokens: 10, Subscription: true}))
	if totals, err := (Report{db}).Totals(ctx, Filter{}); err != nil || totals.Unpriced != 0 || totals.Calls != 1 {
		t.Fatalf("totals %+v %v", totals, err)
	}
	must(t, ai.DeleteProvider(ctx, p.ID))
	if a, _ := accounts.Account(ctx, p.ID); a != nil {
		t.Fatal("the login of a deleted provider stays")
	}
}

func TestAIAccountOfTheOldLoginCountsAsNoneAndTheHostStays(t *testing.T) {
	db := openTest(t)
	accounts := AIAccounts{db}
	_, err := db.ExecContext(ctx, "INSERT INTO ai_accounts (provider_id, access_token, refresh_token, expires_at) VALUES (1, 'a', 'r', 1)")
	must(t, err)
	if a, err := accounts.Account(ctx, 1); a != nil || err != nil {
		t.Fatalf("a login of the Codex client: %+v %v", a, err)
	}
	first, err := accounts.Host(ctx)
	must(t, err)
	if second, err := accounts.Host(ctx); err != nil || second != first || !strings.HasPrefix(first, "urn:uuid:") || len(first) != 45 {
		t.Fatalf("hosts %q %q %v", first, second, err)
	}
}
