package httpd

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"dasyra/internal/arch/sqlite"
	"dasyra/internal/dom"
)

// The users page: who has access, turning a user off and back on, and invite links for new ones.

type usersView struct {
	page
	People, Off []personRow
	Open, Used  []inviteRow
	Total       float64 // spend of the last 30 days
}

type inviteRow struct {
	dom.Invite
	Link string // t.me link, or the /start command when the bot name is unknown
	User string // who used it
}

var usersNotices = map[string]string{"invite": "Invite created: send the link to the person, it works once.",
	"revoked": "Invite revoked.", "off": "Access turned off: Dasyra no longer answers or writes to this user, their data is kept.",
	"on": "Access is back: Dasyra answers this user again, check-ins resume."}

func (a *Admin) usersPage(w http.ResponseWriter, r *http.Request, sess *session) {
	a.renderUsers(w, r, sess, http.StatusOK, usersNotices[r.URL.Query().Get("saved")], "")
}

// personRow is one user with what the owner decides by: when they last wrote, what check-ins they get, what they cost.
type personRow struct {
	*dom.User
	Label    string
	Activity sqlite.Activity
	CheckIns checkInState
	Cost     float64
	ListCost float64 // of the subscription calls, at the API's prices
	Replies  int
}

func (p personRow) Owner() bool { return p.ID == dom.OwnerID }

// people lists all users, those turned off apart.
func (a *Admin) people(ctx context.Context, plan dom.CheckInPlan) (on, off []personRow, err error) {
	from := periodStart(defaultPeriod)
	users, e0 := a.Users.All(ctx)
	activity, e1 := a.Report.Activity(ctx)
	costs, e2 := a.Report.Grouped(ctx, "user", sqlite.Filter{From: from})
	replies, e3 := a.Report.RepliesByUser(ctx, sqlite.Filter{From: from})
	if err := firstErr(e0, e1, e2, e3); err != nil {
		return nil, nil, err
	}
	cost := map[int64]sqlite.Totals{}
	for _, g := range costs {
		cost[g.UserID] = g.Totals
	}
	for _, u := range users {
		act := activity[u.ID]
		row := personRow{User: u, Label: nameOr(u.Name), Activity: act, CheckIns: checkInsOf(u, act, plan, time.Now()), Cost: cost[u.ID].Cost, ListCost: cost[u.ID].ListCost, Replies: replies[u.ID]}
		if u.Disabled() {
			off = append(off, row)
		} else {
			on = append(on, row)
		}
	}
	return on, off, nil
}

func (a *Admin) renderUsers(w http.ResponseWriter, r *http.Request, sess *session, status int, notice, problem string) {
	ctx := r.Context()
	plan, err := a.Plans.CheckInPlan(ctx)
	on, off, err2 := a.people(ctx, plan)
	invites, err3 := a.Invites.All(ctx)
	if err = firstErr(err, err2, err3); err != nil {
		a.fail(w, err)
		return
	}
	names := map[int64]string{}
	total := 0.0
	for _, p := range slices.Concat(on, off) {
		names[p.ID], total = p.Label, total+p.Cost
	}
	bot := ""
	if a.BotName != nil {
		bot, _ = a.BotName(ctx)
	}
	v := usersView{page: page{Title: "People", Nav: "people", CSRF: sess.csrf, Notice: notice, Error: problem}, People: on, Off: off, Total: total}
	for _, i := range invites {
		row := inviteRow{Invite: i, Link: "/start " + i.Code, User: names[i.UserID]}
		if bot != "" {
			row.Link = "https://t.me/" + bot + "?start=" + i.Code
		}
		if i.Used() {
			v.Used = append(v.Used, row)
		} else {
			v.Open = append(v.Open, row)
		}
	}
	a.render(w, "users", status, v)
}

func (a *Admin) createInvite(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderUsers(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	if err := a.Invites.Create(r.Context(), dom.NewInviteCode(), strings.TrimSpace(r.PostFormValue("note"))); err != nil {
		a.fail(w, err)
		return
	}
	http.Redirect(w, r, "/panel/users?saved=invite", http.StatusFound)
}

func (a *Admin) revokeInvite(w http.ResponseWriter, r *http.Request, sess *session) {
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderUsers(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	if err := a.Invites.Revoke(r.Context(), r.PostFormValue("code")); err != nil {
		a.fail(w, err)
		return
	}
	http.Redirect(w, r, "/panel/users?saved=revoked", http.StatusFound)
}

// setAccess turns a user off (access=off) or back on; the owner can't be turned off.
func (a *Admin) setAccess(w http.ResponseWriter, r *http.Request, sess *session) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if !sess.validCSRF(r.PostFormValue("csrf")) {
		a.renderUsers(w, r, sess, http.StatusForbidden, "", "The form has expired, please try again.")
		return
	}
	if u, err := a.Users.Get(r.Context(), id); err != nil || u == nil {
		http.NotFound(w, r)
		return
	}
	off := r.PostFormValue("access") == "off"
	if off && id == dom.OwnerID {
		a.renderUsers(w, r, sess, http.StatusBadRequest, "", "The owner cannot be turned off.")
		return
	}
	var at time.Time
	if off {
		at = time.Now()
	}
	if err := a.Users.SetDisabled(r.Context(), id, at); err != nil {
		a.fail(w, err)
		return
	}
	a.Log.Info("User access changed", "user_id", id, "off", off)
	saved := "on"
	if off {
		saved = "off"
	}
	back := "/panel/users"
	if r.PostFormValue("back") == "user" {
		back += "/" + strconv.FormatInt(id, 10)
	}
	http.Redirect(w, r, back+"?saved="+saved, http.StatusFound)
}
