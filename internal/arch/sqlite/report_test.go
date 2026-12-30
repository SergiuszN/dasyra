package sqlite

import (
	"testing"
	"time"

	"dasyra/internal/dom"
)

func TestReportTotalsGroupsAndUsers(t *testing.T) {
	db := openTest(t)
	must(t, Users{db}.Update(ctx, &dom.User{ID: dom.OwnerID, Name: "Alex", Timezone: "Europe/Warsaw"}))
	log, report := UsageLog{db}, Report{db}
	must(t, log.Record(ctx, dom.Usage{UserID: 1, Purpose: "chat", Model: "anthropic/claude-haiku-5.5", PromptTokens: 1000, CachedTokens: 800, CompletionTokens: 50, Cost: 0.01}))
	must(t, log.Record(ctx, dom.Usage{UserID: 1, Purpose: "text_reader", Model: "openai/gpt-6-luna", PromptTokens: 500, Cost: 0.002}))
	must(t, log.Record(ctx, dom.Usage{Purpose: "other", Model: "openai/gpt-6-luna", Cost: 0.03}))

	all, err := report.Totals(ctx, Filter{})
	if err != nil || all.Calls != 3 || all.PromptTokens != 1500 || all.LastAt == "" {
		t.Fatalf("totals %+v %v", all, err)
	}
	nobody := int64(0)
	if none, _ := report.Totals(ctx, Filter{User: &nobody}); none.Calls != 1 {
		t.Fatalf("calls without a user %+v", none)
	}
	owner := int64(1)
	models, _ := report.Grouped(ctx, "model", Filter{User: &owner})
	if len(models) != 2 || models[0].Name != "anthropic/claude-haiku-5.5" {
		t.Fatalf("models %+v", models)
	}
	users, _ := report.Grouped(ctx, "user", Filter{})
	if len(users) != 2 || users[0].UserID != 0 || users[1].Name != "Alex" {
		t.Fatalf("by user %+v", users)
	}
	tomorrow := time.Now().AddDate(0, 0, 1)
	if later, _ := report.Totals(ctx, Filter{From: &tomorrow}); later.Calls != 0 {
		t.Fatal("from must filter")
	}
}

func TestReportSeriesRepliesAndFirstAt(t *testing.T) {
	db := openTest(t)
	report := Report{db}
	if first, err := report.FirstAt(ctx); err != nil || !first.IsZero() {
		t.Fatalf("empty first %v %v", first, err)
	}
	must(t, UsageLog{db}.Record(ctx, dom.Usage{UserID: 1, Purpose: "chat", Model: "m", Cost: 0.5}))
	must(t, Messages{db}.Insert(ctx, 1, message(1, dom.RoleAssistant, "hi", time.Now())))

	today := time.Now().In(warsaw).Format("2006-01-02")
	daily, err := report.Series(ctx, "none", Filter{}, false)
	if err != nil || len(daily) != 1 || daily[0].At != today || daily[0].Cost != 0.5 {
		t.Fatalf("daily %+v %v", daily, err)
	}
	hourAgo := time.Now().Add(-time.Hour)
	replies, _ := report.RepliesByUser(ctx, Filter{From: &hourAgo})
	if replies[1] != 1 {
		t.Fatalf("replies %+v", replies)
	}
	if first, _ := report.FirstAt(ctx); first.IsZero() {
		t.Fatal("first call time")
	}
}

func TestReportActivity(t *testing.T) {
	db := openTest(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	checkIn := func(id int64, when time.Time) *dom.Message {
		m := message(id, dom.RoleAssistant, "hi", when)
		m.CheckIn = true
		return m
	}
	must(t, Messages{db}.Insert(ctx, 1, checkIn(1, at.Add(-time.Hour))))
	must(t, Messages{db}.Insert(ctx, 1, message(2, dom.RoleUser, "hello", at)))
	must(t, Messages{db}.Insert(ctx, 1, checkIn(3, at.Add(time.Minute))))
	all, err := Report{db}.Activity(ctx)
	if a := all[1]; err != nil || !a.WroteAt.Equal(at) || a.Unanswered != 1 || a.Memories != 0 {
		t.Fatalf("activity %+v %v", a, err)
	}
}

func TestReportFiltersSplitsAndListsCalls(t *testing.T) {
	db := openTest(t)
	add := func(at string, user any, purpose, model string, cost float64) {
		_, err := db.ExecContext(ctx, "INSERT INTO ai_usage (user_id, purpose, model, prompt_tokens, completion_tokens, cost, created_at) VALUES (?, ?, ?, 10, 5, ?, ?)", user, purpose, model, cost, at)
		must(t, err)
	}
	add("2026-10-01 09:10:00", 1, "chat", "a", 0.1)
	add("2026-10-01 09:50:00", 1, "expert", "b", 0.5)
	add("2026-10-01 23:59:59", 1, "chat", "a", 0.2)
	add("2026-10-02 00:00:00", nil, "chat", "b", 0.3)
	report := Report{db}
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, db.Server)
	to := from.AddDate(0, 0, 1)
	day := Filter{From: &from, To: &to}

	if all, err := report.Totals(ctx, day); err != nil || all.Calls != 3 {
		t.Fatalf("the end is exclusive: %+v %v", all, err)
	}
	if chat, _ := report.Totals(ctx, Filter{Purpose: "chat", Model: "b"}); chat.Calls != 1 {
		t.Fatalf("purpose and model: %+v", chat)
	}
	hours, err := report.Series(ctx, "purpose", day, true)
	if err != nil || len(hours) != 3 || hours[0].At != "2026-10-01 09" || hours[0].Key != "chat" || hours[0].Tokens != 15 || hours[2].At != "2026-10-01 23" {
		t.Fatalf("hours: %+v %v", hours, err)
	}
	if users, _ := report.Series(ctx, "user", Filter{}, false); len(users) != 2 || users[1].Key != "0" {
		t.Fatalf("by user: %+v", users)
	}
	costly, err := report.Calls(ctx, Filter{}, true, 2, 0)
	if err != nil || len(costly) != 2 || costly[0].Purpose != "expert" || costly[1].UserID != 0 {
		t.Fatalf("the most expensive: %+v %v", costly, err)
	}
	if latest, _ := report.Calls(ctx, Filter{}, false, 10, 1); len(latest) != 3 || latest[0].LastAt != "2026-10-01 23:59:59" {
		t.Fatalf("the latest but one: %+v", latest)
	}
	if every, _ := report.Calls(ctx, Filter{}, false, -1, 0); len(every) != 4 {
		t.Fatal("no limit")
	}
}
