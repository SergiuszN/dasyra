package httpd

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// pricesPanel has a provider GLM (id 1) that reports no cost.
func pricesPanel(t *testing.T) (post2 func(path string, form url.Values) (int, string), get2 func(path string) string) {
	t.Helper()
	s, c := panel(t, "admin", "secret")
	logIn(t, s, c)
	_, page := get(t, c, s.URL+"/panel/ai")
	token := csrf(t, page)
	send := func(path string, form url.Values) (int, string) {
		form.Set("csrf", token)
		return post(t, c, s.URL+path, form)
	}
	send("/panel/ai/providers", url.Values{"name": {"GLM"}, "kind": {"openai"}, "base_url": {"https://api.z.ai/api/paas/v4"}, "key": {"k"}})
	return send, func(path string) string {
		_, body := get(t, c, s.URL+path)
		return body
	}
}

func priced(model, input, output string) url.Values {
	return url.Values{"price_0_provider": {"1"}, "price_0_model": {model}, "price_0_unit": {"tokens"}, "price_0_input": {input}, "price_0_output": {output}}
}

func TestPricesOfRolesOffOpenRouter(t *testing.T) {
	send, open := pricesPanel(t)
	send("/panel/ai/roles", url.Values{"provider_dasyra": {"1"}, "model_dasyra": {"glm-5.2"},
		"provider_reflection": {"1"}, "model_reflection": {"glm-5.2"}, "provider_transcription": {"1"}, "model_transcription": {"whisper-1"}})
	if body := open("/panel/prices"); !strings.Contains(body, "GLM · Chat, Reflection") || !strings.Contains(body, `name="price_1_per_minute"`) {
		t.Fatalf("one row per model, whisper per minute: %s", body)
	}

	// A cache price missing in the catalog stays empty
	_, body := send("/panel/prices/suggest", url.Values{})
	if !strings.Contains(body, "Found in the OpenRouter catalog: 1 of 1") || !strings.Contains(body, `name="price_0_input" value="0.6"`) || !strings.Contains(body, `name="price_0_cache_write" value=""`) {
		t.Fatalf("suggested: %s", body)
	}

	form := priced("glm-5.2", "abc", "2.2")
	if status, body := send("/panel/prices", form); status != http.StatusBadRequest || !strings.Contains(body, "a price must be a number") || !strings.Contains(body, `value="abc"`) {
		t.Fatalf("bad price: %d", status)
	}
	form = priced("glm-5.2", "0,6", "2.2")
	for k, v := range map[string]string{"provider": "1", "model": "whisper-1", "unit": "minute", "per_minute": "0.006"} {
		form.Set("price_1_"+k, v)
	}
	_, body = send("/panel/prices", form)
	if !strings.Contains(body, "Prices saved") || !strings.Contains(body, "$0.006 per minute") || strings.Contains(body, "Waiting for a price") || !strings.Contains(body, `name="price_0_cache_read" value="0.6"`) {
		t.Fatalf("saved prices, an empty cache price is the input's: %s", body)
	}

	if _, body = send("/panel/prices/delete", url.Values{"price": {"1|glm-5.2"}}); !strings.Contains(body, "Deleted.") || !strings.Contains(body, "Waiting for a price") {
		t.Fatalf("a deleted price of a role is missing again: %s", body)
	}
}

