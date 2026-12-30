package tool

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"

	"dasyra/internal/app/llm"
)

const WebFetchName = "web_fetch"

// WebFetch answers a question about a page, going as far as it takes: a plain request, a real browser when the site
// refuses it (both in Pages), and working through the site when the answer is a few clicks away.
type WebFetch struct {
	Pages    PageReader
	Reader   TextReader
	Browsing *Browsing // nil: pages are only read
	Log      *slog.Logger
}

func (t WebFetch) Spec() llm.Tool {
	about := "Read a web page or an online PDF and answer a question about it. Shops and stats sites often block bots or build their tables with JavaScript, so the page comes back empty or without the numbers: for prices, stats, rates or game meta look for a public JSON API (fetch_json) instead of reading such pages."
	if t.Browsing != nil {
		about = "Read a web page or an online PDF and answer a question about it. The answer may also be behind the site's own search, filters, dates or lists (listings, shops, timetables, tickets): give the site's page and a question with all the criteria, it is worked through for you, which takes a few minutes. Never make up filter parameters in the URL, sites silently ignore wrong ones: put the criteria in the question. No logins, orders or messages. For stats, rates or game meta a public JSON API (fetch_json) is more exact."
	}
	return Spec(WebFetchName, about+" A source that gives nothing is not retried: find another route, and tell the user about it once.",
		Str("url", "Page URL").Required(),
		Str("question", "What to find on the page").Required(),
	)
}

func (t WebFetch) Run(ctx context.Context, s *Session, a Args) (string, error) {
	address := a.String("url")
	if address == "" {
		return "Error: URL is required to fetch web content.", nil
	}

	page, err := t.Pages.Read(ctx, address)
	switch {
	case errors.Is(err, ErrNotPublic):
		return "Error: only public http(s) URLs are allowed.", nil
	case page.Text == "" && page.Document:
		return "Error: this PDF has no text layer (a scan or images), it can't be read.", nil
	case page.Text == "":
		t.Log.Error("Failed to fetch web content", "url", address, "error", err)
		// Luna kept retrying the same blocked shops and stats sites every day
		return "Error: Unable to fetch content from the provided URL: " + reason(err) + `. The site likely blocks bots: do not retry it, try another source or a public API through fetch_json. If it is a source of a recurring task, note it in the "skill" memory of that task.`, nil
	}

	// Raw pages never go to Dasyra, without a question the page gets summarized
	if page.Document {
		return t.Reader.Answer(ctx, page.Text, a.String("question"), documentLimit, "document"), nil
	}
	question := a.String("question")
	if t.Browsing == nil || question == "" || !t.Browsing.Allowed(s) {
		return t.Reader.Answer(ctx, page.withAddress(), question, pageLimit, "page"), nil
	}
	answer, browse, careful := t.Reader.AnswerOrBrowse(ctx, page, question)
	if browse {
		if answer = t.Browsing.Do(ctx, s, address, question, careful); answer == "" {
			answer = t.Reader.Answer(ctx, page.withAddress(), question, pageLimit, "page")
		}
	}
	return answer, nil
}

// reason names what went wrong without the URL: left without it, the model made up an HTTP status for the user.
func reason(err error) string {
	if err == nil {
		return "the page has no text"
	}
	text := err.Error()
	var request *url.Error
	if errors.As(err, &request) {
		cause := request.Err.Error()
		if request.Timeout() {
			cause = "the site did not answer in time"
		}
		text = strings.Replace(text, request.Error(), cause, 1)
	}
	return text
}
