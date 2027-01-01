package llmapi

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"dasyra/internal/dom"
)

// A ChatGPT subscription instead of an API key: the login, its tokens and the models. This is OpenAI's documented
// way for open-source and self-hosted apps, "Sign in with ChatGPT":
// https://developers.openai.com/siwc/token-sharing-open-source

const (
	chatGPTURL     = "https://api.openai.com/v1"
	chatGPTAuthURL = "https://auth.openai.com"
	chatGPTUsage   = "https://chatgpt.com/settings/usage"

	newClient   = "dynamic_agent_client" // the client id of a first login, OpenAI answers with an issued one
	planScope   = "chatgpt.tokens.use.direct"
	loginScopes = "openid profile email offline_access resource.invoke " + planScope
	// OpenAI sends the browser only to the computer it runs on. Nothing listens there: the bot is on a server, so
	// the user copies the address into the panel. The code in it works once and only with our verifier.
	loginReturn = "http://127.0.0.1:1455/auth/callback"

	loginTimeout   = 15 * time.Minute
	refreshMargin  = 5 * time.Minute
	refreshTimeout = 30 * time.Second
	refreshClaim   = 45 * time.Second // longer than the refresh itself
)

// errSubscription is a trouble with the subscription that asking again does not mend: no login or a used-up limit.
var errSubscription = errors.New("ChatGPT subscription")

// Refresh errors after which only a new login helps. The others, invalid_client too, may pass
var revokedCodes = []string{"invalid_grant", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated", "invalid_refresh_token", "token_expired"}

// ChatGPT keeps the logins of the providers of the ChatGPT kind.
type ChatGPT struct {
	Accounts         dom.AIAccounts
	Log              *slog.Logger
	BaseURL, AuthURL string // empty for ChatGPT itself
	HTTP             *http.Client

	refreshing sync.Mutex
	mu         sync.Mutex // guards logins
	logins     map[int64]*login
}

type login struct {
	dom.AILogin
	clientID, subject      string // of the saved login, empty at the first one
	state, nonce, verifier string
}

// Account is the login of the provider, nil when there is none.
func (g *ChatGPT) Account(ctx context.Context, providerID int64) (*dom.AIAccount, error) {
	return g.Accounts.Account(ctx, providerID)
}

// Login is the login in progress or the failed one, nil when there is none.
func (g *ChatGPT) Login(providerID int64) *dom.AILogin {
	g.mu.Lock()
	defer g.mu.Unlock()
	l := g.logins[providerID]
	if l == nil {
		return nil
	}
	if l.Error == "" && time.Now().After(l.Until) {
		l.Error = "it was not finished in time"
	}
	state := l.AILogin
	return &state
}

// StartLogin prepares the page where the user agrees. A login still waiting is kept.
func (g *ChatGPT) StartLogin(ctx context.Context, providerID int64) error {
	if l := g.Login(providerID); l != nil && l.Error == "" {
		return nil
	}
	saved, err := g.Accounts.Account(ctx, providerID)
	if err != nil {
		return err
	}
	host, err := g.Accounts.Host(ctx)
	if err != nil {
		return err
	}
	l := &login{state: secret(), nonce: secret(), verifier: secret()}
	sum := sha256.Sum256([]byte(l.verifier))
	q := url.Values{"client_id": {newClient}, "ext_agent_host_id": {host}, "response_type": {"code"}, "redirect_uri": {loginReturn},
		"scope": {loginScopes}, "resource": {chatGPTURL}, "state": {l.state}, "nonce": {l.nonce},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}
	if saved == nil {
		q.Set("agent_name_hint", "Dasyra")
	} else {
		l.clientID, l.subject = saved.ClientID, saved.Subject
		q.Set("client_id", saved.ClientID)
		q.Set("login_hint", saved.Email)
	}
	l.AILogin = dom.AILogin{URL: g.auth("/api/accounts/authorize?" + q.Encode()), Until: time.Now().Add(loginTimeout)}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.logins == nil {
		g.logins = map[int64]*login{}
	}
	g.logins[providerID] = l
	return nil
}

// secret is a random value for one login.
func secret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // does not fail on the systems Go supports
	return base64.RawURLEncoding.EncodeToString(b)
}

// CancelLogin forgets the login in progress, the saved one stays.
func (g *ChatGPT) CancelLogin(providerID int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.logins, providerID)
}

