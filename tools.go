// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var clientPattern = regexp.MustCompile("^[a-zA-Z0-9._-]+$")

func (s *app) call(ctx context.Context, name string, raw json.RawMessage, h http.Header) (result *mcp.CallToolResult) {
	start := time.Now()
	clientName := h.Get("x-mcp-client-name")
	clientName = clientName[:min(64, len(clientName))]
	if !clientPattern.MatchString(clientName) {
		clientName = "unknown"
	}
	var err error
	var text, kind, operation string
	t := s.enabled[name]
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%v", v)
		}
		attrs := []any{"event_type", "tool_execution", "tool_name", name, "duration_ms", elapsed(start), "client_name", clientName}
		if t != nil {
			attrs = append(attrs, "tool_key", t.Key)
		}
		if err != nil {
			text = err.Error()
			if operation != "" {
				text = "Error " + operation + ": " + text
				fields := []any{"event_type", "tool_error", "tool_name", t.Key, "exception_type", fmt.Sprintf("%T", err), "status", "error"}
				var apiErr *responseError
				if errors.As(err, &apiErr) {
					fields = append(fields, "status_code", apiErr.status)
					if causes := list(get(apiErr.detail, "error", "root_cause")); len(causes) > 0 {
						fields = append(fields, "root_cause", get(causes[0], "type"))
					}
				}
				slog.Error("Tool error: "+t.Key+" - "+operation, fields...)
			}
			if kind != "" {
				attrs = append(attrs, "error_type", kind)
			}
			slog.Error("Tool execution failed: "+name, append(attrs, "status", "error")...)
		} else {
			slog.Info("Tool executed: "+name, append(attrs, "status", "success")...)
		}
		result = &mcp.CallToolResult{IsError: err != nil, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	}()
	if t == nil {
		kind = "UnknownToolError"
		err = fmt.Errorf("Unknown or disabled tool: %s", name)
		return
	}
	if s.oauth != nil && h == nil {
		err = errors.New("OAuth tool calls require an authenticated HTTP request")
		return
	}
	a, e := s.arguments(t, raw)
	if e != nil {
		err = e
		kind = "ValidationError"
		return
	}
	if !slices.Contains(s.Serverless, t.Key) && s.serverless(a, h) {
		err = fmt.Errorf("'%s' is not supported on OpenSearch Serverless, which does not implement cluster, node, or monitoring APIs.", name)
		kind = "ServerlessUnsupportedToolError"
		return
	}
	operation = t.Operation
	if t.MultiOnly {
		n := s.clusterNames
		if s.header {
			_, n, err = headerSources(h)
		}
		text = "Available clusters:\n" + jsonText(n)
		return
	}
	if t.Key == "GenericOpenSearchApiTool" {
		if err = s.validateAPI(a); err != nil {
			return
		}
		operation = fmt.Sprintf("calling OpenSearch API (%s %s)", a["method"], a["path"])
	}
	c, e := s.connect(ctx, a, h)
	if e != nil {
		err = e
		return
	}
	defer c.close()
	if t.Key != "GenericOpenSearchApiTool" && !t.Memory && !slices.Contains(s.Categories["skills"], t.Key) {
		if version := c.version(); !t.compatible(version) {
			supported := t.Min + " or later"
			if t.Max != "" {
				supported = t.Min + " to " + t.Max
			}
			err = fmt.Errorf("Tool '%s' is not supported for this OpenSearch version (current version: %s). Supported version: %s.", t.Name, version, supported)
			return
		}
	}
	switch {
	case t.Memory:
		text, err = s.memory(c, t.Key, a)
	case slices.Contains(s.Categories["skills"], t.Key):
		text, err = analyze(c, t.Key, a)
	case slices.Contains(s.Categories["search_relevance"], t.Key):
		text, err = relevance(c, t.Key, a)
	case slices.Contains(s.Categories["agentic_memory"], t.Key):
		text, err = agentic(c, t.Key, mapsWithout(a, keys(s.Base)...))
	case len(t.endpoints) > 0:
		text, err = t.generated(c, mapsWithout(a, keys(s.Base)...))
	default:
		text, err = t.core(c, a, raw)
	}
	return
}

func (s *app) validateAPI(a object) error {
	m := strings.ToUpper(str(a["method"]))
	if !slices.Contains([]string{"GET", "POST", "PUT", "DELETE", "HEAD", "PATCH"}, m) {
		return fmt.Errorf("Invalid HTTP method %q. Valid methods are: GET, POST, PUT, DELETE, HEAD, PATCH", a["method"])
	}
	if !s.write && m != "GET" && m != "HEAD" {
		return fmt.Errorf("Write operations are disabled. Method %q is not allowed.", m)
	}
	if !strings.HasPrefix(str(a["path"]), "/") {
		return errors.New("API path must start with \"/\"")
	}
	return nil
}

