// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package analytics

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
)

const errorKeywords = "error err exception failed failure timeout panic fatal critical severe abort aborted aborting crash crashed broken corrupt corrupted invalid malformed unprocessable denied forbidden unauthorized conflict deadlock overflow underflow throttled disk_full insufficient retrying backpressure degraded unexpected unusual missing stale expired mismatch violation"

var wildcardRun = regexp.MustCompile(`<\*>(\s+<\*>)+`)

func simplify(pattern string) string { return wildcardRun.ReplaceAllString(pattern, "<*>") }
func (p analysis) logs() (conv.Object, error) {
	logField, trace, filter := conv.String(p.args["logFieldName"]), conv.String(p.args["traceFieldName"]), conv.String(p.args["filter"])
	if logField == "" {
		return nil, errors.New("Missing required parameters: index, logFieldName, selectionTimeRangeStart, selectionTimeRangeEnd")
	}
	for _, v := range []*string{&p.sel.start, &p.sel.end, &p.base.start, &p.base.end} {
		if *v != "" {
			t, err := formatTime(*v)
			if err != nil {
				return nil, err
			}
			*v = t
		}
	}
	sequence := p.hasBase() && trace != ""
	fetch := func(w window) ([]any, error) {
		q := "source=" + p.index
		if sequence {
			q += " | where " + trace + "!=''"
		}
		q += fmt.Sprintf(" | where %s>'%s' and %s<'%s'", p.field, w.start, p.field, w.end)
		if !sequence && filter != "" {
			q += " | where " + filter
		}
		switch {
		case sequence:
			q += fmt.Sprintf(" | fields %s, %s, %s | patterns %s method=brain variable_count_threshold=3 | fields %s, patterns_field, %s | sort %s", trace, logField, p.field, logField, trace, p.field, p.field)
		case p.hasBase():
			q += fmt.Sprintf(" | fields %s | patterns %s method=brain mode=aggregation variable_count_threshold=3 | fields pattern_count, patterns_field", logField, logField)
		default:
			q += fmt.Sprintf(" | where match(%s, '%s') | head 10000 | fields %s | patterns %s method=brain mode=aggregation max_sample_count=5 variable_count_threshold=3 | fields patterns_field, pattern_count, sample_logs | sort -pattern_count | head 5", logField, errorKeywords, logField, logField)
		}
		rows, _, err := p.ppl(q)
		return rows, err
	}
	if !p.hasBase() {
		rows, err := fetch(p.sel)
		if err != nil {
			return nil, err
		}
		out := []conv.Object{}
		for _, v := range rows {
			if r := conv.List(v); len(r) == 3 {
				out = append(out, conv.Object{"pattern": r[0], "count": r[1], "sampleLogs": r[2]})
			}
		}
		return conv.Object{"logInsights": out}, nil
	}
	if sequence {
		rows, err := fetch(p.sel)
		if err != nil {
			return nil, err
		}
		sel := traces(rows)
		if len(sel) == 0 {
			return conv.Object{"BASE": conv.Object{}, "EXCEPTIONAL": conv.Object{}}, nil
		}
		rows, err = fetch(p.base)
		if err != nil {
			return nil, err
		}
		return compareTraces(traces(rows), sel)
	}
	base, err := fetch(p.base)
	if err != nil {
		return nil, err
	}
	sel, err := fetch(p.sel)
	if err != nil {
		return nil, err
	}
	return conv.Object{"patternMapDifference": differences(patternCounts(base), patternCounts(sel))}, nil
}

func patternCounts(rows []any) frequencies {
	counts := frequencies{}
	tokens := map[string]map[string]bool{}
	for _, v := range rows {
		r := conv.List(v)
		if len(r) != 2 {
			continue
		}
		name := conv.Plain(r[1])
		counts[name] = conv.Number(r[0])
		tokens[name] = map[string]bool{}
		for _, word := range strings.Fields(name) {
			tokens[name][word] = true
		}
	}
	order := union(counts, nil)
	out := frequencies{}
	for i, k := range order {
		if _, ok := counts[k]; !ok {
			continue
		}
		for _, m := range order[i+1:] {
			if _, ok := counts[m]; !ok {
				continue
			}
			common := 0
			for word := range tokens[k] {
				if tokens[m][word] {
					common++
				}
			}
			if float64(common) > .75*float64(len(tokens[k])+len(tokens[m])-common) {
				counts[k] += counts[m]
				delete(counts, m)
			}
		}
		out[simplify(k)] += counts[k]
	}
	return out
}

func differences(base, sel frequencies) []conv.Object {
	a, b := 0.0, 0.0
	for _, v := range sel {
		a += v
	}
	for _, v := range base {
		b += v
	}
	changed, fresh := []conv.Object{}, []conv.Object{}
	if a == 0 {
		return changed
	}
	for _, k := range union(sel, nil) {
		freq := sel[k] / a
		r := conv.Object{"pattern": k, "base": 0, "selection": freq, "lift": nil}
		old, known := base[k]
		if !known {
			fresh = append(fresh, r)
			continue
		}
		if old == 0 || b == 0 || freq == 0 {
			continue
		}
		lift := freq / (old / b)
		lift = max(lift, 1/lift)
		if lift > 3 {
			r["base"] = old / b
			r["lift"] = lift
			changed = append(changed, r)
		}
	}
	slices.SortStableFunc(changed, func(x, y conv.Object) int {
		return cmp.Or(cmp.Compare(conv.Number(y["lift"]), conv.Number(x["lift"])), cmp.Compare(conv.Number(y["selection"]), conv.Number(x["selection"])))
	})
	return append(changed[:min(10, len(changed))], top(fresh, 10, func(r conv.Object) float64 { return conv.Number(r["selection"]) })...)
}
