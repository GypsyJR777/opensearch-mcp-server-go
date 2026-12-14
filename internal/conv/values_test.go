// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package conv

import "testing"

func TestSearchQueryNumbers(t *testing.T) {
	query, err := ParseJSON(`{"query":{"range":{"ts":{"gte":1.7356896e12}}},"values":[1e-5,"1e-5",9223372036854775807]}`)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"query":{"range":{"ts":{"gte":1735689600000}}},"values":[0.00001,"1e-5",9223372036854775807]}`
	if got := JSON(NormalizeQueryNumbers(query)); got != want {
		t.Fatal(got)
	}
}

func TestQueryErrors(t *testing.T) {
	for query, want := range map[string]string{
		"{bad":         "Expecting property name enclosed in double quotes (line 1, col 2)",
		"{\n\"я\":}":   "Expecting value (line 2, col 5)",
		"{\"x\":1":     "Expecting ',' delimiter (line 1, col 7)",
		"{\"q\":\"foo": "Unterminated string starting at (line 1, col 6)",
		"{\"a\":1,}":   "Illegal trailing comma before end of object (line 1, col 7)",
	} {
		if _, err := ParseJSON(query); err == nil || err.Error() != "query is not valid JSON: "+want {
			t.Errorf("%q: %v", query, err)
		}
	}
}
