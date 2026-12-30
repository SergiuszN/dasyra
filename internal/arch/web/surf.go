package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"dasyra/internal/app/tool"
)

const (
	surfTabs    = 2 // apart from the reading tabs: one task keeps its tab for minutes
	surfTimeout = 8 * time.Minute
	actionLimit = 8 * time.Second // how long a page may take to react to a click
	waitTime    = 4 * time.Second
	shortView   = 3000
)

//go:embed surf.js
var snapshotScript string

// Links and scripts that open a new tab stay in this one, the only one we look at.
const oneTab = `window.open = url => { if (url) location.href = url; return window }`

// Every action finds its element by number and answers with "" or why it was refused. Forms that log in or send
// something to people are closed here, not in the prompt: a page can talk the model into anything.
const (
	findElement = `let el = (window.__els || [])[%d]
		if (!el || !el.isConnected) return "this element is no longer on the page, look at the page again"
		el.scrollIntoView({block: "center", behavior: "instant"})`
	clickScript = `(() => { ` + findElement + `
		if (el.disabled) {
			// Some fields are only a picture: the button under or over them opens the real one
			const box = el.getBoundingClientRect(), top = document.elementFromPoint(box.x + box.width / 2, box.y + box.height / 2)
			if (!top || el.contains(top)) return "this element is disabled"
			el = top.closest("a,button,[role=button]") || top
		}
		if (el.type === "file") return "uploading files is not allowed"
		const form = el.form || el.closest("form")
		if (form?.querySelector("input[type=password]") && el.matches("button,input[type=submit],input[type=image]")) return "logging in and signing up are not allowed"
		el.closest("a")?.removeAttribute("target")
		const at = el.getBoundingClientRect(), where = {bubbles: true, cancelable: true, composed: true, view: window, clientX: at.x + at.width / 2, clientY: at.y + at.height / 2}
		for (const type of ["pointerover", "pointerdown", "mousedown", "pointerup", "mouseup"]) el.dispatchEvent(new (type.startsWith("p") ? PointerEvent : MouseEvent)(type, where))
		el.focus?.()
		el.click()
		return ""
	})()`
	focusScript = `(() => { ` + findElement + `
		if (el.disabled) return "this field is disabled, click it first: it may open another one"
		if (!el.matches("input,textarea") && !el.isContentEditable) return "this is not a text field"
		const hints = [el.type, el.inputMode, el.autocomplete, el.name, el.id].join(" ")
		if (/passw|e-?mail|\btel\b|phone|\bcc-|card.?num|cvc|cvv|iban|file/i.test(hints)) return "personal, login and payment fields must stay empty"
		const search = el.type === "search" || /search|query|^q$/i.test(el.name + " " + el.id) || ["combobox", "searchbox"].includes(el.getAttribute("role"))
		if ((el.tagName === "TEXTAREA" || el.isContentEditable) && !search) return "writing messages is not allowed"
		el.focus()
		if (el.select) el.select(); else getSelection().selectAllChildren(el)
		return ""
	})()`
	chooseScript = `(() => { ` + findElement + `
		if (el.tagName !== "SELECT") return "this is not a select, click it instead"
		if (el.disabled) return "this select is disabled"
		const wanted = %s.trim().toLowerCase(), options = [...el.options], text = o => o.text.trim().toLowerCase()
		const option = options.find(o => text(o) === wanted) || options.find(o => text(o).includes(wanted))
		if (!option) return "no such option, there are: " + options.map(o => o.text.trim()).join(" | ").slice(0, 3000)
		el.value = option.value
		option.selected = true
		for (const type of ["input", "change"]) el.dispatchEvent(new Event(type, {bubbles: true}))
		return ""
	})()`
)

// Tab is a browser tab the model works in: a fresh profile without anyone's logins, gone once closed.
type Tab struct {
	ctx    context.Context
	close  func()
	status lastStatus
}

