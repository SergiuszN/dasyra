package httpd

import (
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"dasyra/internal/arch/sqlite"
	"dasyra/internal/dom"
)

// The statistics of the overview and the user page: AI calls over a period, narrowed to a person, a purpose or a
// model, split on the chart by one of them. Everything chosen lives in the address, so any view can be linked to.

const callsPerPage = 20

var periods = []option{{"1", "Today"}, {"7", "7 days"}, {"30", "30 days"}, {"month", "This month"}, {"all", "All time"}}

var metrics = []option{{"cost", "Spend"}, {"list", "Subscription"}, {"calls", "Calls"}, {"tokens", "Tokens"}}

// inMoney tells the metrics in dollars: the real spend and what subscription calls would cost at the API's prices.
func inMoney(metric string) bool { return metric == "cost" || metric == "list" }

// worth is the money of a group to rank and compare by: the spend, unless the subscription is looked at.
func worth(metric string, t sqlite.Totals) float64 {
	if metric == "list" {
		return t.ListCost
	}
	return t.Cost
}

// grouped is Report.Grouped with the biggest by the metric first.
func (a *Admin) grouped(ctx context.Context, metric, by string, f sqlite.Filter) ([]sqlite.Group, error) {
	groups, err := a.Report.Grouped(ctx, by, f)
	if metric == "list" {
		slices.SortStableFunc(groups, func(a, b sqlite.Group) int { return cmp.Compare(b.ListCost, a.ListCost) })
	}
	return groups, err
}

var splits = []option{{"purpose", "By purpose"}, {"model", "By model"}, {"user", "By person"}, {"none", "Not split"}}

// statsQuery is what is shown. The zero values of the choices are never stored: queryOf fills in the defaults.
type statsQuery struct {
	Path           string
	Period         string
	From, To       string // dates, set instead of the period
	User           string // id, "0" for calls on nobody's behalf, "" for everyone
	Purpose, Model string
	Metric, By     string
	Sort           string // of the calls: "" the latest first, "cost" the most expensive
	Page           int
}

func queryOf(path string, q url.Values) statsQuery {
	s := statsQuery{Path: path, Period: q.Get("period"), Purpose: q.Get("purpose"), Model: q.Get("model"), Metric: q.Get("metric"), By: q.Get("by")}
	if !known(periods, s.Period) {
		s.Period = defaultPeriod
	}
	if !known(metrics, s.Metric) {
		s.Metric = metrics[0].Value
	}
	if !known(splits, s.By) {
		s.By = splits[0].Value
	}
	from, okFrom := dateOf(q.Get("from"))
	to, okTo := dateOf(q.Get("to"))
	if okFrom || okTo {
		today := midnight(time.Now())
		if !okTo || to.After(today) {
			to = today
		}
		if !okFrom {
			from = to
		}
		if from.After(to) {
			from, to = to, from
		}
		s.Period, s.From, s.To = "", from.Format(time.DateOnly), to.Format(time.DateOnly)
	}
	if _, err := strconv.ParseInt(q.Get("user"), 10, 64); err == nil {
		s.User = q.Get("user")
	}
	if q.Get("sort") == "cost" {
		s.Sort = "cost"
	}
	s.Page, _ = strconv.Atoi(q.Get("page"))
	s.Page = max(s.Page, 1)
	return s
}

func dateOf(s string) (time.Time, bool) {
	t, err := time.ParseInLocation(time.DateOnly, s, time.Local)
	return t, err == nil
}

func (s statsQuery) values() url.Values {
	q := url.Values{}
	set := func(name, value, standard string) {
		if value != standard {
			q.Set(name, value)
		}
	}
	if s.From != "" {
		q.Set("from", s.From)
		q.Set("to", s.To)
	} else {
		set("period", s.Period, defaultPeriod)
	}
	set("user", s.User, "")
	set("purpose", s.Purpose, "")
	set("model", s.Model, "")
	set("metric", s.Metric, metrics[0].Value)
	set("by", s.By, splits[0].Value)
	set("sort", s.Sort, "")
	if s.Page > 1 {
		q.Set("page", strconv.Itoa(s.Page))
	}
	return q
}

