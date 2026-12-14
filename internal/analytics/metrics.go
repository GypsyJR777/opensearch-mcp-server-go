// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package analytics

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"
)

func filterError(err error) error {
	var e *opensearch.ResponseError
	if !errors.As(err, &e) || e.Status != 400 {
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

func (p analysis) stats(query conv.Object, fields, group []string) (map[string]percentiles, error) {
	aggs := conv.Object{}
	for _, field := range fields {
		aggs[strings.ReplaceAll(field, ".", "_DOT_")] = conv.Object{"percentiles": conv.Object{"field": field, "percents": []int{50, 90}}}
	}
	if len(group) > 0 {
		outer := conv.Object{"aggs": aggs}
		if len(group) == 1 {
			outer["terms"] = conv.Object{"field": group[0], "size": 1000}
		} else {
			var terms []conv.Object
			for _, g := range group {
				terms = append(terms, conv.Object{"field": g})
			}
			outer["multi_terms"] = conv.Object{"terms": terms, "size": 1000}
		}
		aggs = conv.Object{"groups": outer}
	}
	v, err := p.c.Request("POST", opensearch.Segment(p.index)+"/_search", nil, conv.Object{"size": 0, "query": query, "aggs": aggs})
	if err != nil {
		return nil, filterError(err)
	}
	total := conv.Get(v, "hits", "total")
	if conv.Map(total) != nil {
		total = conv.Get(total, "value")
	}
	out := map[string]percentiles{}
	if conv.Int(total) == 0 {
		return out, nil
	}
	buckets := []any{conv.Get(v, "aggregations")}
	if len(group) > 0 {
		buckets = conv.List(conv.Get(v, "aggregations", "groups", "buckets"))
	}
	for _, b := range buckets {
		prefix := ""
		if len(group) > 0 {
			prefix = conv.String(conv.Get(b, "key"))
			if len(group) > 1 {
				if s := conv.String(conv.Get(b, "key_as_string")); s != "" {
					prefix = s
				} else if keys := conv.Names(conv.Get(b, "key")); len(keys) > 0 {
					prefix = strings.Join(keys, "|")
				}
			}
			prefix += "_"
		}
		for _, f := range fields {
			values := conv.Map(conv.Get(b, strings.ReplaceAll(f, ".", "_DOT_"), "values"))
			if values["50.0"] == nil && values["90.0"] == nil {
				continue
			}
			out[prefix+f] = percentiles{"p50": conv.Number(values["50.0"]), "p90": conv.Number(values["90.0"])}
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

func (p analysis) metrics() (conv.Object, error) {
	if !p.hasBase() {
		return nil, errors.New("Missing required parameters: baselineTimeRangeStart, baselineTimeRangeEnd")
	}
	types, err := p.mapping()
	if err != nil {
		return nil, err
	}
	var fields []string
	for _, k := range conv.Keys(types) {
		if numeric(types[k]) {
			fields = append(fields, k)
		}
	}
	if len(fields) == 0 {
		return nil, errors.New("No numeric fields found in index. Percentile analysis requires numeric fields.")
	}
	var oversized []string
	var queries []conv.Object
	for _, w := range []window{p.sel, p.base} {
		q, err := p.query(w)
		if err != nil {
			return nil, err
		}
		queries = append(queries, q)
		v, err := p.c.Request("POST", opensearch.Segment(p.index)+"/_count", nil, conv.Object{"query": q})
		if err != nil {
			return nil, filterError(err)
		}
		if n := conv.Int(conv.Get(v, "count")); n > 100000 {
			oversized = append(oversized, fmt.Sprintf("the %s range (%s to %s) matches %d docs", w.label, w.start, w.end, n))
		}
	}
	if len(oversized) > 0 {
		return nil, fmt.Errorf("Too many documents to analyze: %s, over the limit of 100000 per range. Narrow only the range(s) named above and retry, keeping the two ranges similar in duration for a fair percentile comparison.", strings.Join(oversized, " and "))
	}
	group := conv.Names(p.args["groupBy"])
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
	rows := []conv.Object{}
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
		rows = append(rows, conv.Object{"field": field, "changeScore": score / float64(max(count, 1)), "selectionPercentiles": a, "baselinePercentiles": b, "logRatios": ratios})
	}
	n := conv.Int(p.args["topN"])
	if n <= 0 {
		n = 10
	}
	return conv.Object{"percentileAnalysis": top(rows, n, func(r conv.Object) float64 { return conv.Number(r["changeScore"]) })}, nil
}
