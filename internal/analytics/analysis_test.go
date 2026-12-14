// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package analytics

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"
)

func TestTimeInputs(t *testing.T) {
	for _, s := range []string{"2021-03-10 04:30:00", "2021-03-10 04:30:00Z", "2021-03-10T04:30:00Z", "2021-03-10T12:30:00+08:00", "2021-03-10T04:30:00", "1615350600", "1615350600000", "1615350600.5"} {
		if v, err := formatTime(s); err != nil || v != "2021-03-10T04:30:00.000Z" {
			t.Error(s, v, err)
		}
	}
	if _, err := formatTime("not a time"); err == nil {
		t.Error("expected an invalid time error")
	}
}

func TestDistributionAndMetrics(t *testing.T) {
	if logRatio(0, 0) != 0 || logRatio(100, 0) != 10 || logRatio(100, 50) != math.Log(2) || logRatio(50, 100) != math.Log(2) {
		t.Fatal("incorrect log ratio")
	}
	dist := distributionFor([]conv.Object{{"a": conv.Object{"b": "ok"}}, {"a": conv.Object{"b": "ok"}}, {}}, "a.b")
	if dist["ok"] != 2.0/3 {
		t.Fatal(dist)
	}
	a := frequencies{}
	for i := range 20 {
		a[fmt.Sprintf("%d.0", i)] = .05
	}
	x, _ := groupNumbers(a, nil)
	if len(x) != 5 {
		t.Fatal(x)
	}
	for _, v := range x {
		if math.Abs(v-.2) > 1e-10 {
			t.Fatal(x)
		}
	}
	p := analysis{field: "time", args: conv.Object{"dsl": `{"query":{"match":{"country":"DE"}}}`}}
	q, err := p.query(window{"2025-01-01", "2025-01-02", "selection"})
	if err != nil || len(conv.List(conv.Get(q, "bool", "must"))) != 2 {
		t.Fatal(q, err)
	}
	if err := p.noData(p.sel, conv.Object{"timestamp": "date"}); !strings.Contains(err.Error(), "timestamp") {
		t.Fatal(err)
	}
}

func TestLogPatterns(t *testing.T) {
	if simplify("ERROR <*> <*> <*> failed") != "ERROR <*> failed" {
		t.Fatal("wildcards")
	}
	counts := patternCounts([]any{[]any{5, "err <*> failed"}, []any{10, "err <*> <*> failed"}, []any{1, "ok"}})
	if counts["err <*> failed"] != 15 {
		t.Fatal(counts)
	}
	diff := differences(frequencies{"p1": 99, "p2": 1}, frequencies{"p1": 1, "p2": 90, "p3": 9})
	if len(diff) != 3 || diff[2]["pattern"] != "p3" || diff[2]["lift"] != nil {
		t.Fatal(diff)
	}
	base := traces([]any{[]any{"a", "start"}, []any{"a", "end"}})
	sel := traces([]any{[]any{"b", "start"}, []any{"b", "end"}, []any{"c", "panic"}, []any{"c", "panic"}})
	v, err := compareTraces(base, sel)
	if err != nil || conv.Get(v, "BASE", "a") != "start -> end" || conv.Get(v, "EXCEPTIONAL", "c") != "panic" || len(conv.Map(v["EXCEPTIONAL"])) != 1 {
		t.Fatal(v, err)
	}
	many := make([]trace, 1001)
	for i := range many {
		many[i] = trace{id: fmt.Sprint(i), patterns: []string{fmt.Sprint(i % 2)}}
	}
	vectorize(many, nil)
	if reps := representatives(many); len(reps) != 2 {
		t.Fatal(len(reps))
	}
}

func TestSingleDistributionMatchesPython(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/logs/_mapping":
			fmt.Fprint(w, `{"logs":{"mappings":{"properties":{"count":{"type":"integer"},"latency":{"type":"float"}}}}}`)
		case "/logs/_search":
			var hits []string
			for i := range 20 {
				hits = append(hits, fmt.Sprintf(`{"_source":{"count":%d,"latency":%d.0}}`, i, i))
			}
			fmt.Fprintf(w, `{"hits":{"hits":[%s]}}`, strings.Join(hits, ","))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	cfg := opensearch.Config{Mode: "multi", Clusters: map[string]conv.Object{"logs": {"opensearch_url": backend.URL, "opensearch_no_auth": true}}}
	c, err := cfg.Connect(t.Context(), conv.Object{"opensearch_cluster_name": "logs"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	text, err := Execute(c, "DataDistributionTool", conv.Object{
		"index": "logs", "queryType": "dsl", "timeField": "ts", "selectionTimeRangeStart": "2025-01-02", "selectionTimeRangeEnd": "2025-01-03",
	})
	// Grouped integer keys have zero divergence in the reference implementation.
	if err != nil || strings.Contains(text, `"field":"count"`) || !strings.Contains(text, `"field":"latency"`) || strings.Count(text, `"baselinePercentage":null`) != 5 {
		t.Fatal(text, err)
	}
}
