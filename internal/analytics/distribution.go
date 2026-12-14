// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package analytics

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
)

type frequencies map[string]float64

func distributionFor(docs []conv.Object, field string) frequencies {
	dist := frequencies{}
	path := strings.Split(field, ".")
	for _, doc := range docs {
		if v := conv.Get(doc, path...); v != nil {
			dist[conv.Plain(v)]++
		}
	}
	for k, n := range dist {
		dist[k] = n / float64(len(docs))
	}
	return dist
}

func union(a, b frequencies) []string {
	m := conv.Object{}
	for k := range a {
		m[k] = true
	}
	for k := range b {
		m[k] = true
	}
	return conv.Keys(m)
}

func groupNumbers(a, b frequencies) (frequencies, frequencies) {
	values := union(a, b)
	if len(values) <= 10 {
		return a, b
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, k := range values {
		n, err := strconv.ParseFloat(k, 64)
		if err != nil {
			return a, b
		}
		lo = min(lo, n)
		hi = max(hi, n)
	}
	if hi == lo {
		return a, b
	}
	width := (hi - lo) / 5
	x, y := frequencies{}, frequencies{}
	for _, k := range values {
		i := min(4, math.Floor((conv.Number(k)-lo)/width))
		label := fmt.Sprintf("%.1f-%.1f", lo+i*width, lo+(i+1)*width)
		// The Python implementation looks up frequencies using str(float(key)).
		// In particular, "1" and "1.0" are distinct frequency keys.
		key := conv.FloatString(conv.Number(k))
		x[label] += a[key]
		y[label] += b[key]
	}
	return x, y
}

func (p analysis) distribution() (conv.Object, error) {
	current, err := p.docs(p.sel)
	if err != nil {
		return nil, err
	}
	var baseline []conv.Object
	label, limit := "singleAnalysis", 30
	if p.hasBase() {
		baseline, err = p.docs(p.base)
		if err != nil {
			return nil, err
		}
		label, limit = "comparisonAnalysis", 10
	}
	types, err := p.mapping()
	if err != nil {
		return nil, err
	}
	if len(current) == 0 {
		return nil, p.noData(p.sel, types)
	}
	if p.hasBase() && len(baseline) == 0 {
		return nil, p.noData(p.base, types)
	}
	fields := conv.Object{}
	for k, v := range types {
		if numeric(v) && v != "unsigned_long" || v == "text" || v == "keyword" || v == "boolean" {
			fields[strings.TrimSuffix(k, ".keyword")] = true
		}
	}
	if len(types) == 0 {
		for _, d := range current {
			for k := range d {
				if k != "@timestamp" && k != "_id" && k != "_index" {
					fields[k] = true
				}
			}
		}
	}
	results := []conv.Object{}
	for _, field := range conv.Keys(fields) {
		a := distributionFor(current, field)
		maxValues := max(5, len(current)/4)
		switch {
		case len(types) == 0:
			maxValues = max(10, len(current)/2)
		case strings.HasSuffix(strings.ToLower(field), "id"):
			maxValues = 30
		case numeric(types[field]):
			maxValues = len(current)
		}
		if len(a) > maxValues || len(a) == 0 && !numeric(types[field]) {
			continue
		}
		b := distributionFor(baseline, field)
		if numeric(types[field]) {
			a, b = groupNumbers(a, b)
			if !p.hasBase() {
				b = nil
			}
		}
		changes := []conv.Object{}
		divergence := 0.0
		for _, k := range union(a, b) {
			divergence = max(divergence, math.Abs(a[k]-b[k]))
			var base any
			if len(b) > 0 {
				base = math.RoundToEven(b[k]*100) / 100
			}
			changes = append(changes, conv.Object{"value": k, "selectionPercentage": math.RoundToEven(a[k]*100) / 100, "baselinePercentage": base})
		}
		if divergence == 0 {
			continue
		}
		changes = top(changes, 10, func(r conv.Object) float64 {
			return max(conv.Number(r["selectionPercentage"]), conv.Number(r["baselinePercentage"]))
		})
		results = append(results, conv.Object{"field": field, "divergence": divergence, "topChanges": changes})
	}
	return conv.Object{label: top(results, limit, func(r conv.Object) float64 { return conv.Number(r["divergence"]) })}, nil
}