// FinishLogin takes the address the browser ended up at. A wrong address leaves the login waiting, a refusal by
// OpenAI or the user ends it.
func (g *ChatGPT) FinishLogin(ctx context.Context, providerID int64, address string) error {
	if l := g.Login(providerID); l == nil || l.Error != "" {
		return errors.New("no login is waiting, start it again")
	}
	back, err := url.Parse(strings.TrimSpace(address))
	if err != nil || back.RawQuery == "" {
		return errors.New("this is not the address from the browser: it starts with " + loginReturn)
	}
	q := back.Query()
	g.mu.Lock()
	l := g.logins[providerID]
	if l == nil || q.Get("state") != l.state {
		g.mu.Unlock()
		return errors.New("this address is from another login: open the link above again and copy the new address")
	}
	delete(g.logins, providerID) // the code works once
	g.mu.Unlock()

	account, err := g.exchange(ctx, l, q)
	if err == nil {
		account.ProviderID = providerID
		err = g.Accounts.SaveLogin(context.WithoutCancel(ctx), account)
	}
	if err != nil {
		g.Log.Error("ChatGPT login failed", "provider_id", providerID, "error", err)
		return err
	}
	g.Log.Info("ChatGPT logged in", "provider_id", providerID)
	return nil
}

// exchange trades the code for tokens and checks whose they are and what they allow.
func (g *ChatGPT) exchange(ctx context.Context, l *login, q url.Values) (dom.AIAccount, error) {
	var a dom.AIAccount
	if reason := q.Get("error"); reason != "" {
		return a, fmt.Errorf("OpenAI refused: %.100s", reason)
	}
	issued := q.Get("client_id")
	switch {
	case l.clientID == "" && (issued == "" || issued == newClient):
		return a, errors.New("OpenAI issued no client id")
	case l.clientID != "" && issued != "" && issued != l.clientID:
		return a, errors.New("OpenAI answered for another login")
	}
	a.ClientID = cmp.Or(l.clientID, issued)

	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	var t tokens
	err := g.tokens(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {a.ClientID}, "code": {q.Get("code")},
		"code_verifier": {l.verifier}, "redirect_uri": {loginReturn}}, &t)
	if err != nil {
		return a, err
	}
	who, err := g.identity(ctx, t.ID, a.ClientID, l.nonce)
	if err != nil {
		return a, err
	}
	if l.subject != "" && who.Subject != l.subject {
		return a, errors.New("this is another ChatGPT account: delete the provider and add it again to change the account")
	}
	if !slices.Contains(strings.Fields(t.Scope), planScope) {
		return a, errors.New("the use of the plan was not allowed: log in again and agree to it")
	}
	a.Subject, a.Email = who.Subject, who.Email
	return a, t.fill(&a)
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
	Expires int    `json:"expires_in"` // seconds
	Scope   string `json:"scope"`
}

// fill puts the tokens into the account.
func (t tokens) fill(a *dom.AIAccount) error {
	if t.Access == "" {
		return errors.New("OpenAI sent no access token")
	}
	a.AccessToken, a.RefreshToken, a.Revoked = t.Access, cmp.Or(t.Refresh, a.RefreshToken), ""
	a.ExpiresAt = time.Now().Add(time.Duration(cmp.Or(t.Expires, 3600)) * time.Second)
	return nil
}

// token returns a login with a working access token. It is refreshed when it is about to expire or is the stale
// one, which the backend has just refused.
func (g *ChatGPT) token(ctx context.Context, providerID int64, stale string) (dom.AIAccount, error) {
	g.refreshing.Lock()
	defer g.refreshing.Unlock()
	for {
		a, err := g.Accounts.Account(ctx, providerID)
		switch {
		case err != nil:
			return dom.AIAccount{}, err
		case a == nil:
			return dom.AIAccount{}, fmt.Errorf("%w: not logged in, connect it in the admin panel", errSubscription)
		case a.Revoked != "":
			return dom.AIAccount{}, fmt.Errorf("%w: the login has expired, connect it again in the admin panel", errSubscription)
		case a.AccessToken != stale && time.Until(a.ExpiresAt) > refreshMargin:
			return *a, nil
		}
		mine, err := g.Accounts.ClaimRefresh(ctx, *a, time.Now().Add(refreshClaim))
		if err != nil {
			return dom.AIAccount{}, err
		}
		if mine {
			return g.refresh(ctx, *a, stale)
		}
		// Another process is refreshing, its token will do. A claim it left behind runs out
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return dom.AIAccount{}, ctx.Err()
		}
	}
}

