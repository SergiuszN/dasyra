package httpd

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"dasyra/internal/app/llm"
	"dasyra/internal/arch/sqlite"
	"dasyra/internal/dom"
)

// The check-ins page: at which hours Dasyra writes first, how she backs off from silent users, and the gate
// that asks a decision model before each check-in.

type checkInsView struct {
	page
	Plan      dom.CheckInPlan
	Hours     []hourBox
	QuietHour int
	GateModel string // set on the models page
	Now       int    // the server's hour
	Zone      string
	People    []personRow // what the saved plan means for each user
}

type hourBox struct {
	Hour int
	On   bool
}

// checkInState is what the plan gives one user now.
type checkInState struct {
	Label, Why string
	Quiet      bool // fewer than the plan's hours, or none
}

// checkInsOf explains the rules of app.CheckIns for one user.
func checkInsOf(u *dom.User, act sqlite.Activity, plan dom.CheckInPlan, now time.Time) checkInState {
	silent := now.Sub(act.WroteAt)
	switch {
	case u.Disabled():
		return checkInState{"None", "access is off", true}
	case u.ChatID == 0:
		return checkInState{"None", "no Telegram chat yet", true}
	case len(plan.Hours) == 0:
		return checkInState{"None", "check-ins are turned off", true}
	case !u.HasProfile():
		return checkInState{"One nudge", "still getting to know each other", true}
	case act.WroteAt.IsZero():
		return checkInState{"None", "never wrote", true}
	case plan.StopDays > 0 && silent >= time.Duration(plan.StopDays)*24*time.Hour:
		return checkInState{"Paused", "silent for " + count(plan.StopDays, "day") + " or more, until they write", true}
	case act.Unanswered >= dom.MaxUnansweredCheckIns:
		return checkInState{"Paused", count(act.Unanswered, "check-in") + " unanswered, until they write", true}
	case plan.QuietDays > 0 && silent >= time.Duration(plan.QuietDays)*24*time.Hour:
		return checkInState{"Once a day", fmt.Sprintf("at %02d:00, silent for %s or more", plan.QuietHour(), count(plan.QuietDays, "day")), true}
	}
	return checkInState{Label: "Up to " + strconv.Itoa(len(plan.Hours)) + " a day"}
}

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	if stem, ok := strings.CutSuffix(noun, "y"); ok && noun == "reply" {
		return fixed(float64(n), 0) + " " + stem + "ies"
	}
	return fixed(float64(n), 0) + " " + noun + "s"
}

// nextCheckIn is the next hour of the plan, "" without hours.
func nextCheckIn(plan dom.CheckInPlan, now time.Time) string {
	if len(plan.Hours) == 0 {
		return ""
	}
	for _, h := range plan.Hours {
		if h > now.Hour() {
			return fmt.Sprintf("today at %02d:00", h)
		}
	}
	return fmt.Sprintf("tomorrow at %02d:00", plan.Hours[0])
}

func (a *Admin) checkInsPage(w http.ResponseWriter, r *http.Request, sess *session) {
	plan, err := a.Plans.CheckInPlan(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	notice := ""
	if r.URL.Query().Get("saved") == "1" {
		notice = "Check-ins saved, they apply from the next full hour."
	}
	a.renderCheckIns(w, r, sess, http.StatusOK, plan, notice, "")
}

func (a *Admin) saveCheckIns(w http.ResponseWriter, r *http.Request, sess *session) {
	plan, problem := planFromForm(r)
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		problem = "The form has expired, please try again."
	}
	if problem != "" {
		a.renderCheckIns(w, r, sess, http.StatusBadRequest, plan, "", problem)
		return
	}
	if err := a.Plans.SaveCheckInPlan(r.Context(), plan); err != nil {
		a.fail(w, err)
		return
	}
	http.Redirect(w, r, "/panel/check-ins?saved=1", http.StatusFound)
}

func (a *Admin) renderCheckIns(w http.ResponseWriter, r *http.Request, sess *session, status int, plan dom.CheckInPlan, notice, problem string) {
	roles, err := a.AI.Roles(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	saved, err := a.Plans.CheckInPlan(r.Context())
	people, _, err2 := a.people(r.Context(), saved)
	if err = firstErr(err, err2); err != nil {
		a.fail(w, err)
		return
	}
	now := time.Now()
	v := checkInsView{page: page{Title: "Check-ins", Nav: "checkins", CSRF: sess.csrf, Notice: notice, Error: problem}, Plan: plan, QuietHour: plan.QuietHour(),
		GateModel: llm.CheckInGate.ID, Now: now.Hour(), Zone: now.Location().String(), People: people}
	if m := roles[llm.RoleCheckInGate].Model; m != "" {
		v.GateModel = m
	}
	for h := range 24 {
		v.Hours = append(v.Hours, hourBox{h, slices.Contains(plan.Hours, h)})
	}
	a.render(w, "checkins", status, v)
}

// planFromForm reads the form, the second value is what is wrong with it.
func planFromForm(r *http.Request) (dom.CheckInPlan, string) {
	_ = r.ParseForm()
	plan := dom.CheckInPlan{Hours: []int{}, Gate: r.PostFormValue("gate") == "on"}
	for _, v := range r.PostForm["hour"] {
		h, err := strconv.Atoi(v)
		if err != nil {
			return plan, "Unknown hour."
		}
		plan.Hours = append(plan.Hours, h)
	}
	var e1, e2, e3 error
	plan.QuietDays, e1 = strconv.Atoi(strings.TrimSpace(r.PostFormValue("quiet_days")))
	plan.StopDays, e2 = strconv.Atoi(strings.TrimSpace(r.PostFormValue("stop_days")))
	plan.Threshold, e3 = strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(r.PostFormValue("threshold")), ",", "."), 64)
	if firstErr(e1, e2, e3) != nil {
		return plan, "Days are whole numbers, the threshold a number such as 0.3."
	}
	if problem := plan.Problem(); problem != "" {
		return plan, strings.ToUpper(problem[:1]) + problem[1:]
	}
	return plan, ""
}
