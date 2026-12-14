// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"math"
	"testing"
)

func checkHealth(t *testing.T, data object) {
	t.Helper()
	requireKeys(t, data, "cluster_name", "status")
	switch data["status"] {
	case "green", "yellow", "red":
	default:
		t.Fatalf("unexpected cluster health %v", data)
	}
}

func entries(t *testing.T, value any, keys ...string) []object {
	t.Helper()
	items, ok := value.([]any)
	if !ok {
		t.Fatalf("expected array, got %T", value)
	}
	var rows []object
	for _, item := range items {
		row, ok := item.(object)
		if !ok {
			t.Fatalf("expected object, got %T", item)
		}
		requireKeys(t, row, keys...)
		rows = append(rows, row)
	}
	return rows
}

func number(t *testing.T, row object, key string) float64 {
	t.Helper()
	v, ok := row[key].(float64)
	if !ok {
		t.Fatalf("expected number in %s, got %v", key, row[key])
	}
	return v
}

func checkDistribution(t *testing.T, value any, comparison bool) {
	rows := entries(t, value, "field", "divergence", "topChanges")
	if len(rows) == 0 {
		t.Fatal("empty distribution")
	}
	for _, row := range rows {
		d := number(t, row, "divergence")
		if d < 0 || comparison && d == 0 {
			t.Errorf("unexpected divergence %v", d)
		}
		for _, change := range entries(t, row["topChanges"], "value", "selectionPercentage") {
			if comparison {
				requireKeys(t, change, "baselinePercentage")
			}
			if v := number(t, change, "selectionPercentage"); v < 0 || v > 1 {
				t.Errorf("invalid selection percentage %v", v)
			}
		}
	}
}

func checkInsights(t *testing.T, value any) {
	for _, row := range entries(t, value, "pattern", "count", "sampleLogs") {
		if _, ok := row["sampleLogs"].([]any); !ok || number(t, row, "count") <= 0 {
			t.Errorf("invalid insight %v", row)
		}
	}
}

func checkDiff(t *testing.T, value any) {
	for _, row := range entries(t, value, "pattern", "selection", "base", "lift") {
		if number(t, row, "selection") < 0 || number(t, row, "base") < 0 || row["lift"] != nil && number(t, row, "lift") <= 0 {
			t.Errorf("invalid pattern difference %v", row)
		}
	}
}

func checkMetrics(t *testing.T, value any) {
	rows := entries(t, value, "field", "changeScore", "selectionPercentiles", "baselinePercentiles", "logRatios")
	if len(rows) == 0 {
		t.Fatal("empty percentile analysis")
	}
	for _, row := range rows {
		if number(t, row, "changeScore") < 0 {
			t.Errorf("negative changeScore in %v", row)
		}
		for _, key := range []string{"selectionPercentiles", "baselinePercentiles", "logRatios"} {
			requireKeys(t, row[key].(object), "p50", "p90")
		}
	}
}

func checkOrder(t *testing.T, value any) {
	prev := math.Inf(1)
	for _, row := range entries(t, value, "changeScore") {
		score := number(t, row, "changeScore")
		if score > prev {
			t.Fatalf("scores out of order: %v after %v", score, prev)
		}
		prev = score
	}
}

func checkPercentiles(t *testing.T, value any) {
	for _, row := range entries(t, value, "selectionPercentiles", "baselinePercentiles", "logRatios") {
		for _, key := range []string{"selectionPercentiles", "baselinePercentiles"} {
			percentiles := row[key].(object)
			if number(t, percentiles, "p90") < number(t, percentiles, "p50") {
				t.Errorf("p90 below p50 in %v", row)
			}
		}
		for _, key := range []string{"p50", "p90"} {
			if number(t, row["logRatios"].(object), key) < 0 {
				t.Errorf("negative log ratio in %v", row)
			}
		}
	}
}
