// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

func filterError(err error) error {
	var e *responseError
	if !errors.As(err, &e) || e.status != 400 {
		return err
	}
	raw := err.Error()
	for _, field := range []string{"_id", "_field_names", "_index", "_type", "_routing"} {
		if strings.Contains(raw, "["+field+"]") && (strings.Contains(raw, "wildcard queries on") || strings.Contains(raw, "prefix queries on")) {
			return fmt.Errorf(`filter cannot use wildcard/prefix queries on the metadata field '%s' — these queries are only supported on keyword or text fields. Rewrite the filter to target a business field, for example: {"wildcard": {"serviceName": "ts-auth-service*"}} or {"term": {"serviceName": "ts-auth-service"}}.`, field)
		}
	}
	if strings.Contains(raw, "field expansion for [*] matches too many fields") {
		return errors.New("filter using query_string without an explicit `fields` list caused field expansion to exceed the index limit. Either restrict the query to specific fields, e.g. " + `{"query_string": {"query": "ts-auth-service*", "fields": ["serviceName"]}}, or switch to a term/wildcard query on a specific business field.`)
	}
	return fmt.Errorf("filter rejected by OpenSearch: %s", raw)
}

type percentiles map[string]float64

func (p analysis) stats(query object, fields, group []string) (map[string]percentiles, error) {
	aggs := object{}
	for _, field := range fields {
		aggs[strings.ReplaceAll(field, ".", "_DOT_")] = object{"percentiles": object{"field": field, "percents": []int{50, 90}}}
	}
	if len(group) > 0 {
		outer := object{"aggs": aggs}
		if len(group) == 1 {
			outer["terms"] = object{"field": group[0], "size": 1000}
		} else {
			var terms []object
			for _, g := range group {
				terms = append(terms, object{"field": g})
			}
			outer["multi_terms"] = object{"terms": terms, "size": 1000}
		}
		aggs = object{"groups": outer}
	}
	v, err := p.c.request("POST", segment(p.index)+"/_search", nil, object{"size": 0, "query": query, "aggs": aggs})
	if err != nil {
		return nil, filterError(err)
	}
	total := get(v, "hits", "total")
	if obj(total) != nil {
		total = get(total, "value")
	}
	out := map[string]percentiles{}
	if integer(total) == 0 {
		return out, nil
	}
	buckets := []any{get(v, "aggregations")}
	if len(group) > 0 {
		buckets = list(get(v, "aggregations", "groups", "buckets"))
	}
	for _, b := range buckets {
		prefix := ""
		if len(group) > 0 {
			prefix = str(get(b, "key"))
			if len(group) > 1 {
				if s := str(get(b, "key_as_string")); s != "" {
					prefix = s
				} else if keys := names(get(b, "key")); len(keys) > 0 {
					prefix = strings.Join(keys, "|")
				}
			}
			prefix += "_"
		}
		for _, f := range fields {
			values := obj(get(b, strings.ReplaceAll(f, ".", "_DOT_"), "values"))
			if values["50.0"] == nil && values["90.0"] == nil {
				continue
			}
			out[prefix+f] = percentiles{"p50": number(values["50.0"]), "p90": number(values["90.0"])}
		}
	}
	return out, nil
}

func logRatio(x, y float64) float64 {
	if math.Abs(y) < 1e-10 {
		if math.Abs(x) < 1e-10 {
			return 0
		}
		return 10
	}
	if x/y <= 0 {
		return 0
	}
	return math.Abs(math.Log(x / y))
}

func (p analysis) metrics() (object, error) {
	if !p.hasBase() {
		return nil, errors.New("Missing required parameters: baselineTimeRangeStart, baselineTimeRangeEnd")
	}
	types, err := p.mapping()
	if err != nil {
		return nil, err
	}
	var fields []string
	for _, k := range keys(types) {
		if numeric(types[k]) {
			fields = append(fields, k)
		}
	}
	if len(fields) == 0 {
		return nil, errors.New("No numeric fields found in index. Percentile analysis requires numeric fields.")
	}
	var oversized []string
	var queries []object
	for _, w := range []window{p.sel, p.base} {
		q, err := p.query(w)
		if err != nil {
			return nil, err
		}
		queries = append(queries, q)
		v, err := p.c.request("POST", segment(p.index)+"/_count", nil, object{"query": q})
		if err != nil {
			return nil, filterError(err)
		}
		if n := integer(get(v, "count")); n > 100000 {
			oversized = append(oversized, fmt.Sprintf("the %s range (%s to %s) matches %d docs", w.label, w.start, w.end, n))
		}
	}
	if len(oversized) > 0 {
		return nil, fmt.Errorf("Too many documents to analyze: %s, over the limit of 100000 per range. Narrow only the range(s) named above and retry, keeping the two ranges similar in duration for a fair percentile comparison.", strings.Join(oversized, " and "))
	}
	group := names(p.args["groupBy"])
	sel, err := p.stats(queries[0], fields, group)
	if err != nil {
		return nil, err
	}
	base, err := p.stats(queries[1], fields, group)
	if err != nil {
		return nil, err
	}
	if len(sel) == 0 {
		return nil, p.noData(p.sel, types)
	}
	if len(base) == 0 {
		return nil, p.noData(p.base, types)
	}
	rows := []object{}
	for field, a := range sel {
		b := base[field]
		if b == nil {
			continue
		}
		ratios := percentiles{}
		score, count := 0.0, 0
		for _, k := range []string{"p50", "p90"} {
			ratios[k] = logRatio(a[k], b[k])
			if math.Abs(b[k]) >= 1e-10 {
				score += ratios[k]
				count++
			}
		}
		rows = append(rows, object{"field": field, "changeScore": score / float64(max(count, 1)), "selectionPercentiles": a, "baselinePercentiles": b, "logRatios": ratios})
	}
	n := integer(p.args["topN"])
	if n <= 0 {
		n = 10
	}
	return object{"percentileAnalysis": top(rows, n, func(r object) float64 { return number(r["changeScore"]) })}, nil
}