func (g *ChatGPT) refresh(ctx context.Context, a dom.AIAccount, stale string) (dom.AIAccount, error) {
	// Not cut short with the call: the old refresh token may be used up already and the new one would be lost
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	save := context.WithoutCancel(ctx)
	old := a.RefreshToken
	var t tokens
	err := g.tokens(ctx, url.Values{"grant_type": {"refresh_token"}, "client_id": {a.ClientID}, "refresh_token": {old}}, &t)
	if err == nil {
		err = t.fill(&a)
	}
	if err == nil {
		g.Log.Info("ChatGPT login refreshed", "provider_id", a.ProviderID, "expires", a.ExpiresAt)
		return a, g.Accounts.SaveRefresh(save, a, old)
	}

	var status *statusError
	revoked := errors.As(err, &status) && status.code < 500 && slices.Contains(revokedCodes, status.reason())
	if revoked {
		a.Revoked = status.reason()
	}
	if saveErr := g.Accounts.SaveRefresh(save, a, old); saveErr != nil {
		g.Log.Error("Failed to save the ChatGPT login", "error", saveErr)
	}
	g.Log.Error("ChatGPT login was not refreshed", "provider_id", a.ProviderID, "revoked", revoked, "error", err)
	switch {
	case revoked:
		return a, fmt.Errorf("%w: the login has expired (%s), connect it again in the admin panel", errSubscription, a.Revoked)
	case a.AccessToken != stale && time.Until(a.ExpiresAt) > 0:
		return a, nil // still good for this call, the next one tries again
	}
	return a, fmt.Errorf("refresh the ChatGPT login: %w", err)
}

// Models are the ids the subscription offers, in OpenAI's own order.
func (g *ChatGPT) Models(ctx context.Context, providerID int64) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	res, err := g.call(ctx, providerID, "", func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, g.url("/models"), nil)
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var list struct {
		Models []struct {
			ID         string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range list.Models {
		if m.Visibility == "list" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// call sends a request with the login, once more with a new token when it is refused. Only a 200 is returned.
func (g *ChatGPT) call(ctx context.Context, providerID int64, session string, build func(context.Context) (*http.Request, error)) (*http.Response, error) {
	stale := ""
	for {
		account, err := g.token(ctx, providerID, stale)
		if err != nil {
			return nil, err
		}
		req, err := build(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+account.AccessToken)
		if session != "" { // the documents do not name it, but without it the prompt cache is hardly ever hit
			req.Header.Set("session_id", session)
		}
		res, err := g.client().Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusOK {
			return res, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && stale == "" {
			stale = account.AccessToken
			continue
		}
		failed := &statusError{res.StatusCode, raw}
		if err := refusal(failed.reason()); err != nil {
			return nil, err
		}
		return nil, failed
	}
}

// refusal is what an error code means when asking again does not help, nil for the other codes.
func refusal(code string) error {
	switch code {
	case "subscription_sharing_usage_limit_exceeded":
		return fmt.Errorf("%w: the usage limit is reached, see %s", errSubscription, chatGPTUsage)
	case "subscription_sharing_user_not_eligible", "subscription_sharing_unsupported_capability", "subscription_sharing_route_not_supported",
		"chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context":
		return fmt.Errorf("%w: refused by OpenAI: %s", errSubscription, code)
	}
	return nil
}

type statusError struct {
	code int
	body []byte
}

func (e *statusError) Error() string { return fmt.Sprintf("HTTP error: %d - %.500s", e.code, e.body) }

// reason is the issuer's error code: {"error": "invalid_grant"} or {"error": {"code": "..."}}.
func (e *statusError) reason() string {
	var plain struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(e.body, &plain) == nil {
		return plain.Error
	}
	var nested struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(e.body, &nested)
	return nested.Error.Code
}

// tokens asks the login server for tokens. The answer goes into no error: it may carry them.
func (g *ChatGPT) tokens(ctx context.Context, form url.Values, out *tokens) error {
	form.Set("resource", chatGPTURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.auth("/api/accounts/oauth/token"), strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := g.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return &statusError{res.StatusCode, raw}
	}
	if json.Unmarshal(raw, out) != nil {
		return errors.New("OpenAI sent tokens in an unknown format")
	}
	return nil
}

func (g *ChatGPT) url(path string) string  { return cmp.Or(g.BaseURL, chatGPTURL) + path }
func (g *ChatGPT) auth(path string) string { return cmp.Or(g.AuthURL, chatGPTAuthURL) + path }

func (g *ChatGPT) client() *http.Client { return cmp.Or(g.HTTP, http.DefaultClient) }
