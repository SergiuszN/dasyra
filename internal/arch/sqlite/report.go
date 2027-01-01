package sqlite

import (
	"context"
	"strings"
	"time"
)

// Report reads the AI cost accounting for the admin panel.
type Report struct{ DB *DB }

// Totals sums a set of AI calls.
type Totals struct {
	Calls                                                                           int
	Cost                                                                            float64
	PromptTokens, CachedTokens, CacheWriteTokens, CompletionTokens, ReasoningTokens int
	AudioSeconds                                                                    float64
	LastAt                                                                          string  // server wall clock, "" without calls
	Estimated                                                                       int     // calls priced from the panel's prices
	Unpriced                                                                        int     // paid-looking calls with no cost at all: a price is missing
	ListCost                                                                        float64 // what the subscription calls would cost at the API's prices, not part of Cost
	Subscription, Unlisted                                                          int     // calls covered by a subscription, and those of them without a price
}

// Group is the totals of one user, purpose, model or day.
type Group struct {
	Name   string // purpose, model, day or user name
	UserID int64  // by user only, 0 for calls without a user
	Totals
}

const totalsColumns = `COUNT(*), COALESCE(SUM(cost), 0), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(cached_tokens), 0),
	COALESCE(SUM(cache_write_tokens), 0), COALESCE(SUM(completion_tokens), 0), COALESCE(SUM(reasoning_tokens), 0),
	COALESCE(SUM(audio_seconds), 0), COALESCE(CAST(MAX(created_at) AS TEXT), ''), COALESCE(SUM(cost_estimated), 0),
	COALESCE(SUM(cost = 0 AND cost_estimated = 0 AND subscription = 0 AND (prompt_tokens > 0 OR audio_seconds > 0)), 0),
	COALESCE(SUM(list_cost), 0), COALESCE(SUM(subscription), 0), COALESCE(SUM(subscription = 1 AND list_cost IS NULL), 0)`

func (t *Totals) fields() []any {
	return []any{&t.Calls, &t.Cost, &t.PromptTokens, &t.CachedTokens, &t.CacheWriteTokens, &t.CompletionTokens, &t.ReasoningTokens, &t.AudioSeconds, &t.LastAt, &t.Estimated, &t.Unpriced,
		&t.ListCost, &t.Subscription, &t.Unlisted}
}

// Filter narrows the calls down, zero fields don't.
type Filter struct {
	From, To       *time.Time // To is exclusive
	User           *int64     // a pointer to 0 is the calls without a user
	Purpose, Model string
}

// Point is the calls of one group in one day ("2006-01-02") or hour ("2006-01-02 15") of server time.
type Point struct {
	At, Key        string // Key is the purpose, the model or the user id, "" when not split
	Cost, ListCost float64
	Calls, Tokens  int
}

// Call is one AI call, its time in LastAt.
type Call struct {
	Group
	Purpose, Model string
}

func (r Report) Totals(ctx context.Context, f Filter) (Totals, error) {
	where, args := r.where(f)
	var t Totals
	err := r.DB.QueryRowContext(ctx, "SELECT "+totalsColumns+" FROM ai_usage WHERE "+where, args...).Scan(t.fields()...)
	return t, err
}

const userName = "COALESCE((SELECT name FROM users WHERE users.id = ai_usage.user_id), '')"

// groupColumn is the column to group by, "user", "model" or "purpose"; others don't split.
func groupColumn(by string) string {
	switch by {
	case "user":
		return "COALESCE(user_id, 0)"
	case "model", "purpose":
		return by
	}
	return "''"
}

