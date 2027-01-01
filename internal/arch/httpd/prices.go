package httpd

import (
	"cmp"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"dasyra/internal/app/llm"
	"dasyra/internal/arch/sqlite"
	"dasyra/internal/dom"
)

// The prices page: what models cost at providers that report no cost, a subscription included. Models roles run on that have no price yet
// come first, all together in one form; the saved prices are a list to search, edit and delete from.

const pricesPerPage = 20

type pricesView struct {
	page
	Missing   []priceRow // models a role runs on without a price
	Draft     bool       // the missing rows hold values that are not saved yet
	Add       priceRow
	Rows      []priceRow // the page of the list
	Filter    priceFilter
	Total     int // saved prices
	Found     int // of them through the filter
	Pages     []pageLink
	From, To  int
	Providers []dom.AIProvider // that need prices
	Known     []string         // model ids offered while typing
}

type pageLink struct {
	Number int
	Query  template.URL // encoded already
	On     bool
}

// priceRow is one model of a provider that reports no cost.
type priceRow struct {
	ProviderID                                      int64
	Provider, Model                                 string
	Uses                                            []string // labels of the roles running on it
	Audio                                           bool     // transcription, priced per minute
	Saved                                           bool
	Subscription                                    bool // nothing is paid by it, it shows what the calls would cost
	Input, CacheRead, CacheWrite, Output, PerMinute string

	Open          bool // its form is open
	Notice, Error string
}

// Key names the row in forms.
func (row priceRow) Key() string { return strconv.FormatInt(row.ProviderID, 10) + "|" + row.Model }

func (row *priceRow) fill(p dom.AIPrice) {
	f := func(v float64) string { return strconv.FormatFloat(math.Round(v*1e6)/1e6, 'f', -1, 64) }
	row.Input, row.CacheRead, row.CacheWrite, row.Output, row.PerMinute = f(p.Input), f(p.CacheRead), f(p.CacheWrite), f(p.Output), f(p.PerMinute)
}

// fillFound takes a price from the catalog. A cache price it does not list stays empty: the same as the input.
func (row *priceRow) fillFound(p dom.AIPrice) {
	row.fill(p)
	row.PerMinute = ""
	if p.CacheRead == 0 && p.Input > 0 {
		row.CacheRead = ""
	}
	if p.CacheWrite == 0 && p.Input > 0 {
		row.CacheWrite = ""
	}
}

// typed puts the i-th row of a form into the row as it was typed.
func (row *priceRow) typed(r *http.Request, i int) {
	v := func(name string) string { return r.PostFormValue(field(name, i)) }
	row.Input, row.CacheRead, row.CacheWrite, row.Output, row.PerMinute = v("input"), v("cache_read"), v("cache_write"), v("output"), v("per_minute")
}

// priceRows lists the models roles run on at such providers, then the other saved prices.
func priceRows(providers []dom.AIProvider, roles map[string]dom.AIRole, prices []dom.AIPrice) []priceRow {
	var rows []priceRow
	at := map[string]int{}
	add := func(providerID int64, model string) *priceRow {
		i := slices.IndexFunc(providers, func(p dom.AIProvider) bool { return p.ID == providerID })
		if i < 0 {
			return nil
		}
		row := priceRow{ProviderID: providerID, Provider: providers[i].Name, Model: model, Subscription: providers[i].Kind == dom.ProviderChatGPT}
		if _, seen := at[row.Key()]; !seen {
			at[row.Key()] = len(rows)
			rows = append(rows, row)
		}
		return &rows[at[row.Key()]]
	}
	for _, m := range llm.Models {
		role := roles[m.Role]
		if role.Model == "" || !slices.ContainsFunc(providers, func(p dom.AIProvider) bool { return p.ID == role.ProviderID && needsPrices(p) }) {
			continue
		}
		row := add(role.ProviderID, role.Model)
		row.Uses = append(row.Uses, roleInfo[m.Role][0])
		row.Audio = row.Audio || m.Role == llm.RoleTranscription
	}
	for _, p := range prices {
		if row := add(p.ProviderID, p.Model); row != nil {
			row.Saved, row.Audio = true, row.Audio || p.PerMinute > 0
			row.fill(p)
		}
	}
	return rows
}

func needsPrices(p dom.AIProvider) bool { return p.Kind != dom.ProviderOpenRouter }

// priceFilter is what the list is narrowed to. It travels in the address, and in the forms as "back", so saving
// a price returns to the same place in the list.
type priceFilter struct {
	Search   string
	Provider int64
	Use      string // "used", "unused" or "" for all
	Page     int
}

