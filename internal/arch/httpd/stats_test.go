package httpd

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"dasyra/internal/arch/sqlite"
)

func at(day, hour int) time.Time { return time.Date(2026, 10, day, hour, 0, 0, 0, time.Local) }

func TestSpanComparesLikeWithLike(t *testing.T) {
	now, first := at(15, 12), time.Date(2026, 5, 1, 9, 0, 0, 0, time.Local)
	for name, c := range map[string]struct {
		q                url.Values
		from, prev, till time.Time
		label            string
	}{
		"today":      {url.Values{"period": {"1"}}, at(15, 0), at(14, 0), at(14, 12), "by this time yesterday"},
		"week":       {url.Values{"period": {"7"}}, at(9, 0), at(2, 0), at(8, 12), "the 7 days before"},
		"this month": {url.Values{"period": {"month"}}, at(1, 0), time.Date(2026, 9, 1, 0, 0, 0, 0, time.Local), time.Date(2026, 9, 15, 12, 0, 0, 0, time.Local), "by this day last month"},
	} {
		s := spanOf(queryOf("/panel", c.q), now, first)
		if !s.from.Equal(c.from) || !s.prevFrom.Equal(c.prev) || !s.prevTo.Equal(c.till) || s.prevLabel != c.label || !s.comparable || s.to != nil {
			t.Errorf("%s: %+v", name, s)
		}
	}
	s := spanOf(statsQuery{From: "2026-10-03", To: "2026-10-04"}, now, first)
	if s.to == nil || !s.to.Equal(at(5, 0)) || !s.prevFrom.Equal(at(1, 0)) || !s.prevTo.Equal(at(3, 0)) {
		t.Errorf("past dates: %+v", s)
	}
	if s = spanOf(queryOf("/panel", url.Values{"period": {"30"}}), now, at(10, 9)); s.comparable || !s.start.Equal(at(10, 0)) {
		t.Errorf("accounting began within the period: %+v", s)
	}
	if s = spanOf(queryOf("/panel", url.Values{"period": {"all"}}), now, time.Time{}); s.comparable || s.days() != 1 {
		t.Errorf("no calls yet: %+v", s)
	}
}

func TestQueryKeepsChoicesInTheAddress(t *testing.T) {
	q := queryOf("/panel", url.Values{"period": {"7"}, "user": {"2"}, "model": {"a/b c"}, "page": {"3"}, "metric": {"nonsense"}})
	if got := q.With("purpose", "chat"); got != "/panel?model=a%2Fb+c&period=7&purpose=chat&user=2" {
		t.Errorf("a new filter goes to the first page: %s", got)
	}
	if got := q.Clear(); got != "/panel?period=7" {
		t.Errorf("clear: %s", got)
	}
	q = queryOf("/panel", url.Values{"from": {"2026-10-09"}, "to": {"2026-10-02"}, "period": {"7"}})
	if q.From != "2026-10-02" || q.To != "2026-10-09" || q.Period != "" {
		t.Errorf("dates win over the period, in order: %+v", q)
	}
	if got := q.With("period", "30"); got != "/panel" {
		t.Errorf("a period replaces the dates: %s", got)
	}
	if q = queryOf("/panel", url.Values{"from": {"soon"}, "user": {"x"}}); q.From != "" || q.User != "" || q.Period != defaultPeriod {
		t.Errorf("nonsense: %+v", q)
	}
}