// Grouped sums by "user", "purpose" or "model", the most expensive first.
func (r Report) Grouped(ctx context.Context, by string, f Filter) ([]Group, error) {
	where, args := r.where(f)
	id, name := "0", groupColumn(by)
	if by == "user" {
		id, name = name, userName
	}
	rows, err := r.DB.QueryContext(ctx, "SELECT "+id+", "+name+", "+totalsColumns+" FROM ai_usage WHERE "+where+
		" GROUP BY "+groupColumn(by)+" ORDER BY SUM(cost) DESC, COUNT(*) DESC, 1, 2", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(append([]any{&g.UserID, &g.Name}, g.Totals.fields()...)...); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

// Series sums per day or hour and group; those without calls are missing.
func (r Report) Series(ctx context.Context, by string, f Filter, hourly bool) ([]Point, error) {
	where, args := r.where(f)
	format := "%Y-%m-%d"
	if hourly {
		format += " %H"
	}
	rows, err := r.DB.QueryContext(ctx, "SELECT strftime('"+format+"', created_at) AS at, CAST("+groupColumn(by)+" AS TEXT) AS part, SUM(cost), COALESCE(SUM(list_cost), 0), COUNT(*), SUM(prompt_tokens + completion_tokens) FROM ai_usage WHERE "+
		where+" GROUP BY at, part ORDER BY at", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var points []Point
	for rows.Next() {
		var p Point
		if err := rows.Scan(&p.At, &p.Key, &p.Cost, &p.ListCost, &p.Calls, &p.Tokens); err != nil {
			return nil, err
		}
		points = append(points, p)
	}
	return points, rows.Err()
}

// Calls lists single calls, the latest or the most expensive first (a subscription call by what it would cost); a negative limit is all of them.
func (r Report) Calls(ctx context.Context, f Filter, byCost bool, limit, offset int) ([]Call, error) {
	where, args := r.where(f)
	order := "created_at DESC, id DESC"
	if byCost {
		order = "cost + COALESCE(list_cost, 0) DESC, id DESC"
	}
	rows, err := r.DB.QueryContext(ctx, "SELECT COALESCE(user_id, 0), "+userName+", purpose, model, "+totalsColumns+" FROM ai_usage WHERE "+where+
		" GROUP BY id ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []Call
	for rows.Next() {
		var c Call
		if err := rows.Scan(append([]any{&c.UserID, &c.Name, &c.Purpose, &c.Model}, c.Totals.fields()...)...); err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	return calls, rows.Err()
}

// RepliesByUser counts Dasyra's stored replies (check-ins and digests too), to show the cost of one reply.
// Only the time of the filter counts; without a start it is the start of the accounting.
func (r Report) RepliesByUser(ctx context.Context, f Filter) (map[int64]int, error) {
	from, to := "", "9999-12-31" // a bare number would compare as one
	if f.From != nil {
		from = r.DB.stamp(*f.From)
	}
	if f.To != nil {
		to = r.DB.stamp(*f.To)
	}
	rows, err := r.DB.QueryContext(ctx, `SELECT user_id, COUNT(*) FROM conversations WHERE role = 'assistant'
		AND created_at >= MAX(?, COALESCE((SELECT MIN(created_at) FROM ai_usage), '')) AND created_at < ? GROUP BY user_id`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	replies := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		replies[id] = n
	}
	return replies, rows.Err()
}

// Activity is how much a user talks to Dasyra and what she keeps for them: counts and times, never contents.
type Activity struct {
	WroteAt                        time.Time // their last message, zero when they never wrote
	Unanswered                     int       // check-ins since then
	Memories, Notes, Events, Todos int       // todos: open ones
}

// Activity of every user that has any.
func (r Report) Activity(ctx context.Context) (map[int64]Activity, error) {
	rows, err := r.DB.QueryContext(ctx, `SELECT u.id, w.at,
		(SELECT COUNT(*) FROM conversations c WHERE c.user_id = u.id AND c.check_in = 1 AND c.created_at > COALESCE(w.at, '')),
		(SELECT COUNT(*) FROM memories WHERE user_id = u.id),
		(SELECT COUNT(*) FROM notes WHERE user_id = u.id),
		(SELECT COUNT(*) FROM calendar_events WHERE user_id = u.id),
		(SELECT COUNT(*) FROM todos WHERE user_id = u.id AND done_at IS NULL)
		FROM users u LEFT JOIN (SELECT user_id, MAX(created_at) AS at FROM conversations WHERE role = 'user' GROUP BY user_id) w ON w.user_id = u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[int64]Activity{}
	for rows.Next() {
		var id int64
		var a Activity
		var wrote wall
		if err := rows.Scan(&id, &wrote, &a.Unanswered, &a.Memories, &a.Notes, &a.Events, &a.Todos); err != nil {
			return nil, err
		}
		if wrote.valid {
			a.WroteAt = wrote.in(r.DB.Server)
		}
		all[id] = a
	}
	return all, rows.Err()
}

// FirstAt is when accounting started, zero without calls.
func (r Report) FirstAt(ctx context.Context) (time.Time, error) {
	var first wall
	err := r.DB.QueryRowContext(ctx, "SELECT MIN(created_at) FROM ai_usage").Scan(&first)
	if err != nil || !first.valid {
		return time.Time{}, err
	}
	return first.in(r.DB.Server), nil
}

func (r Report) where(f Filter) (string, []any) {
	conditions, args := []string{"1 = 1"}, []any{}
	add := func(condition string, values ...any) {
		conditions, args = append(conditions, condition), append(args, values...)
	}
	if f.From != nil {
		add("created_at >= ?", r.DB.stamp(*f.From))
	}
	if f.To != nil {
		add("created_at < ?", r.DB.stamp(*f.To))
	}
	switch {
	case f.User == nil:
	case *f.User == 0:
		add("user_id IS NULL")
	default:
		add("user_id = ?", *f.User)
	}
	if f.Purpose != "" {
		add("purpose = ?", f.Purpose)
	}
	if f.Model != "" {
		add("model = ?", f.Model)
	}
	return strings.Join(conditions, " AND "), args
}
