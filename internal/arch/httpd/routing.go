package httpd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"dasyra/internal/dom"
)

var endpointSlug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(/[a-zA-Z0-9][a-zA-Z0-9._-]*)*$`)

var routingFields = strings.Fields("sort order only ignore quantizations no_fallbacks require_parameters data_collection zdr enforce_distillable_text prompt completion request image min_throughput max_latency")

type routingForm map[string]string

func readRoutingForm(r *http.Request, role string) routingForm {
	f := routingForm{}
	for _, key := range routingFields {
		if value := strings.TrimSpace(r.PostFormValue("routing_" + role + "_" + key)); value != "" {
			f[key] = value
		}
	}
	return f
}

func (f routingForm) preferences() (*dom.OpenRouterRouting, string) {
	if len(f) == 0 {
		return nil, ""
	}
	r := &dom.OpenRouterRouting{
		Sort: f["sort"], DataCollection: f["data_collection"],
		RequireParameters: f["require_parameters"] == "1", ZDR: f["zdr"] == "1",
		EnforceDistillableText: f["enforce_distillable_text"] == "1",
	}
	switch r.Sort {
	case "", "auto", "price", "latency", "throughput":
	default:
		return nil, "unknown OpenRouter sorting strategy."
	}
	if r.DataCollection != "" && r.DataCollection != "deny" {
		return nil, "unknown OpenRouter data collection policy."
	}
	if f["no_fallbacks"] == "1" {
		no := false
		r.AllowFallbacks = &no
	}
	for _, entry := range []struct {
		field string
		dst   *[]string
	}{{"order", &r.Order}, {"only", &r.Only}, {"ignore", &r.Ignore}, {"quantizations", &r.Quantizations}} {
		field := entry.field
		values := strings.Fields(strings.ReplaceAll(f[field], ",", " "))
		for _, v := range values {
			if !endpointSlug.MatchString(v) {
				return nil, fmt.Sprintf("invalid OpenRouter %s entry %q.", field, v)
			}
			if field == "quantizations" && !strings.Contains(" int4 int8 fp4 mxfp4 nvfp4 fp6 fp8 mxfp8 fp16 bf16 fp32 unknown ", " "+v+" ") {
				return nil, fmt.Sprintf("unknown OpenRouter quantization %q.", v)
			}
		}
		*entry.dst = values
	}
	for _, key := range []string{"prompt", "completion", "request", "image"} {
		if v := f[key]; v != "" {
			n, err := routingNumber(json.RawMessage(v))
			if err != nil {
				return nil, "OpenRouter " + key + " price cap must be a non-negative number."
			}
			if r.MaxPrice == nil {
				r.MaxPrice = map[string]json.Number{}
			}
			r.MaxPrice[key] = n
		}
	}
	for _, entry := range []struct {
		key string
		dst *json.RawMessage
	}{{"min_throughput", &r.MinThroughput}, {"max_latency", &r.MaxLatency}} {
		if v := f[entry.key]; v != "" {
			if !validThreshold(json.RawMessage(v)) {
				return nil, "OpenRouter performance preferences need a non-negative number or p50/p75/p90/p99 values."
			}
			*entry.dst = json.RawMessage(v)
		}
	}
	return r, ""
}

func routingNumber(raw json.RawMessage) (json.Number, error) {
	if json.Valid(raw) {
		if value, err := strconv.ParseFloat(string(raw), 64); err == nil && value >= 0 {
			return json.Number(raw), nil
		}
	}
	return "", fmt.Errorf("expected a non-negative number")
}

func validThreshold(raw json.RawMessage) bool {
	if _, err := routingNumber(raw); err == nil {
		return true
	}
	var percentiles map[string]json.RawMessage
	if json.Unmarshal(raw, &percentiles) != nil || len(percentiles) == 0 {
		return false
	}
	for key, value := range percentiles {
		if key != "p50" && key != "p75" && key != "p90" && key != "p99" {
			return false
		}
		if _, err := routingNumber(value); err != nil {
			return false
		}
	}
	return true
}

func formOfRouting(r *dom.OpenRouterRouting) routingForm {
	if r == nil {
		return nil
	}
	f := routingForm{
		"sort": r.Sort, "data_collection": r.DataCollection,
		"order": strings.Join(r.Order, ", "), "only": strings.Join(r.Only, ", "),
		"ignore": strings.Join(r.Ignore, ", "), "quantizations": strings.Join(r.Quantizations, ", "),
		"min_throughput": string(r.MinThroughput), "max_latency": string(r.MaxLatency),
	}
	if r.AllowFallbacks != nil && !*r.AllowFallbacks {
		f["no_fallbacks"] = "1"
	}
	if r.RequireParameters {
		f["require_parameters"] = "1"
	}
	if r.ZDR {
		f["zdr"] = "1"
	}
	if r.EnforceDistillableText {
		f["enforce_distillable_text"] = "1"
	}
	for k, n := range r.MaxPrice {
		f[k] = n.String()
	}
	return f
}