func filterFrom(q url.Values) priceFilter {
	f := priceFilter{Search: strings.TrimSpace(q.Get("q")), Use: q.Get("use")}
	f.Provider, _ = strconv.ParseInt(q.Get("provider"), 10, 64)
	f.Page, _ = strconv.Atoi(q.Get("page"))
	f.Page = max(f.Page, 1)
	if f.Use != "used" && f.Use != "unused" {
		f.Use = ""
	}
	return f
}

func (f priceFilter) On() bool { return f.Search != "" || f.Provider != 0 || f.Use != "" }

func (f priceFilter) Query() string {
	q := url.Values{}
	if f.Search != "" {
		q.Set("q", f.Search)
	}
	if f.Provider != 0 {
		q.Set("provider", strconv.FormatInt(f.Provider, 10))
	}
	if f.Use != "" {
		q.Set("use", f.Use)
	}
	if f.Page > 1 {
		q.Set("page", strconv.Itoa(f.Page))
	}
	return q.Encode()
}

func (f priceFilter) match(row priceRow) bool {
	if f.Provider != 0 && row.ProviderID != f.Provider {
		return false
	}
	if f.Use != "" && (f.Use == "used") != (len(row.Uses) > 0) {
		return false
	}
	text := strings.ToLower(row.Model + " " + row.Provider)
	for _, word := range strings.Fields(strings.ToLower(f.Search)) {
		if !strings.Contains(text, word) {
			return false
		}
	}
	return true
}

// requestFilter reads the filter from the address, or from where a form was sent.
func requestFilter(r *http.Request) priceFilter {
	if r.Method == http.MethodPost {
		q, _ := url.ParseQuery(r.PostFormValue("back"))
		return filterFrom(q)
	}
	return filterFrom(r.URL.Query())
}

var pricesNotices = map[string]string{"prices": "Prices saved, they count from the next call.", "added": "Price added, it counts from the next call.",
	"deleted": "Deleted. Costs already counted stay as they are."}

func (a *Admin) pricesPage(w http.ResponseWriter, r *http.Request, sess *session) {
	a.showPrices(w, r, sess, http.StatusOK, func(v *pricesView) { v.Notice = pricesNotices[r.URL.Query().Get("saved")] })
}

func (a *Admin) pricesError(w http.ResponseWriter, r *http.Request, sess *session, status int, problem string) {
	a.showPrices(w, r, sess, status, func(v *pricesView) { v.Error = problem })
}

func (a *Admin) backToPrices(w http.ResponseWriter, r *http.Request, saved string) {
	q, _ := url.ParseQuery(requestFilter(r).Query())
	q.Set("saved", saved)
	http.Redirect(w, r, "/panel/prices?"+q.Encode(), http.StatusFound)
}

// showPrices loads the page, edit sets what the request adds to it.
func (a *Admin) showPrices(w http.ResponseWriter, r *http.Request, sess *session, status int, edit func(*pricesView)) {
	ctx := r.Context()
	providers, e0 := a.AI.Providers(ctx)
	roles, e1 := a.AI.Roles(ctx)
	prices, e2 := a.AI.Prices(ctx)
	used, e3 := a.Report.Grouped(ctx, "model", sqlite.Filter{})
	if err := firstErr(e0, e1, e2, e3); err != nil {
		a.fail(w, err)
		return
	}
	v := pricesView{page: page{Title: "Prices", Nav: "prices", CSRF: sess.csrf}, Filter: requestFilter(r), Known: knownModels(roles, used)}
	for _, p := range providers {
		if needsPrices(p) {
			v.Providers = append(v.Providers, p)
		}
	}
	for _, row := range priceRows(providers, roles, prices) {
		switch {
		case !row.Saved:
			v.Missing = append(v.Missing, row)
		case v.Filter.match(row):
			v.Rows = append(v.Rows, row)
			v.Total++
		default:
			v.Total++
		}
	}
	slices.SortStableFunc(v.Rows, func(a, b priceRow) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Model), strings.ToLower(b.Model)), cmp.Compare(a.Provider, b.Provider))
	})
	v.paginate()
	edit(&v)
	a.render(w, "prices", status, v)
}

