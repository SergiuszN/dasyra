package httpd

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"dasyra/internal/app/llm"
	"dasyra/internal/arch/sqlite"
	"dasyra/internal/dom"
)

// The models page: providers with their keys, which provider and model each role runs on.

type aiView struct {
	page
	Providers []providerRow
	Groups    []roleGroup
	Draft     providerForm // the add form, keeps what was typed when it failed
	Adding    bool         // the add form is open
	Efforts   []option
	Unpriced  int      // models counted as $0
	Known     []string // model ids offered while typing
	// The form shows values that are not saved yet
	RolesDraft bool
	Endpoints  endpointView
}

type roleGroup struct {
	Heading string
	Roles   []roleRow
}

type providerRow struct {
	dom.AIProvider
	Masked, KindLabel string
	Uses              []string // labels of the roles running on it
	Form              providerForm
	Open              bool // its form is open: it was just checked or failed to save
	ChatGPT           *chatGPTView
}

// chatGPTView is the login of a provider that runs on a subscription.
type chatGPTView struct {
	Account *dom.AIAccount // nil when not logged in
	Login   *dom.AILogin   // in progress or failed
}

func (v chatGPTView) Waiting() bool { return v.Login != nil && v.Login.Error == "" }

func (v chatGPTView) Working() bool { return v.Account != nil && v.Account.Revoked == "" }

func (v chatGPTView) State() string {
	switch {
	case v.Working():
		return "connected"
	case v.Account != nil:
		return "login expired"
	}
	return "not connected"
}

// providerForm fills the provider fields, the key is never put back into the page.
type providerForm struct {
	ID                          int64
	Name, Kind, BaseURL, Masked string
	Kinds                       []option
}

func formOf(p dom.AIProvider) providerForm {
	f := providerForm{ID: p.ID, Name: p.Name, Kind: p.Kind, BaseURL: p.BaseURL, Kinds: kinds}
	if p.ID > 0 {
		f.Masked = p.MaskedKey()
	}
	return f
}

type roleRow struct {
	Key, Label, Hint string
	Default          llm.Model
	Set              dom.AIRole
	Routing          routingForm
	NoEffort         bool    // transcription and embeddings have none
	Cost             float64 // of the last 30 days
	ListCost         float64 // the same of the subscription calls, at the API's prices
	Calls            int
}

func (r roleRow) Changed() bool { return !r.Set.Default() }

type option struct{ Value, Label string }

var kinds = []option{{dom.ProviderOpenRouter, "OpenRouter"}, {dom.ProviderOpenAI, "OpenAI-compatible"}, {dom.ProviderAnthropic, "Anthropic"},
	{dom.ProviderChatGPT, "ChatGPT subscription"}}

var efforts = []option{{"none", "none"}, {"low", "low"}, {"medium", "medium"}, {"high", "high"}, {"xhigh", "xhigh"}}

var roleInfo = map[string][2]string{
	llm.RoleDasyra:        {"Chat", "replies to the user"},
	llm.RoleCheckIn:       {"Check-ins", "writing first at the check-in hours"},
	llm.RoleReminder:      {"Reminders", "due events, digests, regular tasks"},
	llm.RoleReflection:    {"Reflection", "nightly memory upkeep"},
	llm.RoleWebSearch:     {"Web search", "puts an answer together from search results"},
	llm.RoleTextReader:    {"Text reader", "reads pages and documents, passes on the answer"},
	llm.RoleTranscription: {"Voice transcription", "voice messages into text"},
	llm.RoleEmbedding:     {"Embeddings", "search by meaning"},
	llm.RoleCheckInGate:   {"Check-in gate", "decides if a check-in is worth it, when turned on"},
	llm.RoleExpert:        {"Expert", "answers when the user asks for the expert"},
	llm.RoleBrowser:       {"Browser", "clicks through a site when one page is not enough"},
	llm.RoleBrowserExpert: {"Browser: careful choice", "the same, for choosing something expensive"},
}

// roleGroups split the roles on the page: Dasyra herself, her helpers on the web, the services behind.
var roleGroups = []struct {
	Heading string
	Roles   []string
}{
	{"Dasyra", []string{llm.RoleDasyra, llm.RoleCheckIn, llm.RoleReminder, llm.RoleReflection}},
	{"Web and research", []string{llm.RoleWebSearch, llm.RoleTextReader, llm.RoleBrowser, llm.RoleBrowserExpert, llm.RoleExpert}},
	{"Services", []string{llm.RoleTranscription, llm.RoleEmbedding, llm.RoleCheckInGate}},
}

