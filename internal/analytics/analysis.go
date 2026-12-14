// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package analytics

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"
)

type window struct{ start, end, label string }
type analysis struct {
	c            *opensearch.Client
	args         conv.Object
	index, field string
	sel, base    window
	filters      []any
	size         int
}

var epochPattern = regexp.MustCompile(`^-?(\d+\.?\d*|\.\d+)$`)

func parseDate(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02", "2006-01-02T15:04:05Z0700"} {
		if t, err := time.Parse(layout, strings.Replace(s, " ", "T", 1)); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("Invalid time format: %s", s)
}

func formatTime(s string) (string, error) {
	const utc = "2006-01-02T15:04:05"
	if epochPattern.MatchString(strings.TrimSpace(s)) {
		n := conv.Number(strings.TrimSpace(s))
		if math.Abs(n) >= 1e12 {
			n /= 1000
		}
		if n >= -62135596800 && n < 253402300800 {
			return time.Unix(int64(math.Floor(n)), 0).UTC().Format(utc) + ".000Z", nil
		}
	}
	t, err := parseDate(s)
	if err != nil {
		return "", err
	}
	if strings.Contains(s, " ") && strings.Contains(s, ".") && !strings.ContainsAny(s[11:], "Z+-") {
		return t.UTC().Format(utc + ".000Z"), nil
	}
	return t.UTC().Format(utc) + ".000Z", nil
}

func pplTime(s string) string {
	if t, e := parseDate(s); e == nil {
		return t.Format("2006-01-02 15:04:05.000")
	}
	return s
}

func Execute(c *opensearch.Client, key string, a conv.Object) (string, error) {
	p := analysis{
		c: c, args: a, index: conv.String(a["index"]), field: conv.String(a["timeField"]), size: 1000,
		sel:  window{conv.String(a["selectionTimeRangeStart"]), conv.String(a["selectionTimeRangeEnd"]), "selection"},
		base: window{conv.String(a["baselineTimeRangeStart"]), conv.String(a["baselineTimeRangeEnd"]), "baseline"},
	}
	if p.index == "" {
		return "", errors.New("Missing required parameter: 'index'")
	}
	if p.sel.start == "" || p.sel.end == "" {
		return "", errors.New("Missing required parameters: 'selectionTimeRangeStart' and 'selectionTimeRangeEnd'")
	}
	var result conv.Object
	var err error
	if key == "LogPatternAnalysisTool" {
		p.field = cmp.Or(p.field, "@timestamp")
		p.base = window{conv.String(a["baseTimeRangeStart"]), conv.String(a["baseTimeRangeEnd"]), "baseline"}
		result, err = p.logs()
	} else {
		if a["size"] != nil {
			p.size = conv.Int(a["size"])
		}
		if p.size < 1 || p.size > 10000 {
			return "", fmt.Errorf("Invalid 'size' parameter: '%d', must be a valid integer", p.size)
		}
		if f := conv.String(a["filter"]); f != "" {
			v, e := conv.ParseJSON(f)
			if e != nil {
				return "", errors.New("Invalid 'filter' parameter: must be valid JSON")
			}
			if conv.Map(v) != nil {
				p.filters = []any{v}
			} else if conv.List(v) != nil {
				p.filters = conv.List(v)
			} else {
				return "", errors.New("Invalid 'filter' parameter: must be a JSON object or array")
			}
		}
		if a["queryType"] != "ppl" && a["queryType"] != "dsl" {
			return "", fmt.Errorf("Invalid 'queryType': must be 'dsl' or 'ppl', got '%s'", a["queryType"])
		}
		if key == "DataDistributionTool" {
			result, err = p.distribution()
		} else {
			result, err = p.metrics()
		}
	}
	return key + " result:\n" + conv.JSON(result), err
}

func (p analysis) query(w window) (conv.Object, error) {
	start, err := formatTime(w.start)
	if err != nil {
		return nil, err
	}
	end, err := formatTime(w.end)
	if err != nil {
		return nil, err
	}
	must := []any{conv.Object{"range": conv.Object{p.field: conv.Object{"gte": start, "lte": end, "format": "strict_date_optional_time||epoch_millis"}}}}
	if dsl := conv.String(p.args["dsl"]); dsl != "" {
		d, err := conv.ParseJSON(strings.ReplaceAll(dsl, "'", "\""))
		if err != nil {
			return nil, err
		}
		if v := conv.Get(d, "query"); v != nil {
			d = v
		}
		must = append(must, d)
	} else {
		for _, f := range p.filters {
			if conv.Map(f) == nil {
				f, err = conv.ParseJSON(strings.ReplaceAll(conv.String(f), "'", "\""))
				if err != nil {
					return nil, err
				}
			}
			must = append(must, f)
		}
	}
	return conv.Object{"bool": conv.Object{"must": must}}, nil
}