func (v *pricesView) paginate() {
	v.Found = len(v.Rows)
	last := max(1, (v.Found+pricesPerPage-1)/pricesPerPage)
	v.Filter.Page = min(v.Filter.Page, last) // the last page may have just been emptied
	from := (v.Filter.Page - 1) * pricesPerPage
	to := min(from+pricesPerPage, v.Found)
	v.Rows, v.From, v.To = v.Rows[from:to], from+1, to
	if last == 1 {
		return
	}
	for n := 1; n <= last; n++ {
		f := v.Filter
		f.Page = n
		v.Pages = append(v.Pages, pageLink{n, template.URL(f.Query()), n == v.Filter.Page})
	}
}

// addPrice saves a price for a model typed in by hand.
func (a *Admin) addPrice(w http.ResponseWriter, r *http.Request, sess *session) {
	a.onePrice(w, r, sess, func(p dom.AIPrice) string {
		if saved, err := a.AI.Price(r.Context(), p.ProviderID, p.Model); err == nil && saved != nil {
			return "This model already has a price, edit it in the list."
		}
		return ""
	}, "added")
}

func (a *Admin) editPrice(w http.ResponseWriter, r *http.Request, sess *session) {
	a.onePrice(w, r, sess, func(dom.AIPrice) string { return "" }, "prices")
}

// onePrice saves the single row of the add or edit form, refuse says why it can't be.
func (a *Admin) onePrice(w http.ResponseWriter, r *http.Request, sess *session, refuse func(dom.AIPrice) string, saved string) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.pricesError(w, r, sess, http.StatusForbidden, "The form has expired, please try again.")
		return
	}
	p, empty, problem := a.priceFromForm(r, 0)
	if problem == "" && empty {
		problem = "Enter the price, 0 when the model is free."
	}
	if problem == "" {
		problem = refuse(p)
	}
	if problem != "" {
		a.showPriceForm(w, r, sess, http.StatusBadRequest, func(row *priceRow) { row.Error = problem })
		return
	}
	if err := a.AI.SavePrice(r.Context(), p); err != nil {
		a.fail(w, err)
		return
	}
	a.backToPrices(w, r, saved)
}

// lookUpPrice fills the add or edit form from OpenRouter's catalog, without saving it.
func (a *Admin) lookUpPrice(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.pricesError(w, r, sess, http.StatusForbidden, "The form has expired, please try again.")
		return
	}
	a.showPriceForm(w, r, sess, http.StatusOK, func(row *priceRow) {
		if row.Model == "" {
			row.Error = "Enter the model first."
			return
		}
		found, err := a.SuggestPrices(r.Context(), []string{row.Model})
		p, ok := found[row.Model]
		switch {
		case err != nil:
			row.Error = "The OpenRouter catalog did not answer: " + err.Error()
		case !ok:
			row.Error = "OpenRouter has no model with this name, enter the price by hand."
		default:
			row.fillFound(p)
			row.Notice = "OpenRouter's price is filled in. The provider's own may differ: check it and save."
		}
	})
}

// showPriceForm shows the page with the form that was sent open and filled as it was, edit changes it.
func (a *Admin) showPriceForm(w http.ResponseWriter, r *http.Request, sess *session, status int, edit func(*priceRow)) {
	a.showPrices(w, r, sess, status, func(v *pricesView) {
		sent := priceRow{Model: strings.TrimSpace(r.PostFormValue(field("model", 0))), Audio: r.PostFormValue(field("unit", 0)) == "minute"}
		sent.ProviderID, _ = strconv.ParseInt(r.PostFormValue(field("provider", 0)), 10, 64)
		row := &v.Add
		if r.PostFormValue("form") == "edit" {
			i := slices.IndexFunc(v.Rows, func(p priceRow) bool { return p.Key() == sent.Key() })
			if i < 0 {
				v.Error = "This price no longer exists."
				return
			}
			row = &v.Rows[i]
		} else {
			*row = sent
		}
		row.typed(r, 0)
		row.Open = true
		edit(row)
	})
}

// savePrices stores the prices of the models that had none, rows left empty stay without one.
func (a *Admin) savePrices(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.pricesError(w, r, sess, http.StatusForbidden, "The form has expired, please try again.")
		return
	}
	var save []dom.AIPrice
	for i := 0; r.PostFormValue(field("model", i)) != ""; i++ {
		p, empty, problem := a.priceFromForm(r, i)
		if problem != "" {
			a.showPrices(w, r, sess, http.StatusBadRequest, func(v *pricesView) {
				v.Error, v.Draft = p.Model+": "+problem, true
				v.keepTyped(r)
			})
			return
		}
		if !empty {
			save = append(save, p)
		}
	}
	// Checked all first, so a wrong row saves nothing
	for _, p := range save {
		if err := a.AI.SavePrice(r.Context(), p); err != nil {
			a.fail(w, err)
			return
		}
	}
	a.backToPrices(w, r, "prices")
}