// rolePurposes are the purposes in the accounting where they are named differently from the role.
var rolePurposes = map[string]string{llm.RoleDasyra: llm.PurposeChat, llm.RoleCheckIn: llm.PurposeCheckIn, llm.RoleReminder: llm.PurposeReminder}

func purposeOf(role string) string {
	if p, ok := rolePurposes[role]; ok {
		return p
	}
	return role
}

// Notices after a redirect, by the saved query value.
var notices = map[string]string{"provider": "Provider saved.", "deleted": "Provider deleted, its roles and prices were reset.",
	"roles": "Roles saved, they apply from the next call."}

func (a *Admin) aiPage(w http.ResponseWriter, r *http.Request, sess *session) {
	endpoints := a.endpointPrices(r)
	a.showAI(w, r, sess, http.StatusOK, func(v *aiView) {
		v.Notice = notices[r.URL.Query().Get("saved")]
		v.Endpoints = endpoints
	})
}

func (a *Admin) renderAI(w http.ResponseWriter, r *http.Request, sess *session, status int, notice, problem string) {
	a.showAI(w, r, sess, status, func(v *aiView) { v.Notice, v.Error = notice, problem })
}

// renderAIDraft shows the page with the provider's form filled as it was sent.
func (a *Admin) renderAIDraft(w http.ResponseWriter, r *http.Request, sess *session, status int, notice, problem string, draft dom.AIProvider) {
	a.showAI(w, r, sess, status, func(v *aiView) {
		v.Notice, v.Error = notice, problem
		if draft.ID == 0 {
			v.Draft, v.Adding = formOf(draft), true
			return
		}
		for i, p := range v.Providers {
			if p.ID == draft.ID {
				form := formOf(draft)
				form.Masked = p.Masked // the key that is saved, not the one just typed
				v.Providers[i].Form, v.Providers[i].Open = form, true
			}
		}
	})
}

// showAI loads the page, edit sets what the request adds to it.
func (a *Admin) showAI(w http.ResponseWriter, r *http.Request, sess *session, status int, edit func(*aiView)) {
	ctx := r.Context()
	providers, err := a.AI.Providers(ctx)
	if err != nil {
		a.fail(w, err)
		return
	}
	roles, err := a.AI.Roles(ctx)
	if err != nil {
		a.fail(w, err)
		return
	}
	prices, err := a.AI.Prices(ctx)
	if err != nil {
		a.fail(w, err)
		return
	}
	from := periodStart(defaultPeriod)
	purposes, err := a.Report.Grouped(ctx, "purpose", sqlite.Filter{From: from})
	used, err2 := a.Report.Grouped(ctx, "model", sqlite.Filter{})
	if err = firstErr(err, err2); err != nil {
		a.fail(w, err)
		return
	}
	spent := map[string]sqlite.Group{}
	for _, g := range purposes {
		spent[g.Name] = g
	}
	v := aiView{page: page{Title: "Models", Nav: "models", CSRF: sess.csrf}, Known: knownModels(roles, used), Draft: formOf(dom.AIProvider{}), Efforts: efforts}
	for _, p := range providers {
		row := providerRow{AIProvider: p, Masked: p.MaskedKey(), KindLabel: kindLabel(p.Kind), Form: formOf(p)}
		for _, m := range llm.Models {
			if roles[m.Role].ProviderID == p.ID {
				row.Uses = append(row.Uses, roleInfo[m.Role][0])
			}
		}
		if p.Kind == dom.ProviderChatGPT {
			account, err := a.ChatGPT.Account(ctx, p.ID)
			if err != nil {
				a.fail(w, err)
				return
			}
			row.ChatGPT = &chatGPTView{Account: account, Login: a.ChatGPT.Login(p.ID)}
			row.Open = !row.ChatGPT.Working() || row.ChatGPT.Login != nil
		}
		row.Key = "" // never reaches the page
		v.Providers = append(v.Providers, row)
	}
	for _, p := range priceRows(providers, roles, prices) {
		if !p.Saved && !p.Subscription {
			v.Unpriced++
		}
	}
	for _, g := range roleGroups {
		group := roleGroup{Heading: g.Heading}
		for _, key := range g.Roles {
			i := slices.IndexFunc(llm.Models, func(m llm.Model) bool { return m.Role == key })
			info, cost := roleInfo[key], spent[purposeOf(key)]
			group.Roles = append(group.Roles, roleRow{Key: key, Label: info[0], Hint: info[1], Default: llm.Models[i], Set: roles[key], Routing: formOfRouting(roles[key].Routing), Cost: cost.Cost, ListCost: cost.ListCost, Calls: cost.Calls,
				NoEffort: key == llm.RoleTranscription || key == llm.RoleEmbedding || key == llm.RoleCheckInGate})
		}
		v.Groups = append(v.Groups, group)
	}
	edit(&v)
	a.render(w, "ai", status, v)
}

