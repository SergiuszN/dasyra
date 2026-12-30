package httpd

import (
	"fmt"
	"html/template"
	"math"
	"strings"
	"time"
)

// page is what the layout of every page needs.
type page struct {
	Title, Nav, CSRF string // Nav is the open section
	Notice, Error    string
}

type loginView struct {
	CSRF, Next string // Next is the page to open after the login
	Configured bool
	Error      string
}

var purposes = map[string]string{
	"chat":           "Chat replies",
	"check_in":       "Check-ins",
	"check_in_gate":  "Check-in gate",
	"reminder":       "Reminders and digests",
	"reflection":     "Nightly reflection",
	"web_search":     "Web search: answer synthesis",
	"text_reader":    "Reading pages and files",
	"transcription":  "Voice transcription",
	"other":          "Other",
	"embedding":      "Embeddings for search by meaning",
	"expert":         "Expert answers",
	"browser":        "Browser tasks",
	"browser_expert": "Browser tasks: careful choice",
}

func purposeLabel(p string) string {
	if label, ok := purposes[p]; ok {
		return label
	}
	return p
}

// modelLabel drops the provider prefix, it only widens the table.
func modelLabel(m string) string {
	_, name, found := strings.Cut(m, "/")
	if !found {
		return m
	}
	return name
}

// ago says how long ago t was, in days once it is not today.
func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	since := time.Since(t)
	days := int(math.Round(midnight(time.Now()).Sub(midnight(t)).Hours() / 24))
	switch {
	case since < time.Minute:
		return "just now"
	case since < time.Hour:
		return fmt.Sprintf("%d min ago", int(since.Minutes()))
	case days == 0:
		return fmt.Sprintf("%d h ago", int(since.Hours()))
	case days == 1:
		return "yesterday"
	}
	return fmt.Sprintf("%d days ago", days)
}

func nameOr(name string) string {
	if name == "" {
		return "No name"
	}
	return name
}

// accessForm is the button turning a user off or on; Back is the page to return to, list or user.
type accessForm struct {
	ID               int64
	Name, CSRF, Back string
	Off              bool
}

// priceFields are the inputs of the n-th price of a form; Both shows the fields of either unit, to choose from.
type priceFields struct {
	N    int
	Row  priceRow
	Both bool
}

var funcs = template.FuncMap{
	"money":     money,
	"tokens":    tokens,
	"percent":   percent,
	"num":       func(n int) string { return fixed(float64(n), 0) },
	"minutes":   minutes,
	"count":     count,
	"priceForm": func(n int, row priceRow, both bool) priceFields { return priceFields{n, row, both} },
	"per":       func(cost float64, n int) string { return money(cost / float64(n)) },
	"stamp":     stamp,
	"ago":       ago,
	"limit":     limitLine,
	"clock":     func(t time.Time) string { return t.In(time.Local).Format("15:04") },
	"access": func(p personRow, csrf, back string) accessForm {
		return accessForm{p.ID, p.Label, csrf, back, p.Disabled()}
	},
	"date":  func(t time.Time) string { return t.Format("2 Jan 2006") },
	"asset": func(name string) string { return "/panel/static/" + name + "?v=" + assetsVersion },
	"float": func(n int) float64 { return float64(n) },
}

// money keeps fractions of a cent visible: transcription and page reading must not look free.
func money(usd float64) string {
	switch a := math.Abs(usd); {
	case a >= 10:
		return "$" + fixed(usd, 2)
	case a >= 0.01 || usd == 0:
		return "$" + fixed(usd, 4)
	}
	return "$" + fixed(usd, 6)
}

func tokens(n int) string {
	switch c := float64(n); {
	case c >= 1_000_000:
		return fixed(c/1_000_000, 2) + "M"
	case c >= 10_000:
		return fixed(c/1_000, 1) + "k"
	}
	return fixed(float64(n), 0)
}

func percent(part, total float64) string {
	if total <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", math.Round(part/total*100))
}

func minutes(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	return fixed(seconds/60, 1) + " min"
}

// stamp shows a stored server time as "9 Oct 14:30".
func stamp(s string) string {
	t, err := time.Parse("2006-01-02 15:04:05", s)
	if err != nil {
		return ""
	}
	return t.Format("2 Jan 15:04")
}

// fixed is number_format with a space as the thousands separator.
func fixed(v float64, decimals int) string {
	s := fmt.Sprintf("%.*f", decimals, math.Abs(v))
	whole, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	if v < 0 && strings.Trim(s, "0.") != "" {
		b.WriteByte('-')
	}
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	if frac != "" {
		b.WriteByte('.')
		b.WriteString(frac)
	}
	return b.String()
}