func (s statsQuery) link() template.URL {
	if q := s.values().Encode(); q != "" {
		return template.URL(s.Path + "?" + q)
	}
	return template.URL(s.Path)
}

// With is the link to the same view with one choice changed; "" removes it.
func (s statsQuery) With(name, value string) template.URL {
	if name != "page" {
		s.Page = 1
	}
	switch name {
	case "period":
		s.Period, s.From, s.To = value, "", ""
	case "user":
		s.User = value
	case "purpose":
		s.Purpose = value
	case "model":
		s.Model = value
	case "metric":
		s.Metric = value
	case "by":
		s.By = value
	case "sort":
		s.Sort = value
	case "page":
		s.Page, _ = strconv.Atoi(value)
	}
	return s.link()
}

func (s statsQuery) between(from, to time.Time) template.URL {
	s.Period, s.From, s.To, s.Page = "", from.Format(time.DateOnly), to.Format(time.DateOnly), 1
	return s.link()
}

func (s statsQuery) CSV() template.URL {
	s.Path, s.Page = "/panel/usage.csv", 1
	return s.link()
}

// Clear drops the filters and keeps the period and the look.
func (s statsQuery) Clear() template.URL {
	s.User, s.Purpose, s.Model, s.Page = "", "", "", 1
	return s.link()
}

func (s statsQuery) Filtered() bool { return s.User != "" || s.Purpose != "" || s.Model != "" }

func (s statsQuery) filter(from, to *time.Time) sqlite.Filter {
	f := sqlite.Filter{From: from, To: to, Purpose: s.Purpose, Model: s.Model}
	if id, err := strconv.ParseInt(s.User, 10, 64); err == nil {
		f.User = &id
	}
	return f
}

// span is the time a query covers and the same stretch before it to compare with.
type span struct {
	from, to   *time.Time // to is exclusive; nil is open
	start, end time.Time  // first and last day, start is never before accounting began
	until      time.Time  // the moment the data ends: now or the end of the last day

	prevFrom, prevTo time.Time
	prevLabel        string
	comparable       bool // accounting covered the stretch before
}

func (s span) days() int    { return daysBetween(s.start, s.end) }
func (s span) hourly() bool { return s.start.Equal(s.end) }

func daysBetween(from, to time.Time) int { return int(math.Round(to.Sub(from).Hours()/24)) + 1 }

// spanOf compares like with like: a day still going on is compared with the one before up to the same hour.
func spanOf(q statsQuery, now, first time.Time) span {
	today := midnight(now)
	s := span{end: today, until: now}
	var from time.Time
	switch {
	case q.From != "":
		from, _ = dateOf(q.From)
		s.end, _ = dateOf(q.To)
		if s.end.Before(today) {
			next := s.end.AddDate(0, 0, 1)
			s.to, s.until = &next, next
		}
	case q.Period == "all":
		s.start = today
		if !first.IsZero() {
			s.start = midnight(first)
		}
		return s
	case q.Period == "month":
		from = time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.Local)
	default:
		n, _ := strconv.Atoi(q.Period)
		from = today.AddDate(0, 0, 1-n)
	}
	s.from, s.start = &from, from
	n := daysBetween(from, s.end)
	s.prevFrom, s.prevTo, s.prevLabel = from.AddDate(0, 0, -n), s.until.AddDate(0, 0, -n), fmt.Sprintf("the %d days before", n)
	switch {
	case q.Period == "month":
		s.prevFrom = from.AddDate(0, -1, 0)
		s.prevTo = s.prevFrom.Add(s.until.Sub(from))
		if s.prevTo.After(from) {
			s.prevTo = from
		}
		s.prevLabel = "by this day last month"
	case n == 1 && s.to == nil:
		s.prevLabel = "by this time yesterday"
	case n == 1:
		s.prevLabel = "the day before"
	}
	s.comparable = !first.IsZero() && !midnight(first).After(s.prevFrom)
	if !first.IsZero() && s.start.Before(midnight(first)) {
		s.start = midnight(first)
	}
	return s
}

