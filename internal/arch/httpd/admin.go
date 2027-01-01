// Package httpd serves the Telegram webhook and the admin panel.
package httpd

import (
	"context"
	"crypto/subtle"
	"embed"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"dasyra/internal/arch/sqlite"
	"dasyra/internal/dom"
)

// UsageReport is the AI cost accounting the panel shows, implemented by sqlite.Report.
type UsageReport interface {
	Totals(ctx context.Context, f sqlite.Filter) (sqlite.Totals, error)
	Grouped(ctx context.Context, by string, f sqlite.Filter) ([]sqlite.Group, error)
	Series(ctx context.Context, by string, f sqlite.Filter, hourly bool) ([]sqlite.Point, error)
	Calls(ctx context.Context, f sqlite.Filter, byCost bool, limit, offset int) ([]sqlite.Call, error)
	Activity(ctx context.Context) (map[int64]sqlite.Activity, error)
	RepliesByUser(ctx context.Context, f sqlite.Filter) (map[int64]int, error)
	FirstAt(ctx context.Context) (time.Time, error)
}

// ChatGPT logs providers in to a ChatGPT subscription, implemented by llmapi.ChatGPT.
type ChatGPT interface {
	Account(ctx context.Context, providerID int64) (*dom.AIAccount, error) // nil when not logged in
	StartLogin(ctx context.Context, providerID int64) error
	FinishLogin(ctx context.Context, providerID int64, address string) error // the address the browser ended up at
	Login(providerID int64) *dom.AILogin                                     // in progress or failed, nil when none
	CancelLogin(providerID int64)
	Models(ctx context.Context, providerID int64) ([]string, error)
}

// Admin is the panel with AI costs and tokens, overall and per user, and the models each role runs on.
// It stays closed while Login or Password is empty.
type Admin struct {
	Report  UsageReport
	Users   dom.Users
	Invites dom.Invites
	BotName func(ctx context.Context) (string, error) // the bot's @name, for invite links
	AI      dom.AISettings
	Plans   dom.CheckInPlans
	// Cookbooks are the recipe servers connected per user, CheckCookbook says whose the token is
	Cookbooks       dom.Cookbooks
	CheckCookbook   func(ctx context.Context, c dom.Cookbook) (string, error)
	CheckAI         func(ctx context.Context, p dom.AIProvider) error // whether the provider answers with its key
	ChatGPT         ChatGPT
	RouterEndpoints func(ctx context.Context, model string) ([]dom.RouterEndpoint, error)
	// SuggestPrices finds models in OpenRouter's catalog, a hint for the prices form
	SuggestPrices   func(ctx context.Context, models []string) (map[string]dom.AIPrice, error)
	Login, Password string
	Log             *slog.Logger

	sessions sessions
	pause    time.Duration // after a failed login
	once     sync.Once
}

//go:embed templates/*.html
var templates embed.FS

var pages = template.Must(template.New("").Funcs(funcs).ParseFS(templates, "templates/*.html"))

const defaultPeriod = "30"

func (a *Admin) Register(mux *http.ServeMux) {
	a.once.Do(func() {
		if a.pause == 0 {
			a.pause = 2 * time.Second
		}
	})
	mux.Handle("GET /panel/static/", static)
	mux.HandleFunc("GET /login", a.loginForm)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /panel", a.guard(a.dashboard))
	mux.HandleFunc("GET /panel/usage.csv", a.guard(a.usageCSV))
	mux.HandleFunc("GET /panel/users", a.guard(a.usersPage))
	mux.HandleFunc("GET /panel/users/{id}", a.guard(a.user))
	mux.HandleFunc("POST /panel/users/{id}/access", a.guard(a.setAccess))
	mux.HandleFunc("POST /panel/invites", a.guard(a.createInvite))
	mux.HandleFunc("POST /panel/invites/revoke", a.guard(a.revokeInvite))
	mux.HandleFunc("POST /panel/users/{id}/cookbook", a.guard(a.saveCookbook))
	mux.HandleFunc("POST /panel/users/{id}/cookbook/check", a.guard(a.checkCookbook))
	mux.HandleFunc("POST /panel/users/{id}/cookbook/delete", a.guard(a.deleteCookbook))
	mux.HandleFunc("GET /panel/ai", a.guard(a.aiPage))
	mux.HandleFunc("POST /panel/ai/providers", a.guard(a.saveProvider))
	mux.HandleFunc("POST /panel/ai/providers/check", a.guard(a.checkProvider))
	mux.HandleFunc("POST /panel/ai/providers/delete", a.guard(a.deleteProvider))
	mux.HandleFunc("POST /panel/ai/providers/login", a.guard(a.startChatGPTLogin))
	mux.HandleFunc("POST /panel/ai/providers/login/finish", a.guard(a.finishChatGPTLogin))
	mux.HandleFunc("POST /panel/ai/providers/login/cancel", a.guard(a.cancelChatGPTLogin))
	mux.HandleFunc("POST /panel/ai/roles", a.guard(a.saveRoles))
	mux.HandleFunc("GET /panel/prices", a.guard(a.pricesPage))
	mux.HandleFunc("POST /panel/prices", a.guard(a.savePrices))
	mux.HandleFunc("POST /panel/prices/suggest", a.guard(a.suggestPrices))
	mux.HandleFunc("POST /panel/prices/add", a.guard(a.addPrice))
	mux.HandleFunc("POST /panel/prices/edit", a.guard(a.editPrice))
	mux.HandleFunc("POST /panel/prices/lookup", a.guard(a.lookUpPrice))
	mux.HandleFunc("POST /panel/prices/delete", a.guard(a.deletePrices))
	mux.HandleFunc("GET /panel/check-ins", a.guard(a.checkInsPage))
	mux.HandleFunc("POST /panel/check-ins", a.guard(a.saveCheckIns))
}