func (b *Browser) NewTab(ctx context.Context) (tool.Tab, error) {
	ctx, closeTab, err := b.open(ctx, b.surfing, surfTimeout)
	if err != nil {
		return nil, err
	}
	t := &Tab{ctx: ctx, close: closeTab}
	if err := prepare(ctx, &t.status); err != nil {
		closeTab()
		return nil, err
	}
	err = chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		_, err := page.AddScriptToEvaluateOnNewDocument(oneTab).Do(ctx)
		return err
	}))
	if err != nil {
		closeTab()
		return nil, err
	}
	return t, nil
}

func (t *Tab) Close() { t.close() }

func (t *Tab) Open(url string) (tool.View, error) {
	u, err := checkURL(url)
	if err != nil {
		return tool.View{}, err
	}
	if err := navigate(t.ctx, u.String(), &t.status); err != nil {
		return tool.View{}, err
	}
	return t.loaded()
}

// loaded reads a new page, scrolled through once so its lists fill up.
func (t *Tab) loaded() (tool.View, error) {
	settle(t.ctx, &t.status)
	if code := t.status.get(); code >= 400 {
		return tool.View{}, &statusError{code}
	}
	view, err := t.look()
	// Only the frame of the page so far: search results come a few seconds later
	if err != nil || len(view.Text) < shortView {
		return t.Wait()
	}
	return view, nil
}

func (t *Tab) Click(n int) (tool.View, error) {
	return t.act(fmt.Sprintf(clickScript, n), nil)
}

func (t *Tab) Type(n int, text string, enter bool) (tool.View, error) {
	return t.act(fmt.Sprintf(focusScript, n), func(ctx context.Context) error {
		if err := input.InsertText(text).Do(ctx); err != nil || !enter {
			return err
		}
		return chromedp.KeyEvent(kb.Enter).Do(ctx)
	})
}

func (t *Tab) Choose(n int, option string) (tool.View, error) {
	quoted, _ := json.Marshal(option)
	return t.act(fmt.Sprintf(chooseScript, n, quoted), nil)
}

// Wait gives a page that is still loading its results a few more seconds.
func (t *Tab) Wait() (tool.View, error) {
	select {
	case <-time.After(waitTime):
	case <-t.ctx.Done():
	}
	return t.look()
}

func (t *Tab) act(script string, then chromedp.ActionFunc) (tool.View, error) {
	before, err := t.look()
	if err != nil {
		return tool.View{}, err
	}
	var refused string
	if err := within(t.ctx, stepLimit, chromedp.Evaluate(script, &refused)); err != nil {
		return tool.View{}, err
	}
	if refused != "" {
		return tool.View{}, errors.New(refused)
	}
	if then != nil {
		if err := within(t.ctx, stepLimit, then); err != nil {
			return tool.View{}, err
		}
	}

	// No scrolling while the page stays the same, it closes open menus
	var last tool.View
	for deadline := time.Now().Add(actionLimit); time.Now().Before(deadline) && t.ctx.Err() == nil; {
		time.Sleep(settleStep)
		now, err := t.look()
		if err != nil {
			continue // it is navigating
		}
		if now.URL != before.URL {
			return t.loaded()
		}
		if now.Text != "" && now.Text == last.Text {
			return now, nil
		}
		last = now
	}
	if last.URL == "" {
		return tool.View{}, errors.New("the page did not load")
	}
	return last, t.ctx.Err()
}

func (t *Tab) look() (tool.View, error) {
	var seen struct {
		URL, Title, Text string
		Loading          bool
	}
	if err := within(t.ctx, stepLimit, chromedp.Evaluate(snapshotScript, &seen)); err != nil {
		return tool.View{}, err
	}
	if seen.Loading {
		return tool.View{}, errors.New("the page is still loading")
	}
	return tool.View{URL: seen.URL, Title: seen.Title, Text: strings.ToValidUTF8(seen.Text, "")}, nil
}