// statsView is the statistics part of a page.
type statsView struct {
	Query       statsQuery
	Totals      sqlite.Totals
	Before      string // the spend before it, "" when there is nothing to compare with
	PerDay      string
	Forecast    string
	Replies     int
	ShowReplies bool // hidden when the calls are narrowed to a purpose or a model
	Chart       chart
	Breakdowns  []breakdown
}

// Metrics leaves the subscription out when nothing here ran on one.
func (v statsView) Metrics() []option {
	if v.Totals.Subscription > 0 || v.Query.Metric == "list" {
		return metrics
	}
	return slices.DeleteFunc(slices.Clone(metrics), func(o option) bool { return o.Value == "list" })
}

func (v statsView) Splits() []option { return splits }

type breakdown struct {
	Dim, Heading string
	Rows         []breakdownRow
}

type breakdownRow struct {
	sqlite.Group
	Label   string
	Worth   string
	Share   string
	Bar     string // percent of the most expensive one
	Slot    int    // its color on the chart, 0 when it has none
	Change  string
	Replies string // people only
	Link    template.URL
}

func groupKey(dim string, g sqlite.Group) string {
	if dim == "user" {
		return strconv.FormatInt(g.UserID, 10)
	}
	return g.Name
}

func groupLabel(dim string, g sqlite.Group) string {
	switch {
	case dim == "purpose":
		return purposeLabel(g.Name)
	case dim == "model":
		return modelLabel(g.Name)
	case g.UserID == 0:
		return "No user"
	}
	return nameOr(g.Name)
}

// Colors of the chart: the biggest groups of the period get one each, the rest share grey. The filters don't
// change who gets which, so a color keeps its meaning while narrowing down.
const chartColors = 5