func TestPriceIsAddedEditedAndDeletedByHand(t *testing.T) {
	send, open := pricesPanel(t)
	_, body := send("/panel/prices/lookup", url.Values{"price_0_provider": {"1"}, "price_0_model": {"glm-5.2"}, "price_0_unit": {"tokens"}})
	if !strings.Contains(body, `name="price_0_output" value="2.2"`) || !strings.Contains(body, "price is filled in") || strings.Contains(open("/panel/prices"), "2.2") {
		t.Fatalf("a look-up fills in and does not save: %s", body)
	}
	if _, body = send("/panel/prices/lookup", priced("nobody-knows", "", "")); !strings.Contains(body, "no model with this name") {
		t.Fatal("unknown model")
	}
	for name, form := range map[string]url.Values{"empty": priced("m", "", ""), "no output": priced("m", "1", ""), "negative": priced("m", "-1", "1"), "NaN": priced("m", "NaN", "1"), "no model": priced(" ", "1", "1")} {
		if status, body := send("/panel/prices/add", form); status != http.StatusBadRequest || !strings.Contains(body, "<details class=\"adding first\" open>") {
			t.Errorf("%s: %d", name, status)
		}
	}
	if _, body = send("/panel/prices/add", priced("m-1", "1", "4")); !strings.Contains(body, "Price added") || !strings.Contains(body, "not used") {
		t.Fatalf("added: %s", body)
	}
	if status, body := send("/panel/prices/add", priced("m-1", "9", "9")); status != http.StatusBadRequest || !strings.Contains(body, "already has a price") {
		t.Fatal("adding must not overwrite")
	}
	form := priced("m-1", "2", "x")
	form.Set("form", "edit")
	if status, body := send("/panel/prices/edit", form); status != http.StatusBadRequest || !strings.Contains(body, "<details open>") {
		t.Fatalf("a wrong edit keeps its form open: %d", status)
	}
	form.Set("price_0_output", "8")
	if _, body = send("/panel/prices/edit", form); !strings.Contains(body, `<span data-l="Output">$8</span>`) {
		t.Fatalf("edited: %s", body)
	}
	if status, _ := send("/panel/prices/delete", url.Values{}); status != http.StatusBadRequest {
		t.Fatal("nothing ticked")
	}
	if _, body = send("/panel/prices/delete", url.Values{"price": {"1|m-1"}}); !strings.Contains(body, "No prices saved yet") {
		t.Fatalf("deleted: %s", body)
	}
}

func TestPricesListFiltersAndPages(t *testing.T) {
	send, open := pricesPanel(t)
	form := url.Values{}
	for i := range 45 {
		for k, v := range map[string]string{"provider": "1", "model": fmt.Sprintf("model-%02d", i), "unit": "tokens", "input": "1", "output": "2"} {
			form.Set(fmt.Sprintf("price_%d_%s", i, k), v)
		}
	}
	send("/panel/prices", form)
	send("/panel/ai/roles", url.Values{"provider_dasyra": {"1"}, "model_dasyra": {"model-07"}})
	rows := func(body string) int { return strings.Count(body, `type="checkbox" form="bulk"`) }

	if body := open("/panel/prices"); rows(body) != 20 || !strings.Contains(body, "1–20 of 45") || !strings.Contains(body, `href="/panel/prices?page=3#list"`) {
		t.Fatalf("first page: %d rows", rows(body))
	}
	if body := open("/panel/prices?page=3"); rows(body) != 5 || !strings.Contains(body, "41–45 of 45") {
		t.Fatalf("last page: %d rows", rows(body))
	}
	if body := open("/panel/prices?page=99"); rows(body) != 5 {
		t.Fatal("a page past the end is the last one")
	}
	if body := open("/panel/prices?q=GLM+MODEL-1"); rows(body) != 10 || strings.Contains(body, "aria-label=\"Pages\"") {
		t.Fatalf("search: %d rows", rows(body))
	}
	if body := open("/panel/prices?use=used"); rows(body) != 1 || !strings.Contains(body, "GLM · Chat") {
		t.Fatal("used by a role")
	}
	if body := open("/panel/prices?use=unused&provider=1"); !strings.Contains(body, "of 44") {
		t.Fatal("not used")
	}
	if body := open("/panel/prices?provider=9"); !strings.Contains(body, "No price matches") {
		t.Fatal("another provider")
	}
	// Deleting returns to the same filter
	if _, body := send("/panel/prices/delete", url.Values{"price": {"1|model-11", "1|model-12"}, "back": {"q=model-1"}}); rows(body) != 8 || !strings.Contains(body, `name="q" value="model-1"`) {
		t.Fatalf("deleted two: %d rows", rows(body))
	}
}
