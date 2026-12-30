package llmapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dasyra/internal/dom"
)

// A ChatGPT subscription instead of an API key: the login with a device code, its tokens, the models and limits.
// The backend is the one the Codex CLI talks to, logged in with that CLI's OAuth client. It is undocumented, so
// this does what the CLI does (github.com/openai/codex).

const (
	chatGPTURL     = "https://chatgpt.com/backend-api/codex"
	chatGPTAuthURL = "https://auth.openai.com"
	codexClientID  = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexVersion   = "0.167.0" // models that need a newer CLI are left out of the list

	loginTimeout   = 15 * time.Minute // how long a device code is valid
	refreshMargin  = 5 * time.Minute
	refreshTimeout = 30 * time.Second
	refreshClaim   = 45 * time.Second // longer than the refresh itself
)

// errSubscription is a trouble with the subscription that asking again does not mend: no login or a used-up limit.
var errSubscription = errors.New("ChatGPT subscription")

// Refresh errors after which only a new login helps. The others, invalid_client too, may pass
var revokedCodes = []string{"invalid_grant", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated"}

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
	deviceID string
	interval time.Duration
	cancel   context.CancelFunc
}

// Account is the login of the provider, nil when there is none.
func (g *ChatGPT) Account(ctx context.Context, providerID int64) (*dom.AIAccount, error) {
	return g.Accounts.Account(ctx, providerID)
}

// Login is the login in progress or the failed one, nil when there is none.
func (g *ChatGPT) Login(providerID int64) *dom.AILogin {
	g.mu.Lock()
	defer g.mu.Unlock()
	if l := g.logins[providerID]; l != nil {
		state := l.AILogin
		return &state
	}
	return nil
}

// StartLogin asks for a device code and waits for the user in the background. A login still waiting is kept.
func (g *ChatGPT) StartLogin(ctx context.Context, providerID int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if l := g.logins[providerID]; l != nil && l.Error == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	var code struct {
		DeviceID string          `json:"device_auth_id"`
		UserCode string          `json:"user_code"`
		Interval json.RawMessage `json:"interval"` // seconds, a number or a string
	}
	if err := g.authJSON(ctx, "/api/accounts/deviceauth/usercode", map[string]string{"client_id": codexClientID}, &code); err != nil {
		return err
	}
	if code.UserCode == "" || code.DeviceID == "" {
		return errors.New("OpenAI sent no login code")
	}
	seconds, err := strconv.ParseFloat(strings.Trim(string(code.Interval), `" `), 64)
	if err != nil || seconds <= 0 {
		seconds = 5
	}
	until := time.Now().Add(loginTimeout)
	waiting, stop := context.WithDeadline(context.Background(), until)
	l := &login{AILogin: dom.AILogin{URL: g.auth("/codex/device"), Code: code.UserCode, Until: until},
		deviceID: code.DeviceID, interval: time.Duration(seconds * float64(time.Second)), cancel: stop}
	if g.logins == nil {
		g.logins = map[int64]*login{}
	}
	g.logins[providerID] = l
	go g.wait(waiting, providerID, l)
	return nil
}

// CancelLogin forgets the login in progress, the saved one stays.
func (g *ChatGPT) CancelLogin(providerID int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if l := g.logins[providerID]; l != nil {
		l.cancel()
		delete(g.logins, providerID)
	}
}

func (g *ChatGPT) wait(ctx context.Context, providerID int64, l *login) {
	defer l.cancel()
	account, err := g.finishLogin(ctx, l)

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.logins[providerID] != l {
		return // cancelled
	}
	if err == nil {
		account.ProviderID = providerID
		err = g.Accounts.SaveLogin(context.WithoutCancel(ctx), account)
	}
	if err != nil {
		g.Log.Error("ChatGPT login failed", "provider_id", providerID, "error", err)
		l.Error = err.Error()
		if ctx.Err() != nil {
			l.Error = "the code was not entered in time"
		}
		return
	}
	delete(g.logins, providerID)
	g.Log.Info("ChatGPT logged in", "provider_id", providerID, "plan", account.Plan)
}

// finishLogin polls until the user has entered the code, then trades the grant for tokens.
func (g *ChatGPT) finishLogin(ctx context.Context, l *login) (dom.AIAccount, error) {
	var grant struct {
		Code     string `json:"authorization_code"`
		Verifier string `json:"code_verifier"`
	}
	for grant.Code == "" {
		select {
		case <-time.After(l.interval):
		case <-ctx.Done():
			return dom.AIAccount{}, ctx.Err()
		}
		err := g.authJSON(ctx, "/api/accounts/deviceauth/token", map[string]string{"device_auth_id": l.deviceID, "user_code": l.Code}, &grant)
		var status *statusError
		switch {
		case err == nil && grant.Code == "":
			return dom.AIAccount{}, errors.New("OpenAI accepted the code but sent no grant")
		case errors.As(err, &status) && status.code < 500 && !slices.Contains([]int{http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests}, status.code):
			return dom.AIAccount{}, err // 403 and 404 mean "not yet"
		}
	}

	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {codexClientID}, "code": {grant.Code},
		"code_verifier": {grant.Verifier}, "redirect_uri": {g.auth("/deviceauth/callback")}}
	var t tokens
	if err := g.send(ctx, "/oauth/token", "application/x-www-form-urlencoded", []byte(form.Encode()), &t); err != nil {
		return dom.AIAccount{}, err
	}
	var a dom.AIAccount
	err := t.fill(&a)
	return a, err
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
}

