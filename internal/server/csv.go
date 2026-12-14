// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/json"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
)

// Keep array and aggregation values in wire order when embedding JSON in CSV.
func flatten(row map[string]string, prefix string, src map[string]json.RawMessage) {
	for k, v := range src {
		name := prefix + k
		switch v[0] {
		case '{':
			var nested map[string]json.RawMessage
			if json.Unmarshal(v, &nested) == nil {
				flatten(row, name+".", nested)
			}
		case '[':
			dec := json.NewDecoder(bytes.NewReader(v))
			_, _ = dec.Token()
			var first map[string]json.RawMessage
			if dec.More() && dec.Decode(&first) == nil {
				flatten(row, name+".", first)
			}
			row[name] = conv.FormatJSON(v, true)
		default:
			row[name] = csvScalar(v)
		}
	}
}

func csvScalar(raw json.RawMessage) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&v) != nil || v == nil {
		return ""
	}
	return conv.Plain(v)
}

// Python's csv.DictWriter preserves leading spaces and embedded CR and LF.
// encoding/csv with UseCRLF rewrites newlines inside quoted fields as well.
func writeCSVRow(b *strings.Builder, values []string) {
	for i, value := range values {
		if i > 0 {
			b.WriteByte(',')
		}
		if strings.ContainsAny(value, ",\"\r\n") {
			b.WriteByte('"')
			b.WriteString(strings.ReplaceAll(value, "\"", "\"\""))
			b.WriteByte('"')
		} else {
			b.WriteString(value)
		}
	}
	b.WriteString("\r\n")
}

func searchCSV(raw json.RawMessage) string {
	type hit struct {
		Index  string                     `json:"_index"`
		ID     string                     `json:"_id"`
		Score  json.RawMessage            `json:"_score"`
		Source map[string]json.RawMessage `json:"_source"`
	}
	var data struct {
		Hits         struct{ Hits []hit }
		Aggregations json.RawMessage
	}
	if json.Unmarshal(raw, &data) != nil {
		return "No search results to convert"
	}
	hits := data.Hits.Hits
	if len(hits) == 0 {
		if data.Aggregations != nil {
			return conv.FormatJSON(data.Aggregations, false)
		}
		return "No search results to convert"
	}
	fields := conv.Object{"_index": nil, "_id": nil, "_score": nil}
	rows := make([]map[string]string, len(hits))
	for i, h := range hits {
		row := map[string]string{"_id": h.ID, "_index": h.Index, "_score": csvScalar(h.Score)}
		flatten(row, "", h.Source)
		rows[i] = row
		for k := range row {
			fields[k] = nil
		}
	}
	var b strings.Builder
	cols := conv.Keys(fields)
	writeCSVRow(&b, cols)
	values := make([]string, len(cols))
	for _, r := range rows {
		for i, k := range cols {
			values[i] = r[k]
		}
		writeCSVRow(&b, values)
	}
	if data.Aggregations != nil {
		return "SEARCH HITS:\n" + b.String() + "\n\nAGGREGATIONS:\n" + conv.FormatJSON(data.Aggregations, false)
	}
	return b.String()
}