func (p analysis) ppl(query string) ([]any, []any, error) {
	v, err := p.c.Request("POST", "/_plugins/_ppl", conv.Object{"format": "jdbc"}, conv.Object{"query": query})
	if err != nil {
		return nil, nil, err
	}
	if e := conv.Get(v, "error"); e != nil {
		return nil, nil, fmt.Errorf("PPL query error: %s", cmp.Or(conv.String(conv.Get(e, "reason")), conv.Display(e)))
	}
	return conv.List(conv.Get(v, "datarows")), conv.List(conv.Get(v, "schema")), nil
}

func (p analysis) docs(w window) ([]conv.Object, error) {
	var docs []conv.Object
	if p.args["queryType"] == "ppl" {
		query := cmp.Or(conv.String(p.args["ppl"]), "source="+p.index)
		if p.field != "" {
			cmds := strings.Split(query, "|")
			where := fmt.Sprintf("WHERE `%s` >= '%s' AND `%s` <= '%s'", p.field, pplTime(w.start), p.field, pplTime(w.end))
			parts := []string{strings.TrimSpace(cmds[0]), where}
			for _, cmd := range cmds[1:] {
				if cmd = strings.TrimSpace(cmd); cmd != "" {
					parts = append(parts, cmd)
				}
			}
			query = strings.Join(parts, " | ")
		}
		rows, schema, err := p.ppl(fmt.Sprintf("%s | head %d", query, p.size))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			d := conv.Object{}
			for i, x := range conv.List(row) {
				if i < len(schema) {
					d[conv.String(conv.Get(schema[i], "name"))] = x
				}
			}
			docs = append(docs, d)
		}
	} else {
		query, err := p.query(w)
		if err != nil {
			return nil, err
		}
		res, err := p.c.Request("POST", opensearch.Segment(p.index)+"/_search", nil, conv.Object{"query": query, "size": p.size, "_source": true})
		if err != nil {
			return nil, err
		}
		for _, hit := range conv.List(conv.Get(res, "hits", "hits")) {
			docs = append(docs, conv.Map(conv.Get(hit, "_source")))
		}
	}
	return docs, nil
}

func (p analysis) mapping() (conv.Object, error) {
	res, err := p.c.Request("GET", opensearch.Segment(p.index)+"/_mapping", nil, nil)
	if err != nil {
		return nil, err
	}
	out := conv.Object{}
	var walk func(string, conv.Object)
	walk = func(prefix string, props conv.Object) {
		for k, v := range props {
			if t := conv.Get(v, "type"); t != nil {
				out[prefix+k] = t
			}
			walk(prefix+k+".", conv.Map(conv.Get(v, "properties")))
		}
	}
	for _, idx := range conv.Map(res) {
		walk("", conv.Map(conv.Get(idx, "mappings", "properties")))
	}
	return out, nil
}

func (p analysis) noData(w window, types conv.Object) error {
	prefix := fmt.Sprintf("No data found for %s time range. The timeField '%s'", w.label, p.field)
	if types[p.field] != nil {
		return errors.New(prefix + " exists in the index, so the time range is likely the problem: no documents fall within the requested time range. Try widening the time range.")
	}
	fields := []any{}
	for _, k := range conv.Keys(types) {
		if types[k] == "date" || types[k] == "date_nanos" {
			fields = append(fields, k)
		}
	}
	return fmt.Errorf("%s does not exist in this index, so no documents could match (this is a timeField problem, not a time range problem). Retry with one of the actual date fields in the index: %s", prefix, conv.Repr(fields))
}

func numeric(t any) bool {
	return slices.Contains([]string{"byte", "short", "integer", "long", "float", "double", "half_float", "scaled_float", "unsigned_long"}, conv.String(t))
}

func (p analysis) hasBase() bool { return p.base.start != "" && p.base.end != "" }
func top(rows []conv.Object, n int, score func(conv.Object) float64) []conv.Object {
	slices.SortStableFunc(rows, func(a, b conv.Object) int { return cmp.Compare(score(b), score(a)) })
	return rows[:min(n, len(rows))]
}