// keepTyped puts a form of missing prices back into its rows.
func (v *pricesView) keepTyped(r *http.Request) {
	for i := 0; r.PostFormValue(field("model", i)) != ""; i++ {
		for j := range v.Missing {
			if v.Missing[j].Key() == r.PostFormValue(field("provider", i))+"|"+r.PostFormValue(field("model", i)) {
				v.Missing[j].typed(r, i)
			}
		}
	}
}

// suggestPrices fills the empty rows of missing prices from OpenRouter's catalog, without saving them.
func (a *Admin) suggestPrices(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.pricesError(w, r, sess, http.StatusForbidden, "The form has expired, please try again.")
		return
	}
	a.showPrices(w, r, sess, http.StatusOK, func(v *pricesView) {
		v.keepTyped(r)
		var models []string
		for _, row := range v.Missing {
			if !row.Audio && row.Input == "" && row.Output == "" {
				models = append(models, row.Model)
			}
		}
		v.Draft = true
		if len(models) == 0 {
			v.Notice = "Nothing to look up: OpenRouter doesn't sell transcription, enter its price by hand."
			return
		}
		found, err := a.SuggestPrices(r.Context(), models)
		if err != nil {
			v.Error = "The OpenRouter catalog did not answer: " + err.Error()
			return
		}
		for i, row := range v.Missing {
			if p, ok := found[row.Model]; ok && slices.Contains(models, row.Model) {
				v.Missing[i].fillFound(p)
			}
		}
		v.Notice = "Found in the OpenRouter catalog: " + strconv.Itoa(len(found)) + " of " + strconv.Itoa(len(models)) +
			". These are OpenRouter prices, the provider's own may differ: check them and save."
	})
}

// deletePrices removes one price from its form, or every one ticked in the list.
func (a *Admin) deletePrices(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.pricesError(w, r, sess, http.StatusForbidden, "The form has expired, please try again.")
		return
	}
	keys := r.PostForm["price"]
	if len(keys) == 0 {
		a.pricesError(w, r, sess, http.StatusBadRequest, "Tick the prices to delete first.")
		return
	}
	for _, key := range keys {
		provider, model, _ := strings.Cut(key, "|")
		id, _ := strconv.ParseInt(provider, 10, 64)
		if err := a.AI.DeletePrice(r.Context(), id, model); err != nil {
			a.fail(w, err)
			return
		}
	}
	a.backToPrices(w, r, "deleted")
}

// priceFromForm reads the i-th row of a form: empty when no price was entered, problem is what is wrong with it.
func (a *Admin) priceFromForm(r *http.Request, i int) (p dom.AIPrice, empty bool, problem string) {
	value := func(name string) string {
		return strings.ReplaceAll(strings.TrimSpace(r.PostFormValue(field(name, i))), ",", ".")
	}
	p.Model = strings.TrimSpace(r.PostFormValue(field("model", i)))
	p.ProviderID, _ = strconv.ParseInt(value("provider"), 10, 64)
	if p.Model == "" || len(p.Model) > 128 {
		return p, false, "a model name is required, up to 128 characters."
	}
	if provider, err := a.AI.Provider(r.Context(), p.ProviderID); err != nil || provider == nil {
		return p, false, "choose a provider, this one no longer exists."
	}
	fields := []struct {
		name string
		to   *float64
	}{{"input", &p.Input}, {"cache_read", &p.CacheRead}, {"cache_write", &p.CacheWrite}, {"output", &p.Output}}
	if value("unit") == "minute" {
		fields = fields[:0]
		fields = append(fields, struct {
			name string
			to   *float64
		}{"per_minute", &p.PerMinute})
	}
	empty = true
	for _, f := range fields {
		raw := value(f.name)
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || !(v >= 0 && v <= 10000) {
			return p, false, "a price must be a number from 0 to 10 000, in US dollars."
		}
		*f.to, empty = v, false
	}
	if empty || value("unit") == "minute" {
		return p, empty, ""
	}
	// A forgotten price would quietly count as free
	if value("input") == "" || value("output") == "" {
		return p, false, "both the input and the output price are needed, 0 when there is none."
	}
	if value("cache_read") == "" {
		p.CacheRead = p.Input
	}
	if value("cache_write") == "" {
		p.CacheWrite = p.Input
	}
	return p, false, ""
}

func field(name string, i int) string { return "price_" + strconv.Itoa(i) + "_" + name }
