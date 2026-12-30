package httpd

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"dasyra/internal/arch/sqlite"
	"dasyra/internal/dom"
)

func TestCheckInsOfAUserFollowThePlan(t *testing.T) {
	now := time.Now()
	plan := dom.DefaultCheckInPlan()
	user := dom.User{ID: 2, ChatID: 5, Profile: "north stars"}
	wrote := func(days int) sqlite.Activity { return sqlite.Activity{WroteAt: now.AddDate(0, 0, -days)} }
	off, newcomer, noChat := user, user, user
	off.DisabledAt, newcomer.Profile, noChat.ChatID = now, "", 0
	unanswered := wrote(1)
	unanswered.Unanswered = 2
	for _, c := range []struct {
		user dom.User
		act  sqlite.Activity
		want string
	}{{user, wrote(0), "Up to 5 a day"}, {user, wrote(3), "Once a day"}, {user, wrote(6), "Paused"}, {user, unanswered, "Paused"},
		{user, sqlite.Activity{}, "None"}, {off, wrote(0), "None"}, {newcomer, wrote(0), "One nudge"}, {noChat, wrote(0), "None"}} {
		if got := checkInsOf(&c.user, c.act, plan, now); got.Label != c.want {
			t.Errorf("%+v: got %+v, want %s", c.act, got, c.want)
		}
	}
	if got := checkInsOf(&user, wrote(0), dom.CheckInPlan{}, now); got.Label != "None" {
		t.Errorf("no hours: %+v", got)
	}
}

func TestNextCheckIn(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 10, 12, h, 30, 0, 0, time.UTC) }
	plan := dom.CheckInPlan{Hours: []int{9, 15}}
	for h, want := range map[int]string{8: "today at 09:00", 9: "today at 15:00", 15: "tomorrow at 09:00"} {
		if got := nextCheckIn(plan, at(h)); got != want {
			t.Errorf("%d: got %q, want %q", h, got, want)
		}
	}
	if got := nextCheckIn(dom.CheckInPlan{}, at(8)); got != "" {
		t.Errorf("no hours: %q", got)
	}
}

func TestCheckInsPageSavesThePlan(t *testing.T) {
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/check-ins")
	if strings.Count(page, `name="hour" value=`) != 24 || strings.Count(page, " checked>") != 5 || !strings.Contains(page, "data-quiet>15:00<") ||
		!strings.Contains(page, "perplexity/pplx-decider-v1.1-27b") {
		t.Fatalf("default plan: %s", page)
	}
	token := csrf(t, page)

	status, body := post(t, c, s.URL+"/panel/check-ins", url.Values{"csrf": {token}, "hour": {"10"}, "quiet_days": {"two"}, "stop_days": {"5"}, "threshold": {"0.3"}})
	if status != http.StatusBadRequest || !strings.Contains(body, "whole numbers") {
		t.Fatalf("bad days: %d", status)
	}
	status, _ = post(t, c, s.URL+"/panel/check-ins", url.Values{"csrf": {token}, "hour": {"10"}, "quiet_days": {"2"}, "stop_days": {"5"}, "threshold": {"2"}})
	if status != http.StatusBadRequest {
		t.Fatal("a threshold over 1")
	}
	_, body = post(t, c, s.URL+"/panel/check-ins", url.Values{"csrf": {token}, "hour": {"20", "8"}, "quiet_days": {"3"}, "stop_days": {"0"}, "gate": {"on"}, "threshold": {"0,25"}})
	if !strings.Contains(body, "Check-ins saved") || strings.Count(body, " checked") != 3 || !strings.Contains(body, `name="threshold" value="0.25"`) ||
		!strings.Contains(body, "data-quiet>20:00<") {
		t.Fatalf("saved plan: %s", body)
	}

	// The gate model can't move to an OpenAI-compatible provider
	_, page = get(t, c, s.URL+"/panel/ai")
	post(t, c, s.URL+"/panel/ai/providers", url.Values{"csrf": {token}, "name": {"GLM"}, "kind": {"openai"}, "base_url": {"https://api.z.ai/api/paas/v4"}, "key": {"k"}})
	status, body = post(t, c, s.URL+"/panel/ai/roles", url.Values{"csrf": {token}, "provider_check_in_gate": {"1"}, "model_check_in_gate": {"glm-5.2"}})
	if status != http.StatusBadRequest || !strings.Contains(body, "only OpenRouter serves decision models") {
		t.Fatalf("gate on GLM: %d", status)
	}
}
