package web

import (
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"dasyra/internal/app/tool"
)

const shopPage = `<title>Cars</title><h1>Cars for sale</h1>
<form action="/results"><label>Make <select name=make><option value="">Any</option><option value=bmw>BMW</option></select></label>
<input name=price placeholder="Price to"><button>Show</button></form>
<div id=menu style="cursor:pointer" onclick="list.hidden = false">More filters</div><div id=list hidden>Only automatic</div>
<a href="/car/1" target=_blank><span>BMW 320d</span> <b>45 000</b></a>
<input type=email placeholder="Your email"><textarea placeholder="Message"></textarea>
<div style="position:relative"><input disabled placeholder="From"><button style="position:absolute;inset:0" onclick="picker.hidden = false"></button></div>
<div role=button onclick="target.hidden = false"><p>To</p><input disabled placeholder="Destination" style="pointer-events:none"></div><p id=target hidden>Pick a target</p>
<p id=picker hidden>Pick a station</p><button disabled>Sold out</button>
<form><input type=password><button>Sign in</button></form><p style="display:none">Secret</p>`

func element(t *testing.T, v tool.View, pattern string) int {
	t.Helper()
	m := regexp.MustCompile(`\[(\d+) ` + pattern).FindStringSubmatch(v.Text)
	if m == nil {
		t.Fatalf("no %s in\n%s", pattern, v.Text)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// Needs a real Chrome, see TestRealBrowser
func TestTab(t *testing.T) {
	if os.Getenv("BROWSER_URL") == "" {
		t.Skip("BROWSER_URL is not set")
	}
	t.Parallel()
	site := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		filler := "<p>" + strings.Repeat("Some text. ", 60) + "</p>"
		switch r.URL.Path {
		case "/":
			io.WriteString(w, shopPage+filler)
		case "/results":
			io.WriteString(w, "<p>Found "+r.URL.RawQuery+"</p>"+filler)
		case "/car/1":
			io.WriteString(w, "<p>Mileage 100 000 km</p>"+filler)
		}
	})
	b := NewBrowser(os.Getenv("BROWSER_URL"), "host.docker.internal:18084", "127.0.0.1:18084", quiet)
	b.allowPrivate = true
	opened, err := b.NewTab(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()

	page, err := opened.Open(site + "/")
	if err != nil || strings.Contains(page.Text, "Secret") || page.Title != "Cars" {
		t.Fatalf("%+v %v", page, err)
	}
	for _, closed := range []string{`field "Your email"`, `field "Message"`, `field ""`} {
		if _, err := opened.Type(element(t, page, closed), "x", false); err == nil {
			t.Errorf("%s must be refused", closed)
		}
	}
	if _, err := opened.Click(element(t, page, `button "Sign in"`)); err == nil {
		t.Error("signing in must be refused")
	}
	if v, err := opened.Click(element(t, page, `button "More filters"`)); err != nil || !strings.Contains(v.Text, "Only automatic") {
		t.Errorf("menu: %v %s", err, v.Text)
	}
	if v, err := opened.Click(element(t, page, `field "From"`)); err != nil || !strings.Contains(v.Text, "Pick a station") {
		t.Errorf("a field under a button: %v %s", err, v.Text)
	}
	if v, err := opened.Click(element(t, page, `field "Destination"`)); err != nil || !strings.Contains(v.Text, "Pick a target") {
		t.Errorf("a field inside a button: %v %s", err, v.Text)
	}
	if _, err := opened.Click(element(t, page, `button "Sold out"`)); err == nil {
		t.Error("a disabled button must be refused")
	}
	if v, err := opened.Choose(element(t, page, `select`), "bmw"); err != nil || !strings.Contains(v.Text, `= "BMW" of`) {
		t.Errorf("select: %v %s", err, v.Text)
	}
	if v, err := opened.Type(element(t, page, `field "Price to"`), "50000", true); err != nil || !strings.Contains(v.Text, "Found make=bmw&price=50000") {
		t.Errorf("search: %v %s", err, v.Text)
	}
	page, _ = opened.Open(site + "/")
	if v, err := opened.Click(element(t, page, `link /car/1`)); err != nil || !strings.HasSuffix(v.URL, "/car/1") || !strings.Contains(v.Text, "Mileage") {
		t.Errorf("a link to a new tab: %v %+v", err, v)
	}
	if _, err := opened.Open("file:///etc/passwd"); err == nil {
		t.Error("files must be refused")
	}
}