// stats loads everything the statistics show.
func (a *Admin) stats(ctx context.Context, q statsQuery) (statsView, error) {
	now := time.Now()
	v := statsView{Query: q, ShowReplies: q.Purpose == "" && q.Model == "" && q.User != "0"}
	first, err := a.Report.FirstAt(ctx)
	if err != nil {
		return v, err
	}
	s := spanOf(q, now, first)
	filter := q.filter(s.from, s.to)
	previous := q.filter(&s.prevFrom, &s.prevTo)
	if v.Totals, err = a.Report.Totals(ctx, filter); err != nil {
		return v, err
	}
	if s.comparable {
		before, err := a.Report.Totals(ctx, previous)
		if err != nil {
			return v, err
		}
		v.Before = money(before.Cost) + " " + s.prevLabel
		if c := change(v.Totals.Cost, before.Cost); c != "" {
			v.Before = c + " to " + v.Before
		}
	}
	if elapsed := s.until.Sub(s.start).Hours() / 24; elapsed >= 2 {
		perDay := v.Totals.Cost / elapsed
		v.PerDay, v.Forecast = money(perDay), "≈"+money(perDay*30)+" in 30 days"
		if q.Period == "month" {
			end := s.start.AddDate(0, 1, 0)
			v.Forecast = "≈" + money(v.Totals.Cost+perDay*end.Sub(now).Hours()/24) + " by the end of the month"
		}
	}

	replies, err := a.Report.RepliesByUser(ctx, filter)
	if err != nil {
		return v, err
	}
	for id, n := range replies {
		if q.User == "" || q.User == strconv.FormatInt(id, 10) {
			v.Replies += n
		}
	}

	dim := q.By
	slots := map[string]int{}
	var legend []legendItem
	if dim != "none" {
		groups, err := a.grouped(ctx, q.Metric, dim, sqlite.Filter{From: s.from, To: s.to})
		if err != nil {
			return v, err
		}
		for i, g := range groups[:min(len(groups), chartColors)] {
			key := groupKey(dim, g)
			slots[key] = i + 1
			legend = append(legend, legendItem{Slot: i + 1, Label: groupLabel(dim, g), Link: q.With(dim, key)})
		}
		legend = append(legend, legendItem{Label: "Everything else"})
	}
	points, err := a.Report.Series(ctx, dim, filter, s.hourly())
	if err != nil {
		return v, err
	}
	v.Chart = chartOf(q, s, points, slots, legend, now)

	for _, d := range []struct{ dim, heading, chosen string }{{"user", "People", q.User}, {"purpose", "Purposes", q.Purpose}, {"model", "Models", q.Model}} {
		if d.chosen != "" {
			continue // one row of 100% says nothing
		}
		groups, err := a.grouped(ctx, q.Metric, d.dim, filter)
		if err != nil {
			return v, err
		}
		before := map[string]float64{}
		if s.comparable {
			old, err := a.Report.Grouped(ctx, d.dim, previous)
			if err != nil {
				return v, err
			}
			for _, g := range old {
				before[groupKey(d.dim, g)] = worth(q.Metric, g.Totals)
			}
		}
		b := breakdown{Dim: d.dim, Heading: d.heading}
		total := worth(q.Metric, v.Totals)
		for _, g := range groups {
			key, cost := groupKey(d.dim, g), worth(q.Metric, g.Totals)
			row := breakdownRow{Group: g, Label: groupLabel(d.dim, g), Worth: money(cost), Share: percent(cost, total), Bar: barOf(cost, worth(q.Metric, groups[0].Totals)), Link: q.With(d.dim, key)}
			switch {
			case q.Metric == "list" && g.Subscription == g.Unlisted:
				row.Worth = "—" // not on the subscription or without a price
			case q.Metric == "list" || g.Estimated > 0:
				row.Worth = "≈" + row.Worth
			}
			if d.dim == dim {
				row.Slot = slots[key]
			}
			if s.comparable {
				row.Change = change(cost, before[key])
				if before[key] == 0 && cost > 0 {
					row.Change = "new"
				}
			}
			if n := replies[g.UserID]; d.dim == "user" && v.ShowReplies && n > 0 {
				row.Replies = count(n, "reply") + ", " + money(cost/float64(n)) + " each"
			}
			b.Rows = append(b.Rows, row)
		}
		v.Breakdowns = append(v.Breakdowns, b)
	}
	return v, nil
}

// change is the difference in percent, "" when there was nothing to compare with.
func change(now, before float64) string {
	if before <= 0 {
		return ""
	}
	p := math.Round((now/before - 1) * 100)
	switch {
	case p == 0:
		return "±0%"
	case p >= 1000:
		return fmt.Sprintf("×%.0f", now/before)
	}
	return fmt.Sprintf("%+.0f%%", p)
}

// barOf is the length of a bar in percent of the longest one.
func barOf(v, top float64) string {
	if top <= 0 {
		return "0"
	}
	return fmt.Sprintf("%.1f", v/top*100)
}

type chart struct {
	Heading     string
	Cols        []col
	Ticks       []tick
	First, Last string
	Dense       bool // too many columns for gaps
	Legend      []legendItem
}

type legendItem struct {
	Slot  int // 0 is grey
	Label string
	Link  template.URL // "" for everything else
}

type col struct {
	Label, Value string
	Height       string // percent of the top of the scale
	Parts        []part // bottom up
	Now          bool   // the hour, day or week still going on
	Link         template.URL
}

type part struct {
	Slot         int
	Label, Value string
	Grow         string // its share of the column
}

type tick struct {
	Label string
	At    string // percent from the bottom
}

// More days than this are shown as weeks, a bar a pixel wide says nothing.
const maxDayBars = 92