func pathPart(v string) string {
	return strings.NewReplacer("%2A", "*", "%2C", ",").Replace(url.PathEscape(v))
}

func segment(v string) string {
	if v == "" {
		return ""
	}
	return "/" + pathPart(v)
}

func (t *tool) core(c *client, a object, args json.RawMessage) (string, error) {
	idx, metric := str(a["index"]), str(a["metric"])
	index := segment(idx)
	method, path, msg := "GET", "", ""
	var body any
	q := object{}
	var headers object
	switch t.Key {
	case "GenericOpenSearchApiTool":
		method, path = strings.ToUpper(str(a["method"])), str(a["path"])
		body = a["body"]
		q = obj(a["query_params"])
		headers = obj(a["headers"])
		msg = fmt.Sprintf("OpenSearch API Response (%s %s)", method, path)
		if len(q) > 0 {
			var params map[string]json.RawMessage
			_ = json.Unmarshal(args, &params)
			order := objectOrder(json.NewDecoder(bytes.NewReader(params["query_params"])))
			msg += " with query params: " + reprObject(q, order)
		}
	case "ListIndexTool":
		if idx == "" || !flagValue(a["include_detail"]) {
			return listIndices(c, index, flagValue(a["include_detail"]))
		}
		path = index
		msg = "Index information for " + idx
	case "IndexMappingTool":
		path = index + "/_mapping"
		msg = "Mapping for " + idx
	case "SearchIndexTool":
		query, err := parseJSON(a["query_dsl"])
		if err != nil {
			return "", err
		}
		if obj(query) == nil {
			if list(query) != nil {
				return "", errors.New("list indices must be integers or slices, not str")
			}
			return "", fmt.Errorf("'%s' object does not support item assignment", pythonType(query))
		}
		obj(query)["size"] = min(t.Limit, integer(a["size"]))
		body = normalizeQueryNumbers(query)
		method = "POST"
		path = index + "/_search"
		if v := env("OPENSEARCH_QUERY_TIMEOUT"); v != "" {
			q["cancel_after_time_interval"] = v
		}
		msg = "Search results from " + idx + " (JSON format)"
	case "PPLQueryTool":
		query := str(a["query"])
		if size := min(t.Limit, integer(a["size"])); size != 0 {
			query += fmt.Sprintf(" | head %d", size)
		}
		if format := str(a["format"]); format != "" && format != "jdbc" {
			q["format"] = format
		}
		method, path, body, msg = "POST", "/_plugins/_ppl", object{"query": query}, "PPL query results"
	case "GetClusterStateTool":
		path = "/_cluster/state" + segment(metric) + index
		msg = "Cluster state information"
		if metric != "" {
			msg += " for metric: " + metric
		}
		if idx != "" {
			msg += ", filtered by index: " + idx
		}
	case "GetIndexInfoTool":
		path = index
		msg = "Detailed information for index: " + idx
	case "GetIndexStatsTool":
		path = index + "/_stats" + segment(metric)
		msg = "Statistics for index: " + idx
	case "GetQueryInsightsTool":
		path = "/_insights/top_queries"
		msg = "Query insights from /_insights/top_queries endpoint"
	case "GetNodesHotThreadsTool":
		path = "/_nodes/hot_threads"
		msg = "Hot threads information from /_nodes/hot_threads endpoint"
	case "GetNodesTool":
		path = "/_nodes" + segment(str(a["node_id"])) + segment(metric)
		msg = "Detailed node information for all nodes"
		if id := str(a["node_id"]); id != "" {
			msg = "Detailed node information for nodes: " + id
		}
	default:
		return catTable(c, t.Key, a)
	}
	if metric != "" && (t.Key == "GetNodesTool" || t.Key == "GetIndexStatsTool") {
		msg += " (metrics: " + metric + ")"
	}
	var raw json.RawMessage
	v, err := c.send(method, path, q, body, headers, &raw)
	if err != nil {
		return "", err
	}
	if t.Key == "SearchIndexTool" && strings.EqualFold(str(a["format"]), "csv") {
		return "Search results from " + idx + " (CSV format):\n" + searchCSV(raw), nil
	}
	if t.Key == "GetNodesHotThreadsTool" {
		return msg + ":\n" + plain(v), nil
	}
	return msg + ":\n" + display(v), nil
}

