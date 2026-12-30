package web

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"dasyra/internal/app/tool"
)

const (
	maxPageBytes = 20_000_000
	acceptHTML   = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
	silenceLimit = 12 * time.Second // some sites leave a bot without an answer instead of refusing it
	thinPage     = 500              // characters: a page with less text is likely built by JavaScript
)

// Renderer opens a page in a real browser and returns its visible text and the address it ended up at.
type Renderer interface {
	Render(ctx context.Context, url string) (text, address string, err error)
}

// Pages reads web pages and online PDFs as plain text: a plain request first, the browser when that is not enough.
type Pages struct {
	PDF     tool.PDFText
	Browser Renderer // nil without one
	Log     *slog.Logger
	client  *http.Client
}

// NewPages reads only public addresses unless allowPrivate (tests against local servers).
func NewPages(pdf tool.PDFText, browser Renderer, allowPrivate bool, log *slog.Logger) *Pages {
	client := newClient(30*time.Second, allowPrivate, true)
	client.Transport.(*http.Transport).ResponseHeaderTimeout = silenceLimit
	return &Pages{PDF: pdf, Browser: browser, Log: log, client: client}
}

// Read opens the page in the browser when the site refused the plain request or sent almost no text.
func (p *Pages) Read(ctx context.Context, raw string) (tool.Page, error) {
	u, err := checkURL(raw)
	if err != nil {
		return tool.Page{}, err
	}
	page, isHTML, err := p.fetch(ctx, u.String())
	thin := isHTML && utf8.RuneCountInString(page.Text) < thinPage
	if p.Browser == nil || !(refused(err) || thin) {
		return page, err
	}

	text, address, renderErr := p.Browser.Render(ctx, u.String())
	if renderErr != nil {
		p.Log.Warn("Browser could not read the page", "url", raw, "error", renderErr)
		if page.Text == "" {
			err = fmt.Errorf("%w; in a browser: %w", cmp.Or(err, errEmpty), renderErr)
		}
		return page, err
	}
	if len(text) <= len(page.Text) {
		return page, err
	}
	p.Log.Info("Page read in the browser", "url", raw, "plain_error", err, "chars", utf8.RuneCountInString(text))
	return tool.Page{URL: address, Text: text}, nil
}

var errEmpty = errors.New("the page has no text")

// refused tells a site that turned the request away, or never answered it, from a page that does not exist.
func refused(err error) bool {
	var network net.Error
	var connecting *net.OpError
	if errors.As(err, &network) && network.Timeout() {
		return !errors.As(err, &connecting) || connecting.Op != "dial" // the browser would not connect either
	}
	var status *statusError
	return errors.As(err, &status) && status.code != http.StatusNotFound && status.code != http.StatusGone
}

func (p *Pages) fetch(ctx context.Context, url string) (page tool.Page, isHTML bool, err error) {
	body, contentType, address, err := get(ctx, p.client, url, acceptHTML, maxPageBytes)
	if err != nil {
		return tool.Page{}, false, err
	}

	if strings.Contains(contentType, "pdf") || isPDF(body) {
		return tool.Page{URL: address, Text: p.PDF.Extract(ctx, body), Document: true}, false, nil
	}
	// Other binaries turn into garbage after stripping tags and their invalid UTF-8 breaks the prompt
	if contentType != "" && !readable(contentType) {
		return tool.Page{}, false, fmt.Errorf("not a text page: %s", contentType)
	}
	return tool.Page{URL: address, Text: minimize(string(body))}, contentType == "" || strings.Contains(contentType, "html"), nil
}

func readable(contentType string) bool {
	return strings.Contains(contentType, "html") || strings.HasPrefix(contentType, "text/") ||
		strings.Contains(contentType, "json") || strings.Contains(contentType, "xml")
}

func isPDF(data []byte) bool {
	head := data[:min(len(data), 1024)]
	return bytes.HasPrefix(bytes.TrimLeft(head, " \t\r\n\x00\x0b"), []byte("%PDF"))
}

var errTooLarge = errors.New("response is too large")

// get downloads at most limit bytes; a non-2xx status is an error.
func get(ctx context.Context, client *http.Client, url, accept string, limit int64) (body []byte, contentType, address string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", "", err
	}
	req.Header.Set("User-Agent", browserAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", "", &statusError{resp.StatusCode}
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, "", "", err
	}
	if int64(len(body)) > limit {
		return nil, "", "", errTooLarge
	}
	return body, strings.ToLower(resp.Header.Get("Content-Type")), resp.Request.URL.String(), nil
}

type statusError struct{ code int }

func (e *statusError) Error() string {
	if e.code >= 300 && e.code < 400 {
		return fmt.Sprintf("HTTP %d redirect, use the final URL", e.code)
	}
	return fmt.Sprintf("HTTP %d", e.code)
}
