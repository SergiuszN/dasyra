package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"dasyra/internal/app/tool"
)

type fakeBrowser struct {
	text  string
	err   error
	calls int
}

func (f *fakeBrowser) Render(_ context.Context, url string) (string, string, error) {
	f.calls++
	return f.text, url, f.err
}

func TestBrowserIsAskedOnlyWhenThePlainPageIsNotEnough(t *testing.T) {
	long := strings.Repeat("A long article. ", 50)
	site := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/blocked":
			w.WriteHeader(http.StatusForbidden)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/gone":
			w.WriteHeader(http.StatusGone)
		case "/article":
			io.WriteString(w, "<p>"+long+"</p>")
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"a":1}`)
		case "/empty":
			io.WriteString(w, "<div id=app></div>")
		case "/short":
			io.WriteString(w, "<p>Closed on Monday</p>")
		}
	})
	down := errors.New("down")
	cases := []struct {
		path    string
		browser fakeBrowser
		want    string
		calls   int
	}{
		{path: "/blocked", browser: fakeBrowser{text: "rendered"}, want: "rendered", calls: 1},
		{path: "/blocked", browser: fakeBrowser{err: down}, want: "", calls: 1},
		{path: "/missing", browser: fakeBrowser{text: "rendered"}, want: ""},
		{path: "/gone", browser: fakeBrowser{text: "rendered"}, want: ""},
		{path: "/article", browser: fakeBrowser{text: "rendered"}, want: strings.TrimSpace(long)},
		{path: "/json", browser: fakeBrowser{text: "rendered"}, want: `{"a":1}`},
		{path: "/empty", browser: fakeBrowser{text: "rendered"}, want: "rendered", calls: 1},
		{path: "/short", browser: fakeBrowser{text: "Closed"}, want: "Closed on Monday", calls: 1},
		{path: "/short", browser: fakeBrowser{err: down}, want: "Closed on Monday", calls: 1},
	}
	for _, c := range cases {
		page, err := NewPages(PDF{}, &c.browser, true, quiet).Read(ctx, site+c.path)
		if page.Text != c.want || c.browser.calls != c.calls || (c.want == "") != (err != nil) {
			t.Errorf("%s: got %q, %d calls, %v", c.path, page.Text, c.browser.calls, err)
		}
	}
}

func TestSilentSiteGoesToTheBrowser(t *testing.T) {
	release := make(chan struct{})
	site := serve(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // before the server closes
	read := func(b *fakeBrowser) (tool.Page, error) {
		p := NewPages(PDF{}, b, true, quiet)
		p.client.Transport.(*http.Transport).ResponseHeaderTimeout = 50 * time.Millisecond
		return p.Read(ctx, site)
	}
	if page, err := read(&fakeBrowser{text: "rendered"}); err != nil || page.Text != "rendered" {
		t.Errorf("got %+v %v", page, err)
	}
	if _, err := read(&fakeBrowser{err: &statusError{403}}); err == nil || !strings.Contains(err.Error(), "in a browser: HTTP 403") {
		t.Errorf("both reasons must be named: %v", err)
	}
}

func proxied(t *testing.T, allowPrivate bool) *http.Client {
	srv := httptest.NewServer(newProxy(allowPrivate))
	t.Cleanup(srv.Close)
	address, _ := url.Parse(srv.URL)
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(address)}}
}

func TestProxyPassesPagesThrough(t *testing.T) {
	hello := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello") })
	secure := httptest.NewTLSServer(hello)
	defer secure.Close()
	client := proxied(t, true)
	client.Transport.(*http.Transport).TLSClientConfig = secure.Client().Transport.(*http.Transport).TLSClientConfig
	for _, address := range []string{serve(t, hello), secure.URL} {
		resp, err := client.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "hello" {
			t.Errorf("%s: got %d %q", address, resp.StatusCode, body)
		}
	}
}

func TestProxyRefusesInternalAddresses(t *testing.T) {
	reached := false
	secret := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true })
	secure := httptest.NewTLSServer(secret)
	defer secure.Close()
	client := proxied(t, false)
	if resp, err := client.Get(serve(t, secret)); err != nil || resp.StatusCode != http.StatusBadGateway {
		t.Errorf("http: got %v %v", resp, err)
	}
	if _, err := client.Get(secure.URL); err == nil {
		t.Error("https: the tunnel must be refused")
	}
	if reached {
		t.Error("the internal server was reached")
	}
}

// With a real Chrome: `make up`, then BROWSER_URL=http://localhost:9222 go test ./internal/arch/web
func TestRealBrowser(t *testing.T) {
	address := os.Getenv("BROWSER_URL")
	if address == "" {
		t.Skip("BROWSER_URL is not set")
	}
	text := strings.Repeat("Filled in by a script. ", 40)
	reached := false
	site := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/":
			io.WriteString(w, `<div id=app></div><script>setTimeout(() => app.innerText = "`+text+`", 1500)</script>`)
		case "/lazy":
			io.WriteString(w, `<p>`+text+`</p><div style="height:5000px"></div><div id=more>.</div><div style="height:5000px"></div>
				<script>new IntersectionObserver(seen => { if (seen[0].isIntersecting) setTimeout(() => more.innerText = "Loaded on scroll", 300) }).observe(more)</script>`)
		case "/blocked":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, text)
		case "/internal":
			reached = true
		}
	})

	open := NewBrowser(address, "host.docker.internal:18081", "127.0.0.1:18081", quiet)
	open.allowPrivate = true
	if got, _, err := open.Render(ctx, site+"/"); err != nil || got != strings.TrimSpace(text) {
		t.Errorf("script page: %q %v", got, err)
	}
	if got, _, err := open.Render(ctx, site+"/lazy"); err != nil || !strings.Contains(got, "Loaded on scroll") {
		t.Errorf("lazy page: %q %v", got, err)
	}
	var status *statusError
	if _, _, err := open.Render(ctx, site+"/blocked"); !errors.As(err, &status) || status.code != http.StatusForbidden {
		t.Errorf("blocked page: %v", err)
	}

	guarded := NewBrowser(address, "host.docker.internal:18082", "127.0.0.1:18082", quiet)
	for _, target := range []string{site + "/internal", "http://127.0.0.1:9222/json/version", "http://localhost:9223/json/version"} {
		if got, _, err := guarded.Render(ctx, target); err == nil {
			t.Errorf("%s must be refused, got %q", target, got)
		}
	}
	if reached {
		t.Error("the internal server was reached")
	}
}

// Needs a real Chrome, see TestRealBrowser
func TestPageThatNeverAnswersDoesNotHang(t *testing.T) {
	address := os.Getenv("BROWSER_URL")
	if address == "" {
		t.Skip("BROWSER_URL is not set")
	}
	site := serve(t, func(w http.ResponseWriter, r *http.Request) {
		// Our script waits on a timer that never fires, as when the page reloads under it
		io.WriteString(w, `<script>window.setTimeout = () => 0</script><p>Text</p><div style="height:9000px"></div>`)
	})
	b := NewBrowser(address, "host.docker.internal:18086", "127.0.0.1:18086", quiet)
	b.allowPrivate = true
	tab, err := b.NewTab(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tab.Close()
	start := time.Now()
	if v, err := tab.Open(site); err != nil || !strings.Contains(v.Text, "Text") {
		t.Errorf("%+v %v", v, err)
	}
	if took := time.Since(start); took > 40*time.Second {
		t.Errorf("took %s", took)
	}
}

// Needs a real Chrome, see TestRealBrowser. Not parallel: it counts the tabs of the whole browser.
func TestTabsAreClosedAlsoWhenTimeRunsOut(t *testing.T) {
	address := os.Getenv("BROWSER_URL")
	if address == "" {
		t.Skip("BROWSER_URL is not set")
	}
	tabs := func() int {
		resp, err := http.Get(address + "/json/list")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return strings.Count(string(body), `"type": "page"`)
	}
	site := serve(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<p>short</p>") })
	b := NewBrowser(address, "host.docker.internal:18085", "127.0.0.1:18085", quiet)
	b.allowPrivate = true
	before := tabs()
	short, cancel := context.WithTimeout(ctx, 2*time.Second) // the page would settle for longer
	defer cancel()
	b.Render(short, site)
	done, err := b.NewTab(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done.Close()
	time.Sleep(time.Second)
	if after := tabs(); after != before {
		t.Errorf("%d tabs before, %d after", before, after)
	}
}
