package dom

import "encoding/json"

// OpenRouterRouting is saved per chat role. Sort "auto" omits the sort
// preference and lets OpenRouter choose; an empty configuration uses price.
type OpenRouterRouting struct {
	Sort                   string                 `json:"sort,omitempty"`
	Order                  []string               `json:"order,omitempty"`
	Only                   []string               `json:"only,omitempty"`
	Ignore                 []string               `json:"ignore,omitempty"`
	Quantizations          []string               `json:"quantizations,omitempty"`
	AllowFallbacks         *bool                  `json:"allow_fallbacks,omitempty"`
	RequireParameters      bool                   `json:"require_parameters,omitempty"`
	DataCollection         string                 `json:"data_collection,omitempty"`
	ZDR                    bool                   `json:"zdr,omitempty"`
	EnforceDistillableText bool                   `json:"enforce_distillable_text,omitempty"`
	MaxPrice               map[string]json.Number `json:"max_price,omitempty"`
	MinThroughput          json.RawMessage        `json:"preferred_min_throughput,omitempty"`
	MaxLatency             json.RawMessage        `json:"preferred_max_latency,omitempty"`
}

// RouterEndpoint is a public OpenRouter catalog entry. Missing prices are
// absent from the map, whose values are USD per million tokens.
type RouterEndpoint struct {
	Tag          string
	Quantization string
	Prices       map[string]float64
}
