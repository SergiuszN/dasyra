package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

const (
	browserTabs   = 2 // at once, across all users: each one is a whole page in memory
	renderTimeout = 25 * time.Second
	settleLimit   = 15 * time.Second // then the page is read as it is
	settleStep    = 500 * time.Millisecond
	openLimit     = 20 * time.Second // until the site starts to answer
	stepLimit     = 5 * time.Second  // one look at the page
	enoughText    = 60_000           // characters: the reader takes no more of a page, an endless feed stops here

	// Goes down screen by screen, since lists and reviews often load only when they come into view
	scrollAndRead = `(async () => {
		const bottom = () => scrollY + innerHeight >= document.documentElement.scrollHeight - 2
		for (let i = 0; i < 10 && !bottom(); i++) {
			scrollBy({top: innerHeight, behavior: "instant"})
			await new Promise(done => setTimeout(done, 50))
		}
		return {text: document.body ? document.body.innerText : "", bottom: bottom()}
	})()`
)

// Browser reads pages in a headless Chrome running in its own container, reached over the DevTools protocol.
// Render reads one page, NewTab (surf.go) gives a tab to work in. Each gets a fresh profile, closed with it.
type Browser struct {
	URL    string // DevTools address, http://browser:9222
	Proxy  string // our proxy as the browser sees it
	Listen string // where that proxy listens
	Log    *slog.Logger

	allowPrivate bool // tests against local servers
	reading      chan struct{}
	surfing      chan struct{}
	start        sync.Once
}

func NewBrowser(url, proxy, listen string, log *slog.Logger) *Browser {
	return &Browser{URL: url, Proxy: proxy, Listen: listen, Log: log, reading: make(chan struct{}, browserTabs), surfing: make(chan struct{}, surfTabs)}
}

// Render returns the visible text of the page once it stops changing.
func (b *Browser) Render(ctx context.Context, url string) (text, address string, err error) {
	tab, closeTab, err := b.open(ctx, b.reading, renderTimeout)
	if err != nil {
		return "", "", err
	}
	defer closeTab()
	var status lastStatus
	if err := prepare(tab, &status); err != nil {
		return "", "", err
	}
	if err := navigate(tab, url, &status); err != nil {
		return "", "", err
	}

	text = settle(tab, &status)
	if code := status.get(); code >= 400 {
		return "", "", &statusError{code}
	}
	if text == "" {
		return "", "", errors.New("the page is empty in the browser too")
	}
	if err := within(tab, stepLimit, chromedp.Location(&address)); err != nil {
		address = url
	}
	return text, address, tab.Err()
}

// open waits for a free slot and starts a tab with a fresh profile, closeTab ends both.
func (b *Browser) open(ctx context.Context, slots chan struct{}, limit time.Duration) (tab context.Context, closeTab func(), err error) {
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	b.start.Do(b.serveProxy)

	quiet := func(string, ...any) {} // the protocol library is older than Chrome and logs every event it doesn't know
	limited, cancelLimit := context.WithTimeout(ctx, limit)
	remote, cancelRemote := chromedp.NewRemoteAllocator(limited, b.URL)
	// The tab lives in its own profile, which Chrome drops together with the tab when the connection ends, whatever
	// the reason: nothing piles up in a browser that runs for weeks
	tab, cancelTab := chromedp.NewContext(remote, chromedp.WithLogf(quiet), chromedp.WithErrorf(quiet), chromedp.WithNewBrowserContext(func(p *target.CreateBrowserContextParams) *target.CreateBrowserContextParams {
		// Chrome skips the proxy for localhost unless told otherwise
		return p.WithProxyServer("http://" + b.Proxy).WithProxyBypassList("<-loopback>").WithDisposeOnDetach(true)
	}))
	closeTab = func() {
		cancelTab()
		cancelRemote()
		cancelLimit()
		<-slots
	}
	if err := chromedp.Run(tab); err != nil {
		closeTab()
		return nil, nil, fmt.Errorf("browser is unavailable: %w", err)
	}
	return tab, closeTab, nil
}