// fill puts the tokens into the account, what a refresh does not send stays as it was.
func (t tokens) fill(a *dom.AIAccount) error {
	if t.Access == "" {
		return errors.New("OpenAI sent no access token")
	}
	a.AccessToken, a.RefreshToken, a.Revoked = t.Access, cmp.Or(t.Refresh, a.RefreshToken), ""
	a.ExpiresAt = time.Now().Add(time.Hour)
	if exp := claimsOf(t.Access).Expires; exp > 0 {
		a.ExpiresAt = time.Unix(exp, 0)
	}
	who := claimsOf(t.ID)
	a.AccountID, a.Plan, a.Email = cmp.Or(who.Auth.AccountID, a.AccountID), cmp.Or(who.Auth.Plan, a.Plan), cmp.Or(who.Email, a.Email)
	return nil
}

type claims struct {
	Expires int64  `json:"exp"`
	Email   string `json:"email"`
	Auth    struct {
		AccountID string `json:"chatgpt_account_id"`
		Plan      string `json:"chatgpt_plan_type"`
	} `json:"https://api.openai.com/auth"`
}

// claimsOf reads a JWT without checking it: it came straight from the issuer.
func claimsOf(token string) claims {
	var c claims
	if parts := strings.Split(token, "."); len(parts) == 3 {
		if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err == nil {
			_ = json.Unmarshal(raw, &c)
		}
	}
	return c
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
	err := g.authJSON(ctx, "/oauth/token", map[string]string{"grant_type": "refresh_token", "client_id": codexClientID, "refresh_token": old}, &t)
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

// Models are the ids the subscription offers, in the order the Codex CLI shows them.
func (g *ChatGPT) Models(ctx context.Context, providerID int64) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	res, err := g.call(ctx, providerID, "", func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, g.url("/models?client_version="+codexVersion), nil)
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	type model struct {
		ID         string `json:"slug"`
		Visibility string `json:"visibility"`
		Priority   int    `json:"priority"`
	}
	var list struct {
		Models []model `json:"models"`
	}
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		return nil, err
	}
	slices.SortStableFunc(list.Models, func(a, b model) int { return cmp.Compare(a.Priority, b.Priority) })
	var ids []string
	for _, m := range list.Models {
		if m.Visibility == "" || m.Visibility == "list" {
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
		req.Header.Set("ChatGPT-Account-Id", account.AccountID)
		req.Header.Set("originator", "codex_cli_rs")
		if session != "" {
			req.Header.Set("session_id", session)
		}
		res, err := g.client().Do(req)
		if err != nil {
			return nil, err
		}
		limits := limitsOf(res.Header)
		if len(limits) > 0 {
			if err := g.Accounts.SaveLimits(context.WithoutCancel(ctx), providerID, limits); err != nil {
				g.Log.Error("Failed to save the ChatGPT limits", "error", err)
			}
		}
		if res.StatusCode == http.StatusOK {
			return res, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		switch {
		case res.StatusCode == http.StatusUnauthorized && stale == "":
			stale = account.AccessToken
		case strings.Contains(string(raw), usageLimitCode):
			return nil, limitReached(limits)
		default:
			return nil, &statusError{res.StatusCode, raw}
		}
	}
}

const usageLimitCode = "usage_limit_reached"

func limitReached(limits []dom.AILimit) error {
	for _, l := range limits {
		if l.UsedPercent >= 100 && !l.ResetsAt.IsZero() {
			return fmt.Errorf("%w: the usage limit is reached, it resets at %s", errSubscription, l.ResetsAt.Format("2006-01-02 15:04"))
		}
	}
	return fmt.Errorf("%w: the usage limit is reached", errSubscription)
}

// limitsOf reads the usage windows, which come in the headers of every answer.
func limitsOf(h http.Header) []dom.AILimit {
	var out []dom.AILimit
	for _, window := range []string{"primary", "secondary"} {
		number := func(name string) float64 {
			v, _ := strconv.ParseFloat(h.Get("x-codex-"+window+"-"+name), 64)
			return v
		}
		if h.Get("x-codex-"+window+"-used-percent") == "" {
			continue
		}
		l := dom.AILimit{Minutes: int(number("window-minutes")), UsedPercent: number("used-percent")}
		if at := number("reset-at"); at > 0 {
			l.ResetsAt = time.Unix(int64(at), 0)
		} else if after := number("reset-after-seconds"); after > 0 {
			l.ResetsAt = time.Now().Add(time.Duration(after) * time.Second)
		}
		out = append(out, l)
	}
	return out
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

func (g *ChatGPT) authJSON(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return g.send(ctx, path, "application/json", body, out)
}

// send posts to the login server.
func (g *ChatGPT) send(ctx context.Context, path, contentType string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.auth(path), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	res, err := g.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return &statusError{res.StatusCode, raw}
	}
	return json.Unmarshal(raw, out)
}

func (g *ChatGPT) url(path string) string  { return cmp.Or(g.BaseURL, chatGPTURL) + path }
func (g *ChatGPT) auth(path string) string { return cmp.Or(g.AuthURL, chatGPTAuthURL) + path }

func (g *ChatGPT) client() *http.Client { return cmp.Or(g.HTTP, http.DefaultClient) }
