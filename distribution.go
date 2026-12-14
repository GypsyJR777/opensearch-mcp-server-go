// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type frequencies map[string]float64

func distributionFor(docs []object, field string) frequencies {
	dist := frequencies{}
	path := strings.Split(field, ".")
	for _, doc := range docs {
		if v := get(doc, path...); v != nil {
			dist[plain(v)]++
		}
	}
	for k, n := range dist {
		dist[k] = n / float64(len(docs))
	}
	return dist
}

func union(a, b frequencies) []string {
	m := object{}
	for k := range a {
		m[k] = true
	}
	for k := range b {
		m[k] = true
	}
	return keys(m)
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
		i := min(4, math.Floor((number(k)-lo)/width))
		label := fmt.Sprintf("%.1f-%.1f", lo+i*width, lo+(i+1)*width)
		// The Python implementation looks up frequencies using str(float(key)).
		// In particular, "1" and "1.0" are distinct frequency keys.
		key := floatString(number(k))
		x[label] += a[key]
		y[label] += b[key]
	}
	return x, y
}

func (p analysis) distribution() (object, error) {
	current, err := p.docs(p.sel)
	if err != nil {
		return nil, err
	}
	var baseline []object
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
	fields := object{}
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
	results := []object{}
	for _, field := range keys(fields) {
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
		changes := []object{}
		divergence := 0.0
		for _, k := range union(a, b) {
			divergence = max(divergence, math.Abs(a[k]-b[k]))
			var base any
			if len(b) > 0 {
				base = math.RoundToEven(b[k]*100) / 100
			}
			changes = append(changes, object{"value": k, "selectionPercentage": math.RoundToEven(a[k]*100) / 100, "baselinePercentage": base})
		}
		if divergence == 0 {
			continue
		}
		changes = top(changes, 10, func(r object) float64 { return max(number(r["selectionPercentage"]), number(r["baselinePercentage"])) })
		results = append(results, object{"field": field, "divergence": divergence, "topChanges": changes})
	}
	return object{label: top(results, limit, func(r object) float64 { return number(r["divergence"]) })}, nil
}