func prepare(tab context.Context, status *lastStatus) error {
	chromedp.ListenTarget(tab, status.listen)
	chromedp.ListenTarget(tab, func(event any) {
		// An alert freezes the page until it is closed
		if _, ok := event.(*page.EventJavascriptDialogOpening); ok {
			go chromedp.Run(tab, page.HandleJavaScriptDialog(false))
		}
	})
	return chromedp.Run(tab, network.Enable(), chromedp.ActionFunc(func(ctx context.Context) error {
		// Sites turn away the "HeadlessChrome" name before looking at anything else
		_, _, _, agent, _, err := cdpbrowser.GetVersion().Do(ctx)
		if err != nil {
			return err
		}
		return emulation.SetUserAgentOverride(strings.Replace(agent, "HeadlessChrome", "Chrome", 1)).Do(ctx)
	}))
}

// within runs actions with a limit of their own: a page that navigates away at the wrong moment never answers.
func within(tab context.Context, limit time.Duration, actions ...chromedp.Action) error {
	ctx, cancel := context.WithTimeout(tab, limit)
	defer cancel()
	return chromedp.Run(ctx, actions...)
}

func navigate(tab context.Context, url string, status *lastStatus) error {
	return within(tab, openLimit, chromedp.ActionFunc(func(ctx context.Context) error {
		frame, _, failed, err := page.Navigate(url).Do(ctx)
		if err == nil && failed != "" {
			err = errors.New(failed)
		}
		status.setFrame(string(frame))
		return err
	}))
}

// settle scrolls down until the page has text and stops growing. The load event is no use here: scripts fill the page
// after it, and with ads it may never come. A refusal (4xx) may still turn into the page once the site has checked
// the browser, a server error won't.
func settle(tab context.Context, status *lastStatus) string {
	var text, last string
	for deadline := time.Now().Add(settleLimit); time.Now().Before(deadline) && tab.Err() == nil && status.get() < 500; {
		var seen struct {
			Text   string
			Bottom bool
		}
		// Fails while the page navigates away, e.g. after a check of the browser
		if err := within(tab, stepLimit, chromedp.Sleep(settleStep), chromedp.Evaluate(scrollAndRead, &seen, awaitPromise)); err != nil {
			continue
		}
		now := strings.TrimSpace(seen.Text)
		if len(now) >= thinPage && now == last && seen.Bottom || utf8.RuneCountInString(now) >= enoughText {
			text = longer(now, text)
			break
		}
		// Some long lists drop the rows scrolled past, so the fullest view is kept
		last, text = now, longer(now, text)
	}
	return cleanPDFText(text)
}

func longer(a, b string) string {
	if len(a) >= len(b) {
		return a
	}
	return b
}

func awaitPromise(p *runtime.EvaluateParams) *runtime.EvaluateParams { return p.WithAwaitPromise(true) }

// serveProxy starts the browser's way out. A taken port means another dasyra process (serve, next to a one-off
// command) already runs the same proxy.
func (b *Browser) serveProxy() {
	listener, err := net.Listen("tcp", b.Listen)
	if errors.Is(err, syscall.EADDRINUSE) {
		return
	}
	if err != nil {
		b.Log.Error("Browser proxy failed to start", "error", err)
		return
	}
	server := &http.Server{Handler: newProxy(b.allowPrivate), ReadHeaderTimeout: 10 * time.Second}
	go server.Serve(listener)
}

// lastStatus is the HTTP status of the page itself, the last one when it reloads.
type lastStatus struct {
	mu      sync.Mutex
	frame   string
	byFrame map[string]int
}

func (s *lastStatus) listen(event any) {
	e, ok := event.(*network.EventResponseReceived)
	if !ok || e.Type != network.ResourceTypeDocument {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byFrame == nil {
		s.byFrame = map[string]int{}
	}
	s.byFrame[string(e.FrameID)] = int(e.Response.Status)
}

func (s *lastStatus) setFrame(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frame = id
}

func (s *lastStatus) get() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byFrame[s.frame]
}