// chartOf lays the calls out over the whole span, hours and days without calls included.
func chartOf(q statsQuery, s span, points []sqlite.Point, slots map[string]int, legend []legendItem, now time.Time) chart {
	c := chart{}
	at := map[string]int{} // the column of an hour or a day
	add := func(label string, current bool, link template.URL) {
		c.Cols = append(c.Cols, col{Label: label, Now: current, Link: link})
	}
	unit := "by day"
	switch {
	case s.hourly():
		unit = "by hour, " + s.start.Format("Mon 2 Jan")
		for h := range 24 {
			at[fmt.Sprintf("%s %02d", s.start.Format(time.DateOnly), h)] = len(c.Cols)
			add(fmt.Sprintf("%02d:00–%02d:59", h, h), s.to == nil && h == now.Hour(), "")
		}
		c.First, c.Last = "00:00", "23:59"
	case s.days() > maxDayBars:
		unit = "by week"
		for d := s.start; !d.After(s.end); d = d.AddDate(0, 0, 1) {
			if len(c.Cols) == 0 || d.Weekday() == time.Monday {
				last := d.AddDate(0, 0, (7-int(d.Weekday()))%7)
				if last.After(s.end) {
					last = s.end
				}
				add(d.Format("2 Jan")+" – "+last.Format("2 Jan"), s.to == nil && last.Equal(s.end), q.between(d, last))
			}
			at[d.Format(time.DateOnly)] = len(c.Cols) - 1
		}
	default:
		for d := s.start; !d.After(s.end); d = d.AddDate(0, 0, 1) {
			at[d.Format(time.DateOnly)] = len(c.Cols)
			add(d.Format("Mon 2 Jan"), s.to == nil && d.Equal(s.end), q.between(d, d))
		}
	}
	for _, m := range metrics {
		if m.Value == q.Metric {
			c.Heading = m.Label + " " + unit
		}
	}
	if c.First == "" && len(c.Cols) > 0 {
		c.First, c.Last = s.start.Format("2 Jan"), s.end.Format("2 Jan")
		if s.to == nil {
			c.Last = "Today"
		}
	}
	c.Dense = len(c.Cols) > 45

	// The parts of every column by color, grey last
	sums := make([][chartColors + 1]float64, len(c.Cols))
	totals := make([]float64, len(c.Cols))
	var seen [chartColors + 1]bool
	any := false
	for _, p := range points {
		i, ok := at[p.At]
		if !ok {
			continue
		}
		v := p.Cost
		switch q.Metric {
		case "list":
			v = p.ListCost
		case "calls":
			v = float64(p.Calls)
		case "tokens":
			v = float64(p.Tokens)
		}
		slot := slots[p.Key]
		sums[i][slot] += v
		totals[i] += v
		seen[slot], any = seen[slot] || v > 0, true
	}
	if !any {
		c.Cols = nil
		return c
	}

	most := slices.Max(totals)
	step := scaleStep(most)
	if !inMoney(q.Metric) {
		step = math.Max(1, step)
	}
	top := step * math.Max(1, math.Ceil(most/step-1e-9))
	for v := step; v <= top*1.001; v += step {
		c.Ticks = append(c.Ticks, tick{axisLabel(q.Metric, v, step), barOf(v, top)})
	}
	labels := map[int]string{}
	for _, l := range legend {
		if seen[l.Slot] {
			c.Legend = append(c.Legend, l)
		}
		labels[l.Slot] = l.Label
	}
	for i := range c.Cols {
		column := &c.Cols[i]
		column.Value, column.Height = metricText(q.Metric, totals[i]), barOf(totals[i], top)
		if len(legend) == 0 {
			continue
		}
		for n := 1; n <= chartColors+1; n++ {
			slot := n % (chartColors + 1)
			if v := sums[i][slot]; v > 0 {
				column.Parts = append(column.Parts, part{slot, labels[slot], metricText(q.Metric, v), strconv.FormatFloat(v/totals[i], 'f', 4, 64)})
			}
		}
	}
	return c
}

func metricText(metric string, v float64) string {
	switch metric {
	case "calls":
		return count(int(v), "call")
	case "tokens":
		return tokens(int(v)) + " tokens"
	case "list":
		return "≈" + money(v)
	}
	return money(v)
}

