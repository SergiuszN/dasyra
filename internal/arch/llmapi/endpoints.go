package llmapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"dasyra/internal/dom"
)

var routerModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*/[a-zA-Z0-9][a-zA-Z0-9._-]*(?::[a-zA-Z0-9_-]+)?$`)

// Endpoints looks up public provider tags and list prices for a model.
func (r *Router) Endpoints(ctx context.Context, model string) ([]dom.RouterEndpoint, error) {
	if len(model) > 128 || !routerModelID.MatchString(model) {
		return nil, fmt.Errorf("enter an OpenRouter model ID in vendor/model format")
	}
	author, slug, _ := strings.Cut(model, "/")
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		r.Default.url("/models/"+url.PathEscape(author)+"/"+url.PathEscape(slug)+"/endpoints"), nil)
	if err != nil {
		return nil, err
	}
	res, err := r.Default.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenRouter returned HTTP %d", res.StatusCode)
	}
	var catalog struct {
		Data struct {
			Endpoints []struct {
				Tag          string                     `json:"tag"`
				Quantization string                     `json:"quantization"`
				Pricing      map[string]json.RawMessage `json:"pricing"`
			} `json:"endpoints"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&catalog); err != nil {
		return nil, err
	}
	var out []dom.RouterEndpoint
	for _, e := range catalog.Data.Endpoints {
		if e.Tag == "" {
			continue
		}
		endpoint := dom.RouterEndpoint{Tag: e.Tag, Quantization: e.Quantization, Prices: map[string]float64{}}
		for _, key := range []string{"prompt", "completion", "input_cache_read", "input_cache_write"} {
			var price string
			if json.Unmarshal(e.Pricing[key], &price) != nil {
				continue
			}
			if v, err := strconv.ParseFloat(price, 64); err == nil && v >= 0 && !math.IsInf(v*1e6, 0) {
				endpoint.Prices[key] = v * 1e6
			}
		}
		out = append(out, endpoint)
	}
	return out, nil
}
