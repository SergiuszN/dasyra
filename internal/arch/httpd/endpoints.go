package httpd

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"dasyra/internal/dom"
)

var endpointSorts = []option{
	{"input_cache_read", "Cache read"},
	{"input_cache_write", "Cache write"},
	{"prompt", "Input"},
	{"completion", "Output"},
}

type endpointView struct {
	Model, Sort, Error string
	Rows               []endpointRow
}

func (endpointView) Sorts() []option { return endpointSorts }

type endpointRow struct{ dom.RouterEndpoint }

func (e endpointRow) Price(key string) string {
	if v, ok := e.Prices[key]; ok {
		return strconv.FormatFloat(v, 'g', 12, 64)
	}
	return "—"
}

func (a *Admin) endpointPrices(r *http.Request) endpointView {
	v := endpointView{Model: strings.TrimSpace(r.URL.Query().Get("endpoint_model")), Sort: r.URL.Query().Get("endpoint_sort")}
	if !known(endpointSorts, v.Sort) {
		v.Sort = endpointSorts[0].Value
	}
	if v.Model == "" || a.RouterEndpoints == nil {
		return v
	}
	rows, err := a.RouterEndpoints(r.Context(), v.Model)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	for _, row := range rows {
		v.Rows = append(v.Rows, endpointRow{row})
	}
	sort.SliceStable(v.Rows, func(i, j int) bool {
		x, hasX := v.Rows[i].Prices[v.Sort]
		y, hasY := v.Rows[j].Prices[v.Sort]
		if hasX != hasY {
			return hasX
		}
		if x != y {
			return x < y
		}
		return v.Rows[i].Tag < v.Rows[j].Tag
	})
	return v
}
