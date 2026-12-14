// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"math"
	"strings"
	"testing"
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
	dist := distributionFor([]object{{"a": object{"b": "ok"}}, {"a": object{"b": "ok"}}, {}}, "a.b")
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
	p := analysis{field: "time", args: object{"dsl": `{"query":{"match":{"country":"DE"}}}`}}
	q, err := p.query(window{"2025-01-01", "2025-01-02", "selection"})
	if err != nil || len(list(get(q, "bool", "must"))) != 2 {
		t.Fatal(q, err)
	}
	if err := p.noData(p.sel, object{"timestamp": "date"}); !strings.Contains(err.Error(), "timestamp") {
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
	if err != nil || get(v, "BASE", "a") != "start -> end" || get(v, "EXCEPTIONAL", "c") != "panic" || len(obj(v["EXCEPTIONAL"])) != 1 {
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

func TestValidation(t *testing.T) {
	cleanEnv(t)
	t.Setenv("OPENSEARCH_ENABLED_CATEGORIES", "agentic_memory,search_relevance,analytics")
	t.Setenv("OPENSEARCH_MEMORY_CONTAINER_ID", "default")
	s := testApp(t)
	a, err := s.arguments(s.enabled["GetAgenticMemoryTool"], []byte(`{"type":"working","id":"abc"}`))
	if err != nil || a["memory_container_id"] != "default" {
		t.Fatal(a, err)
	}
	for _, tc := range []struct{ name, raw string }{
		{"UpdateAgenticMemoryTool", `{"type":"working","id":"a","memory":"bad"}`},
		{"UpdateAgenticMemoryTool", `{"type":"long-term","id":"a"}`},
		{"AddAgenticMemoriesTool", `{"payload_type":"conversational"}`},
		{"AddAgenticMemoriesTool", `{"payload_type":"data","messages":[],"structured_data":{}}`},
		{"SampleQuerySetTool", `{"sampling":"wrong","name":"a"}`},
		{"PPLQueryTool", `{"query":"foo","size":-1}`},
		{"SearchIndexTool", `{"index":"logs"}`},
	} {
		if _, err := s.arguments(s.enabled[tc.name], []byte(tc.raw)); err == nil {
			t.Error(tc)
		}
	}
	for _, kind := range []string{"PAIRWISE_COMPARISON", "POINTWISE_EVALUATION", "HYBRID_OPTIMIZER"} {
		if _, err := experiment(object{"experiment_type": kind, "search_configuration_ids": "[\"one\"]"}); err == nil {
			t.Error(kind)
		}
	}
	if _, err := generatedBody("invalid", false); err == nil {
		t.Fatal("expected invalid body")
	}
}