func TestChart(t *testing.T) {
	q := queryOf("/panel", url.Values{"period": {"7"}})
	s := spanOf(q, at(15, 12), at(1, 0))
	points := []sqlite.Point{{At: "2026-10-10", Key: "chat", Cost: 0.05}, {At: "2026-10-10", Key: "tiny", Cost: 0.02}, {At: "2026-10-15", Key: "chat", Cost: 0.01}}
	c := chartOf(q, s, points, map[string]int{"chat": 1}, []legendItem{{Slot: 1, Label: "Chat"}, {Label: "Everything else"}}, at(15, 12))
	if len(c.Cols) != 7 || !c.Cols[6].Now || c.Cols[1].Height != "87.5" || len(c.Cols[1].Parts) != 2 || c.Cols[1].Parts[1].Label != "Everything else" || c.Ticks[len(c.Ticks)-1].Label != "$0.08" {
		t.Errorf("days: %+v", c)
	}
	if c.Cols[1].Link != "/panel?from=2026-10-10&to=2026-10-10" || len(c.Legend) != 2 {
		t.Errorf("a day leads to its hours: %+v", c)
	}

	today := queryOf("/panel", url.Values{"period": {"1"}, "metric": {"calls"}, "by": {"none"}})
	c = chartOf(today, spanOf(today, at(15, 12), at(1, 0)), []sqlite.Point{{At: "2026-10-15 09", Calls: 1}}, nil, nil, at(15, 12))
	if len(c.Cols) != 24 || c.Cols[9].Height != "100.0" || !c.Cols[12].Now || len(c.Ticks) != 1 || c.Ticks[0].Label != "1" {
		t.Errorf("hours: %+v", c)
	}

	all := queryOf("/panel", url.Values{"period": {"all"}})
	c = chartOf(all, spanOf(all, at(15, 12), at(15, 12).AddDate(0, 0, -99)), []sqlite.Point{{At: "2026-10-15", Cost: 1}}, nil, nil, at(15, 12))
	if len(c.Cols) != 15 || c.Heading != "Spend by week" || !c.Cols[14].Now || c.Cols[14].Height != "100.0" {
		t.Errorf("weeks: %d %+v", len(c.Cols), c.Cols[len(c.Cols)-1])
	}
	if c = chartOf(q, s, nil, nil, nil, at(15, 12)); c.Cols != nil {
		t.Error("nothing to draw")
	}
}

func TestChange(t *testing.T) {
	for want, c := range map[string][2]float64{"+50%": {3, 2}, "-25%": {3, 4}, "": {1, 0}, "±0%": {1, 1}, "×20": {20, 1}} {
		if got := change(c[0], c[1]); got != want {
			t.Errorf("%v: %q, want %q", c, got, want)
		}
	}
}

func TestOverviewFiltersAndDownloads(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	if _, body := get(t, c, s.URL+"/panel/usage.csv"); !strings.Contains(body, "Password") {
		t.Fatal("the download needs a login")
	}
	logIn(t, s, c)
	for _, period := range []string{"1", "7", "30", "month", "all"} {
		if status, body := get(t, c, s.URL+"/panel?user=1&purpose=chat&period="+period); status != http.StatusOK || !strings.Contains(body, "Open profile") || !strings.Contains(body, "1–1 of 1") {
			t.Fatalf("filtered, %s: %d", period, status)
		}
	}
	if _, body := get(t, c, s.URL+"/panel?purpose=expert"); !strings.Contains(body, "No calls here") {
		t.Fatal("nothing matches")
	}
	if _, body := get(t, c, s.URL+"/panel?from=2020-01-01&to=2020-01-05"); !strings.Contains(body, "No calls here") {
		t.Fatal("before the accounting")
	}
	if _, body := get(t, c, s.URL+"/panel"); strings.Contains(body, "subscription</dt>") || strings.Contains(body, "metric=list") {
		t.Fatal("no subscription calls, nothing about them")
	}
	if status, body := get(t, c, s.URL+"/panel?metric=list"); status != http.StatusOK || !strings.Contains(body, "Subscription by ") {
		t.Fatalf("the subscription on the chart: %d", status)
	}
	_, body := get(t, c, s.URL+"/panel/usage.csv?user=1")
	if lines := strings.Split(strings.TrimSpace(body), "\n"); len(lines) != 2 || !strings.Contains(lines[1], ",1,Alex,chat,anthropic/claude-haiku-5.5,12000,9000,0,300,0,0,0.0123,false,false,") {
		t.Fatalf("csv: %s", body)
	}
	if plainCell("=1+1") != "'=1+1" || plainCell("Alex") != "Alex" {
		t.Error("a name must not run as a formula")
	}
}