// scaleStep is a round step (1, 2 or 5 of a power of ten) that takes 2 to 5 lines to reach the highest value.
func scaleStep(most float64) float64 {
	if most <= 0 {
		return 1
	}
	power := math.Pow(10, math.Floor(math.Log10(most)))
	for _, m := range []float64{0.2, 0.5, 1} {
		if most/(m*power) <= 4 {
			return m * power
		}
	}
	return 2 * power
}

func axisLabel(metric string, v, step float64) string {
	if metric == "tokens" && v >= 1000 {
		if v >= 1_000_000 {
			return strconv.FormatFloat(math.Round(v/1e4)/100, 'f', -1, 64) + "M"
		}
		return strconv.FormatFloat(math.Round(v/100)/10, 'f', -1, 64) + "k"
	}
	if !inMoney(metric) {
		return fixed(v, 0)
	}
	decimals := 0
	if step < 1 {
		decimals = int(math.Max(2, math.Ceil(-math.Log10(step)-1e-9)))
	}
	return "$" + fixed(v, decimals)
}

// overviewView is the start page: the statistics with their filters and the single calls behind them.
type overviewView struct {
	page
	statsView
	People, Purposes, Models []option
	Calls                    []callRow
	From, To                 int
	Prev, Next               template.URL
	TrackedSince             string
	NextCheckIn              string
}

func (v overviewView) Periods() []periodLink { return periodLinks(v.Query) }

type periodLink struct {
	Label string
	Link  template.URL
	On    bool
}

func periodLinks(q statsQuery) []periodLink {
	var links []periodLink
	for _, p := range periods {
		links = append(links, periodLink{p.Label, q.With("period", p.Value), p.Value == q.Period})
	}
	return links
}

type callRow struct {
	sqlite.Call
	Person, PurposeLabel, ModelLabel string
}

func (a *Admin) dashboard(w http.ResponseWriter, r *http.Request, sess *session) {
	ctx, q := r.Context(), queryOf("/panel", r.URL.Query())
	v := overviewView{page: page{Title: "Overview", Nav: "overview", CSRF: sess.csrf}}
	var err error
	if v.statsView, err = a.stats(ctx, q); err != nil {
		a.fail(w, err)
		return
	}
	plan, e0 := a.Plans.CheckInPlan(ctx)
	first, e1 := a.Report.FirstAt(ctx)
	e2 := a.choices(ctx, &v)
	s := spanOf(q, time.Now(), first)
	last := max(1, (v.Totals.Calls+callsPerPage-1)/callsPerPage)
	q.Page = min(q.Page, last)
	calls, e3 := a.Report.Calls(ctx, q.filter(s.from, s.to), q.Sort == "cost", callsPerPage, (q.Page-1)*callsPerPage)
	if err := firstErr(e0, e1, e2, e3); err != nil {
		a.fail(w, err)
		return
	}
	for _, c := range calls {
		v.Calls = append(v.Calls, callRow{c, groupLabel("user", sqlite.Group{Name: c.Name, UserID: c.UserID}), purposeLabel(c.Purpose), modelLabel(c.Model)})
	}
	v.From = (q.Page-1)*callsPerPage + 1
	v.To = v.From + len(calls) - 1
	if q.Page > 1 {
		v.Prev = q.With("page", strconv.Itoa(q.Page-1))
	}
	if q.Page < last {
		v.Next = q.With("page", strconv.Itoa(q.Page+1))
	}
	v.NextCheckIn = nextCheckIn(plan, time.Now())
	if !first.IsZero() {
		v.TrackedSince = first.Format("2 Jan 2006 15:04")
	}
	a.render(w, "dashboard", http.StatusOK, v)
}

// choices are the people, purposes and models to filter by: everything ever seen, whatever the period.
func (a *Admin) choices(ctx context.Context, v *overviewView) error {
	for _, d := range []struct {
		dim string
		to  *[]option
	}{{"user", &v.People}, {"purpose", &v.Purposes}, {"model", &v.Models}} {
		groups, err := a.Report.Grouped(ctx, d.dim, sqlite.Filter{})
		if err != nil {
			return err
		}
		for _, g := range groups {
			*d.to = append(*d.to, option{groupKey(d.dim, g), groupLabel(d.dim, g)})
		}
		slices.SortFunc(*d.to, func(a, b option) int { return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)) })
	}
	return nil
}