// knownModels are the ids to pick from while typing: the defaults, the ones set and the ones ever used.
func knownModels(roles map[string]dom.AIRole, used []sqlite.Group) []string {
	var ids []string
	for _, m := range llm.Models {
		ids = append(ids, m.ID, roles[m.Role].Model)
	}
	for _, g := range used {
		ids = append(ids, g.Name)
	}
	slices.Sort(ids)
	return slices.DeleteFunc(slices.Compact(ids), func(id string) bool { return id == "" })
}

func (a *Admin) saveProvider(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderAI(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	p, problem := a.providerFromForm(r)
	if problem == "" {
		if err := a.AI.SaveProvider(r.Context(), &p); err != nil {
			a.fail(w, err)
			return
		}
		http.Redirect(w, r, "/panel/ai?saved=provider", http.StatusFound)
		return
	}
	a.renderAIDraft(w, r, sess, http.StatusBadRequest, "", problem, p)
}

// checkProvider calls the provider with what is in the form, saved or not, a blank key meaning the saved one.
func (a *Admin) checkProvider(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderAI(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	p, problem := a.providerFromForm(r)
	if problem != "" {
		a.renderAIDraft(w, r, sess, http.StatusBadRequest, "", problem, p)
		return
	}
	if p.Kind == dom.ProviderChatGPT {
		a.checkChatGPT(w, r, sess, p)
		return
	}
	if err := a.CheckAI(r.Context(), p); err != nil {
		a.renderAIDraft(w, r, sess, http.StatusOK, "", p.Name+": no answer: "+err.Error(), p)
		return
	}
	notice := p.Name + ": key accepted, the provider answers."
	if p.Kind == dom.ProviderOpenAI {
		notice = p.Name + ": answers /models (some APIs list their models without a key too)."
	}
	a.renderAIDraft(w, r, sess, http.StatusOK, notice, "", p)
}

// checkChatGPT asks for the models of the subscription: it shows that the login works and what to type in the roles.
func (a *Admin) checkChatGPT(w http.ResponseWriter, r *http.Request, sess *session, p dom.AIProvider) {
	if p.ID == 0 {
		a.renderAIDraft(w, r, sess, http.StatusOK, "", "Add the provider first, then connect ChatGPT.", p)
		return
	}
	models, err := a.ChatGPT.Models(r.Context(), p.ID)
	if err != nil {
		a.renderAIDraft(w, r, sess, http.StatusOK, "", p.Name+": "+err.Error(), p)
		return
	}
	a.renderAIDraft(w, r, sess, http.StatusOK, p.Name+": the login works. Models: "+strings.Join(models, ", ")+".", "", p)
}

func (a *Admin) startChatGPTLogin(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderAI(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	p, err := a.AI.Provider(r.Context(), id)
	if err != nil {
		a.fail(w, err)
		return
	}
	if p == nil || p.Kind != dom.ProviderChatGPT {
		a.renderAI(w, r, sess, http.StatusBadRequest, "", "This is not a ChatGPT provider.")
		return
	}
	if err := a.ChatGPT.StartLogin(r.Context(), id); err != nil {
		a.renderAI(w, r, sess, http.StatusOK, "", p.Name+": the login did not start: "+err.Error())
		return
	}
	http.Redirect(w, r, "/panel/ai#providers", http.StatusFound)
}

func (a *Admin) finishChatGPTLogin(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderAI(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err := a.ChatGPT.FinishLogin(r.Context(), id, r.PostFormValue("address")); err != nil {
		a.renderAI(w, r, sess, http.StatusOK, "", "ChatGPT is not connected: "+err.Error())
		return
	}
	http.Redirect(w, r, "/panel/ai#providers", http.StatusFound)
}

func (a *Admin) cancelChatGPTLogin(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderAI(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	a.ChatGPT.CancelLogin(id)
	http.Redirect(w, r, "/panel/ai#providers", http.StatusFound)
}

func (a *Admin) deleteProvider(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderAI(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	a.ChatGPT.CancelLogin(id)
	if err := a.AI.DeleteProvider(r.Context(), id); err != nil {
		a.fail(w, err)
		return
	}
	http.Redirect(w, r, "/panel/ai?saved=deleted", http.StatusFound)
}

// providerFromForm reads and checks the provider form, the second value is what is wrong with it.
func (a *Admin) providerFromForm(r *http.Request) (dom.AIProvider, string) {
	p := dom.AIProvider{
		Name:    strings.TrimSpace(r.PostFormValue("name")),
		Kind:    r.PostFormValue("kind"),
		BaseURL: strings.TrimRight(strings.TrimSpace(r.PostFormValue("base_url")), "/"),
		Key:     strings.TrimSpace(r.PostFormValue("key")),
	}
	p.ID, _ = strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if p.ID > 0 {
		saved, err := a.AI.Provider(r.Context(), p.ID)
		if err != nil || saved == nil {
			return p, "This provider no longer exists."
		}
		if p.Key == "" {
			p.Key = saved.Key
		}
	}
	if p.Kind == dom.ProviderChatGPT {
		p.BaseURL, p.Key = "", "" // it logs in instead
	}
	switch {
	case p.Name == "" || len([]rune(p.Name)) > 64:
		return p, "A name is required, up to 64 characters."
	case kindLabel(p.Kind) == "":
		return p, "Unknown provider type."
	case p.Kind == dom.ProviderOpenAI && p.BaseURL == "":
		return p, "An OpenAI-compatible provider needs a base URL, for example https://api.openai.com/v1."
	case p.BaseURL != "" && !webURL(p.BaseURL):
		return p, "The base URL must start with http:// or https://."
	case p.Kind != dom.ProviderOpenAI && p.Kind != dom.ProviderChatGPT && p.Key == "":
		return p, kindLabel(p.Kind) + " needs a key."
	}
	return p, ""
}

func (a *Admin) saveRoles(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderAI(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	ctx := r.Context()
	var roles []dom.AIRole
	wrong := ""
	for _, m := range llm.Models {
		role, problem := a.roleFromForm(ctx, r, m)
		if problem != "" && wrong == "" {
			wrong = roleInfo[m.Role][0] + ": " + problem
		}
		roles = append(roles, role)
	}
	if wrong != "" {
		a.showAI(w, r, sess, http.StatusBadRequest, func(v *aiView) {
			v.Error, v.RolesDraft = wrong, true
			for _, g := range v.Groups {
				for i := range g.Roles {
					for _, role := range roles {
						if role.Role == g.Roles[i].Key {
							g.Roles[i].Set = role
							g.Roles[i].Routing = readRoutingForm(r, role.Role)
						}
					}
				}
			}
		})
		return
	}
	// Checked all first, so a wrong row saves nothing
	for _, role := range roles {
		if err := a.AI.SaveRole(ctx, role); err != nil {
			a.fail(w, err)
			return
		}
	}
	http.Redirect(w, r, "/panel/ai?saved=roles", http.StatusFound)
}

func (a *Admin) roleFromForm(ctx context.Context, r *http.Request, m llm.Model) (dom.AIRole, string) {
	role := dom.AIRole{Role: m.Role, Model: strings.TrimSpace(r.PostFormValue("model_" + m.Role)), Effort: r.PostFormValue("effort_" + m.Role)}
	role.ProviderID, _ = strconv.ParseInt(r.PostFormValue("provider_"+m.Role), 10, 64)
	if len(role.Model) > 128 {
		return role, "the model name is too long."
	}
	if role.Effort != "" && !known(efforts, role.Effort) {
		return role, "unknown effort."
	}
	openRouter := true
	if role.ProviderID > 0 {
		p, err := a.AI.Provider(ctx, role.ProviderID)
		if err != nil || p == nil {
			return role, "this provider no longer exists."
		}
		openRouter = p.Kind == dom.ProviderOpenRouter
		if m.Role == llm.RoleCheckInGate && !openRouter {
			return role, "only OpenRouter serves decision models."
		}
		if p.Kind == dom.ProviderAnthropic && (m.Role == llm.RoleTranscription || m.Role == llm.RoleEmbedding) {
			return role, "Anthropic has no transcription or embedding models."
		}
		if p.Kind == dom.ProviderChatGPT && (m.Role == llm.RoleTranscription || m.Role == llm.RoleEmbedding) {
			return role, "a ChatGPT subscription has no transcription or embedding models."
		}
		// The default ids are OpenRouter's (vendor/model), another API would not know them
		if p.Kind != dom.ProviderOpenRouter && role.Model == "" {
			return role, "set a model for the provider " + p.Name + "."
		}
	}
	if openRouter && m.Role != llm.RoleCheckInGate && m.Role != llm.RoleEmbedding && m.Role != llm.RoleTranscription {
		var problem string
		role.Routing, problem = readRoutingForm(r, m.Role).preferences()
		return role, problem
	}
	return role, ""
}

func kindLabel(kind string) string {
	for _, k := range kinds {
		if k.Value == kind {
			return k.Label
		}
	}
	return ""
}

func known(options []option, value string) bool {
	for _, o := range options {
		if o.Value == value {
			return true
		}
	}
	return false
}

func webURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