func (a *Admin) configured() bool { return a.Login != "" && a.Password != "" }

func (a *Admin) guard(next func(http.ResponseWriter, *http.Request, *session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := a.sessions.get(w, r)
		if sess.login == "" || !a.configured() {
			to := "/login"
			if r.Method == http.MethodGet && r.URL.Path != "/panel" {
				to += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		next(w, r, sess)
	}
}

func (a *Admin) loginForm(w http.ResponseWriter, r *http.Request) {
	sess := a.sessions.get(w, r)
	if sess.login != "" && a.configured() {
		http.Redirect(w, r, "/panel", http.StatusFound)
		return
	}
	a.render(w, "login", http.StatusOK, loginView{CSRF: sess.csrf, Next: panelPath(r.URL.Query().Get("next")), Configured: a.configured()})
}

func (a *Admin) login(w http.ResponseWriter, r *http.Request) {
	sess := a.sessions.get(w, r)
	if msg := a.check(sess, r.PostFormValue("login"), r.PostFormValue("password"), r.PostFormValue("csrf")); msg != "" {
		a.render(w, "login", http.StatusUnauthorized, loginView{CSRF: sess.csrf, Next: panelPath(r.PostFormValue("next")), Configured: a.configured(), Error: msg})
		return
	}
	a.sessions.login(w, r, sess, a.Login)
	http.Redirect(w, r, panelPath(r.PostFormValue("next")), http.StatusFound)
}

// panelPath lets the login lead only to a page of the panel.
func panelPath(next string) string {
	if u, err := url.Parse(next); err == nil && u.Host == "" && u.Scheme == "" && strings.HasPrefix(u.Path, "/panel/") && path.Clean(u.Path) == u.Path {
		return u.RequestURI()
	}
	return "/panel"
}

// check returns why the login failed, "" when it succeeded.
func (a *Admin) check(sess *session, login, password, csrf string) string {
	if !a.configured() {
		return "Login is closed: ADMIN_LOGIN and ADMIN_PASSWORD are not set."
	}
	if !sess.validCSRF(csrf) {
		return "The form has expired, please try again."
	}
	// Both compared every time, so the answer time does not tell which one was wrong
	loginOK := subtle.ConstantTimeCompare([]byte(a.Login), []byte(login))
	passwordOK := subtle.ConstantTimeCompare([]byte(a.Password), []byte(password))
	if loginOK&passwordOK != 1 {
		time.Sleep(a.pause)
		return "Wrong login or password."
	}
	return ""
}

func (a *Admin) logout(w http.ResponseWriter, r *http.Request) {
	if sess := a.sessions.get(w, r); sess.validCSRF(r.PostFormValue("csrf")) {
		a.sessions.logout(sess)
	}
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (a *Admin) render(w http.ResponseWriter, name string, status int, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := pages.ExecuteTemplate(w, name, data); err != nil {
		a.Log.Error("Admin template failed", "page", name, "error", err)
	}
}

func (a *Admin) fail(w http.ResponseWriter, err error) {
	a.Log.Error("Admin panel failed", "error", err)
	http.Error(w, "Internal error", http.StatusInternalServerError)
}

// periodStart is the first midnight of the period, nil for all time.
func periodStart(period string) *time.Time {
	n, err := strconv.Atoi(period)
	if err != nil {
		return nil
	}
	from := midnight(time.Now()).AddDate(0, 0, -(n - 1))
	return &from
}

func midnight(t time.Time) time.Time {
	t = t.In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
