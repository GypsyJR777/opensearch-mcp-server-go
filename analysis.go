// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

type window struct{ start, end, label string }
type analysis struct {
	c            *client
	args         object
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
		n := number(strings.TrimSpace(s))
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

func analyze(c *client, key string, a object) (string, error) {
	p := analysis{
		c: c, args: a, index: str(a["index"]), field: str(a["timeField"]), size: 1000,
		sel:  window{str(a["selectionTimeRangeStart"]), str(a["selectionTimeRangeEnd"]), "selection"},
		base: window{str(a["baselineTimeRangeStart"]), str(a["baselineTimeRangeEnd"]), "baseline"},
	}
	if p.index == "" {
		return "", errors.New("Missing required parameter: 'index'")
	}
	if p.sel.start == "" || p.sel.end == "" {
		return "", errors.New("Missing required parameters: 'selectionTimeRangeStart' and 'selectionTimeRangeEnd'")
	}
	var result object
	var err error
	if key == "LogPatternAnalysisTool" {
		p.field = cmp.Or(p.field, "@timestamp")
		p.base = window{str(a["baseTimeRangeStart"]), str(a["baseTimeRangeEnd"]), "baseline"}
		result, err = p.logs()
	} else {
		if a["size"] != nil {
			p.size = integer(a["size"])
		}
		if p.size < 1 || p.size > 10000 {
			return "", fmt.Errorf("Invalid 'size' parameter: '%d', must be a valid integer", p.size)
		}
		if f := str(a["filter"]); f != "" {
			v, e := parseJSON(f)
			if e != nil {
				return "", errors.New("Invalid 'filter' parameter: must be valid JSON")
			}
			if obj(v) != nil {
				p.filters = []any{v}
			} else if list(v) != nil {
				p.filters = list(v)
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
	return key + " result:\n" + jsonText(result), err
}

func (p analysis) query(w window) (object, error) {
	start, err := formatTime(w.start)
	if err != nil {
		return nil, err
	}
	end, err := formatTime(w.end)
	if err != nil {
		return nil, err
	}
	must := []any{object{"range": object{p.field: object{"gte": start, "lte": end, "format": "strict_date_optional_time||epoch_millis"}}}}
	if dsl := str(p.args["dsl"]); dsl != "" {
		d, err := parseJSON(strings.ReplaceAll(dsl, "'", "\""))
		if err != nil {
			return nil, err
		}
		if v := get(d, "query"); v != nil {
			d = v
		}
		must = append(must, d)
	} else {
		for _, f := range p.filters {
			if obj(f) == nil {
				f, err = parseJSON(strings.ReplaceAll(str(f), "'", "\""))
				if err != nil {
					return nil, err
				}
			}
			must = append(must, f)
		}
	}
	return object{"bool": object{"must": must}}, nil
}

func (p analysis) ppl(query string) ([]any, []any, error) {
	v, err := p.c.request("POST", "/_plugins/_ppl", object{"format": "jdbc"}, object{"query": query})
	if err != nil {
		return nil, nil, err
	}
	if e := get(v, "error"); e != nil {
		return nil, nil, fmt.Errorf("PPL query error: %s", cmp.Or(str(get(e, "reason")), display(e)))
	}
	return list(get(v, "datarows")), list(get(v, "schema")), nil
}

func (p analysis) docs(w window) ([]object, error) {
	var docs []object
	if p.args["queryType"] == "ppl" {
		query := cmp.Or(str(p.args["ppl"]), "source="+p.index)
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
			d := object{}
			for i, x := range list(row) {
				if i < len(schema) {
					d[str(get(schema[i], "name"))] = x
				}
			}
			docs = append(docs, d)
		}
	} else {
		query, err := p.query(w)
		if err != nil {
			return nil, err
		}
		res, err := p.c.request("POST", segment(p.index)+"/_search", nil, object{"query": query, "size": p.size, "_source": true})
		if err != nil {
			return nil, err
		}
		for _, hit := range list(get(res, "hits", "hits")) {
			docs = append(docs, obj(get(hit, "_source")))
		}
	}
	return docs, nil
}

func (p analysis) mapping() (object, error) {
	res, err := p.c.request("GET", segment(p.index)+"/_mapping", nil, nil)
	if err != nil {
		return nil, err
	}
	out := object{}
	var walk func(string, object)
	walk = func(prefix string, props object) {
		for k, v := range props {
			if t := get(v, "type"); t != nil {
				out[prefix+k] = t
			}
			walk(prefix+k+".", obj(get(v, "properties")))
		}
	}
	for _, idx := range obj(res) {
		walk("", obj(get(idx, "mappings", "properties")))
	}
	return out, nil
}

func (p analysis) noData(w window, types object) error {
	prefix := fmt.Sprintf("No data found for %s time range. The timeField '%s'", w.label, p.field)
	if types[p.field] != nil {
		return errors.New(prefix + " exists in the index, so the time range is likely the problem: no documents fall within the requested time range. Try widening the time range.")
	}
	fields := []any{}
	for _, k := range keys(types) {
		if types[k] == "date" || types[k] == "date_nanos" {
			fields = append(fields, k)
		}
	}
	return fmt.Errorf("%s does not exist in this index, so no documents could match (this is a timeField problem, not a time range problem). Retry with one of the actual date fields in the index: %s", prefix, repr(fields))
}

func numeric(t any) bool {
	return slices.Contains([]string{"byte", "short", "integer", "long", "float", "double", "half_float", "scaled_float", "unsigned_long"}, str(t))
}

func (p analysis) hasBase() bool { return p.base.start != "" && p.base.end != "" }
func top(rows []object, n int, score func(object) float64) []object {
	slices.SortStableFunc(rows, func(a, b object) int { return cmp.Compare(score(b), score(a)) })
	return rows[:min(n, len(rows))]
}