func listIndices(c *client, index string, detail bool) (string, error) {
	v, err := c.request("GET", "/_cat/indices"+index, object{"format": "json"}, nil)
	note := ""
	var e *responseError
	if errors.As(err, &e) && e.status == 403 {
		data, err := c.request("GET", "/_resolve/index"+cmp.Or(index, "/*"), nil, nil)
		if err != nil {
			return "", err
		}
		rows := []any{}
		for _, r := range list(get(data, "indices")) {
			rows = append(rows, object{"index": get(r, "name")})
		}
		v = rows
		note = "\nNote: insufficient permissions for _cat/indices (requires cluster_monitor and indices_monitor). Falling back to _resolve/index. Showing index names only — health, size, and doc count are unavailable."
	} else if err != nil {
		return "", err
	}
	if detail {
		return "All indices information:\n" + jsonText(v) + note, nil
	}
	n := []any{}
	for _, r := range list(v) {
		if x, ok := obj(r)["index"]; ok {
			n = append(n, x)
		}
	}
	return "Indices:\n" + jsonText(n), nil
}

func catTable(c *client, key string, a object) (string, error) {
	q := object{"format": "json"}
	idx := str(a["index"])
	var path, msg, empty string
	var cols []string
	switch key {
	case "GetShardsTool":
		path = "shards" + segment(idx)
		cols = strings.Fields("index shard prirep state docs store ip node")
	case "GetSegmentsTool":
		path = "segments" + segment(idx)
		cols = strings.Fields("index shard prirep segment generation docs.count docs.deleted size memory.bookkeeping memory.vectors memory.docvalues memory.terms version")
		msg = "Segment information for all indices"
		if idx != "" {
			msg = "Segment information for index: " + idx
		}
	case "GetAllocationTool":
		path = "allocation"
		msg = "Allocation information from /_cat/allocation endpoint"
		empty = "No allocation information found in the cluster."
	case "GetLongRunningTasksTool":
		path = "tasks"
		q["s"] = "running_time:desc"
		empty = "No tasks found in the cluster."
	case "CatNodesTool":
		path = "nodes"
		msg = "Node information for the cluster"
		empty = "No nodes found in the cluster."
		if metrics := str(a["metrics"]); metrics != "" {
			q["h"] = metrics
			msg += " (metrics: " + metrics + ")"
		}
	default:
		return "", fmt.Errorf("Unknown or disabled tool: %s", key)
	}
	var raw json.RawMessage
	data, err := c.send("GET", "/_cat/"+path, q, nil, nil, &raw)
	if err != nil {
		return "", err
	}
	if v := get(data, "error"); v != nil {
		return "", errors.New(display(v))
	}
	rows := list(data)
	if len(cols) == 0 {
		// CAT table headers follow the first row's wire order.
		dec := json.NewDecoder(bytes.NewReader(raw))
		_, _ = dec.Token()
		cols = objectOrder(dec)
	}
	if path == "tasks" {
		n := integer(a["limit"])
		if n < 0 {
			rows = rows[:max(len(rows)+n, 0)]
		} else if n > 0 {
			rows = rows[:min(n, len(rows))]
		}
		msg = fmt.Sprintf("Top %d long-running tasks sorted by running time", len(rows))
	}
	if len(rows) == 0 && empty != "" {
		return empty, nil
	}
	var b strings.Builder
	if msg != "" {
		b.WriteString(msg + ":\n")
	}
	b.WriteString(strings.Join(cols, " | ") + "\n")
	for _, row := range rows {
		fields := make([]string, len(cols))
		for i, col := range cols {
			v, ok := obj(row)[col]
			fields[i] = "N/A"
			if ok {
				fields[i] = plain(v)
			}
		}
		b.WriteString(strings.Join(fields, " | ") + "\n")
	}
	return b.String(), nil
}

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
			row[name] = formatJSON(v, true)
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
	return plain(v)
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
			return formatJSON(data.Aggregations, false)
		}
		return "No search results to convert"
	}
	fields := object{"_index": nil, "_id": nil, "_score": nil}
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
	cols := keys(fields)
	writeCSVRow(&b, cols)
	values := make([]string, len(cols))
	for _, r := range rows {
		for i, k := range cols {
			values[i] = r[k]
		}
		writeCSVRow(&b, values)
	}
	if data.Aggregations != nil {
		return "SEARCH HITS:\n" + b.String() + "\n\nAGGREGATIONS:\n" + formatJSON(data.Aggregations, false)
	}
	return b.String()
}