// usageCSV downloads the calls of the current view, for a spreadsheet.
func (a *Admin) usageCSV(w http.ResponseWriter, r *http.Request, _ *session) {
	ctx, q := r.Context(), queryOf("/panel", r.URL.Query())
	s := spanOf(q, time.Now(), time.Time{})
	calls, err := a.Report.Calls(ctx, q.filter(s.from, s.to), q.Sort == "cost", -1, 0)
	if err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="dasyra-usage-`+time.Now().Format(time.DateOnly)+`.csv"`)
	out := csv.NewWriter(w)
	_ = out.Write([]string{"time", "user_id", "person", "purpose", "model", "input_tokens", "cached_tokens", "cache_write_tokens", "output_tokens", "reasoning_tokens", "audio_seconds", "cost_usd", "estimated", "subscription", "list_cost_usd"})
	n := strconv.Itoa
	for _, c := range calls {
		list := "" // empty also when the model has no price
		if c.Subscription > c.Unlisted {
			list = strconv.FormatFloat(c.ListCost, 'f', -1, 64)
		}
		_ = out.Write([]string{c.LastAt, strconv.FormatInt(c.UserID, 10), plainCell(c.Name), plainCell(c.Purpose), plainCell(c.Model), n(c.PromptTokens), n(c.CachedTokens), n(c.CacheWriteTokens),
			n(c.CompletionTokens), n(c.ReasoningTokens), strconv.FormatFloat(c.AudioSeconds, 'f', -1, 64), strconv.FormatFloat(c.Cost, 'f', -1, 64), strconv.FormatBool(c.Estimated > 0), strconv.FormatBool(c.Subscription > 0), list})
	}
	out.Flush()
}

// plainCell keeps a spreadsheet from running a name as a formula: people choose their own names in Telegram.
func plainCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// userView is the page of one person, or of the calls made on nobody's behalf.
type userView struct {
	page
	statsView
	ID       string
	User     *personRow
	Cookbook cookbookForm
}

func (v userView) Periods() []periodLink {
	q := v.Query
	q.Path, q.User = "/panel/users/"+v.ID, ""
	links := periodLinks(q)
	for i := range links {
		links[i].Link += "#spend"
	}
	return links
}

func (a *Admin) user(w http.ResponseWriter, r *http.Request, sess *session) {
	a.showUser(w, r, sess, http.StatusOK, func(v *userView) { v.Notice = userNotices[r.URL.Query().Get("saved")] })
}

// showUser loads the user page, edit sets what the request adds to it.
func (a *Admin) showUser(w http.ResponseWriter, r *http.Request, sess *session, status int, edit func(*userView)) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var u *dom.User
	if id > 0 {
		if u, _ = a.Users.Get(ctx, id); u == nil {
			http.NotFound(w, r)
			return
		}
	}
	v := userView{page: page{Title: "No user", Nav: "people", CSRF: sess.csrf}, ID: strconv.FormatInt(id, 10)}
	// The links of the statistics lead to the overview narrowed to this person
	q := queryOf("/panel", url.Values{"period": r.URL.Query()["period"], "user": {v.ID}})
	var err error
	if v.statsView, err = a.stats(ctx, q); err != nil {
		a.fail(w, err)
		return
	}
	if u != nil {
		activity, e0 := a.Report.Activity(ctx)
		plan, e1 := a.Plans.CheckInPlan(ctx)
		c, e2 := a.Cookbooks.Cookbook(ctx, id)
		if err := firstErr(e0, e1, e2); err != nil {
			a.fail(w, err)
			return
		}
		v.Title = nameOr(u.Name)
		v.User = &personRow{User: u, Label: v.Title, Activity: activity[id], CheckIns: checkInsOf(u, activity[id], plan, time.Now())}
		v.Cookbook = cookbookFormOf(c)
	}
	edit(&v)
	a.render(w, "user", status, v)
}
