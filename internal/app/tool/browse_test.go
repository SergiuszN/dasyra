package tool_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dasyra/internal/app/llm"
	"dasyra/internal/app/tool"
	"dasyra/internal/dom"
)

type fakeTab struct {
	views  map[string]tool.View
	did    []string
	closed bool
}

func (f *fakeTab) NewTab(context.Context) (tool.Tab, error) { return f, nil }
func (f *fakeTab) see(action string) (tool.View, error) {
	f.did = append(f.did, action)
	if v, ok := f.views[action]; ok {
		return v, nil
	}
	return tool.View{}, errors.New("no such thing")
}
func (f *fakeTab) Open(url string) (tool.View, error)              { return f.see("open " + url) }
func (f *fakeTab) Click(int) (tool.View, error)                    { return f.see("click") }
func (f *fakeTab) Type(_ int, s string, _ bool) (tool.View, error) { return f.see("type " + s) }
func (f *fakeTab) Choose(_ int, option string) (tool.View, error)  { return f.see("choose " + option) }
func (f *fakeTab) Close()                                          { f.closed = true }
func (f *fakeTab) Wait() (tool.View, error)                        { return f.see("wait") }

// surfing calls the given tools one by one, then answers.
type surfing struct {
	calls []llm.ToolCall
	seen  []string
	all   string // every message of the last call
}

func (s *surfing) Chat(_ context.Context, r llm.Request) (llm.Message, error) {
	s.all = ""
	for _, m := range r.Messages {
		s.all += m.Text + "\n"
	}
	s.seen = append(s.seen, r.Messages[len(r.Messages)-1].Text)
	if len(s.calls) == 0 {
		return llm.Message{Role: "assistant", Text: "Found one car"}, nil
	}
	call := s.calls[0]
	s.calls = s.calls[1:]
	return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}}, nil
}

func siteFetch(ai llm.Client, tab *fakeTab) tool.WebFetch {
	return tool.WebFetch{Pages: pages{"https://cars.pl": {Text: "Cars, filters"}}, Reader: tool.TextReader{AI: ai, Log: discard},
		Browsing: &tool.Browsing{Browser: tab, AI: ai, Log: discard}, Log: discard}
}

func TestBrowsingShowsPagesPartsAndChanges(t *testing.T) {
	long := strings.Repeat("a", 16000) + "second part"
	tab := &fakeTab{views: map[string]tool.View{
		"open https://cars.pl": {URL: "https://cars.pl", Title: "Cars", Text: "Header\n[1 button] Filters"},
		"click":                {URL: "https://cars.pl", Text: "Header\n[1 button] Filters\n[2 field \"Price\" = \"\"]"},
		"type 50000":           {URL: "https://cars.pl/?p=50000", Text: long},
	}}
	ai := &surfing{calls: []llm.ToolCall{
		{Name: "click", Arguments: `{"element":1}`}, {Name: "type", Arguments: `{"element":2,"text":"50000","enter":true}`},
		{Name: "read_part", Arguments: `{"part":2}`}, {Name: "choose", Arguments: `{"element":9,"option":"x"}`},
	}}
	got := tool.Browsing{Browser: tab, AI: ai, Log: discard}.Do(ctx, tool.NewSession(&dom.User{ID: 1}), "https://cars.pl", "a car", false)
	if got != "Found one car" || !tab.closed {
		t.Fatalf("got %q, closed %v", got, tab.closed)
	}
	for i, want := range []string{"[1 button] Filters", "new or changed lines:\n[2 field \"Price\" = \"\"]", "Part 1 of 2:\naaa", "Part 2 of 2:\nsecond part", "Error: no such thing"} {
		if !strings.Contains(ai.seen[i], want) {
			t.Errorf("step %d: want %q in %.200q", i, want, ai.seen[i])
		}
	}
}

func TestWebFetchBrowsesOnlyWhenThePageIsNotEnough(t *testing.T) {
	open := map[string]tool.View{"open https://cars.pl": {URL: "https://cars.pl", Text: "Cars"}}
	args := tool.Args{"url": "https://cars.pl", "question": "the best car"}
	cases := []struct {
		name    string
		texts   []string
		views   map[string]tool.View
		want    string
		browses int
		careful bool
	}{
		{"the page answers", []string{"45 000"}, open, "45 000", 0, false},
		{"it takes clicks", []string{"BROWSE", "From the site"}, open, "From the site", 1, false},
		{"a costly choice", []string{"**BROWSE CAREFULLY**", "The best one"}, open, "The best one", 1, true},
		{"the browser is blocked", []string{"BROWSE", "Not on the page"}, nil, "Not on the page", 1, false},
	}
	for _, c := range cases {
		s, ai := tool.NewSession(&dom.User{ID: 1}), &replies{texts: c.texts}
		got, _ := siteFetch(ai, &fakeTab{views: c.views}).Run(ctx, s, args)
		if got != c.want || s.Browses != c.browses || (ai.calls[llm.BrowserExpert.ID] == 1) != c.careful {
			t.Errorf("%s: got %q, %d browses, calls %v", c.name, got, s.Browses, ai.calls)
		}
	}
}

func TestBrowsingIsLimitedPerRun(t *testing.T) {
	open := map[string]tool.View{"open https://cars.pl": {URL: "https://cars.pl", Text: "Cars"}}
	s, tab := tool.NewSession(&dom.User{ID: 1}), &fakeTab{views: open}
	for range 5 {
		ai := &replies{texts: []string{"BROWSE CAREFULLY", "Answer"}}
		siteFetch(ai, tab).Run(ctx, s, tool.Args{"url": "https://cars.pl", "question": "x"})
	}
	if s.Browses != 3 || len(tab.did) != 3 {
		t.Errorf("%d browses, tab %v", s.Browses, tab.did)
	}
}
