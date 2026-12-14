// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"opensearch-mcp-server-go/internal/analytics"
	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/memory"
	"opensearch-mcp-server-go/internal/opensearch"
	"opensearch-mcp-server-go/internal/relevance"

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
		attrs := []any{"event_type", "tool_execution", "tool_name", name, "duration_ms", float64(time.Since(start).Microseconds()/10) / 100, "client_name", clientName}
		if t != nil {
			attrs = append(attrs, "tool_key", t.Key)
		}
		if err != nil {
			text = err.Error()
			if operation != "" {
				text = "Error " + operation + ": " + text
				fields := []any{"event_type", "tool_error", "tool_name", t.Key, "exception_type", fmt.Sprintf("%T", err), "status", "error"}
				var apiErr *opensearch.ResponseError
				if errors.As(err, &apiErr) {
					fields = append(fields, "status_code", apiErr.Status)
					if causes := conv.List(conv.Get(apiErr.Detail, "error", "root_cause")); len(causes) > 0 {
						fields = append(fields, "root_cause", conv.Get(causes[0], "type"))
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
	if s.backend.OAuth != nil && h == nil {
		err = errors.New("OAuth tool calls require an authenticated HTTP request")
		return
	}
	a, e := s.arguments(t, raw)
	if e != nil {
		err = e
		kind = "ValidationError"
		return
	}
	if !slices.Contains(s.Serverless, t.Key) && s.backend.Serverless(a, h) {
		err = fmt.Errorf("'%s' is not supported on OpenSearch Serverless, which does not implement cluster, node, or monitoring APIs.", name)
		kind = "ServerlessUnsupportedToolError"
		return
	}
	operation = t.Operation
	if t.MultiOnly {
		n := s.clusterNames
		if s.backend.HeaderAuth {
			_, n, err = opensearch.HeaderSources(h)
		}
		text = "Available clusters:\n" + conv.JSON(n)
		return
	}
	if t.Key == "GenericOpenSearchApiTool" {
		if err = s.validateAPI(a); err != nil {
			return
		}
		operation = fmt.Sprintf("calling OpenSearch API (%s %s)", a["method"], a["path"])
	}
	c, e := s.backend.Connect(ctx, a, h)
	if e != nil {
		err = e
		return
	}
	defer c.Close()
	if t.Key != "GenericOpenSearchApiTool" && !t.Memory && !slices.Contains(s.Categories["skills"], t.Key) {
		if version := c.Version(); !t.compatible(version) {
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
		text, err = memory.Execute(ctx, c, s.profile, t.Key, a)
	case slices.Contains(s.Categories["skills"], t.Key):
		text, err = analytics.Execute(c, t.Key, a)
	case slices.Contains(s.Categories["search_relevance"], t.Key):
		text, err = relevance.Execute(c, t.Key, a)
	case slices.Contains(s.Categories["agentic_memory"], t.Key):
		text, err = memory.Agentic(c, t.Key, conv.Without(a, conv.Keys(s.Base)...))
	case len(t.endpoints) > 0:
		text, err = t.generated(c, conv.Without(a, conv.Keys(s.Base)...))
	default:
		text, err = t.core(c, a, raw)
	}
	return
}

func (s *app) validateAPI(a conv.Object) error {
	m := strings.ToUpper(conv.String(a["method"]))
	if !slices.Contains([]string{"GET", "POST", "PUT", "DELETE", "HEAD", "PATCH"}, m) {
		return fmt.Errorf("Invalid HTTP method %q. Valid methods are: GET, POST, PUT, DELETE, HEAD, PATCH", a["method"])
	}
	if !s.write && m != "GET" && m != "HEAD" {
		return fmt.Errorf("Write operations are disabled. Method %q is not allowed.", m)
	}
	if !strings.HasPrefix(conv.String(a["path"]), "/") {
		return errors.New("API path must start with \"/\"")
	}
	return nil
}

func (t *tool) core(c *opensearch.Client, a conv.Object, args json.RawMessage) (string, error) {
	idx, metric := conv.String(a["index"]), conv.String(a["metric"])
	index := opensearch.Segment(idx)
	method, path, msg := "GET", "", ""
	var body any
	q := conv.Object{}
	var headers conv.Object
	switch t.Key {
	case "GenericOpenSearchApiTool":
		method, path = strings.ToUpper(conv.String(a["method"])), conv.String(a["path"])
		body = a["body"]
		q = conv.Map(a["query_params"])
		headers = conv.Map(a["headers"])
		msg = fmt.Sprintf("OpenSearch API Response (%s %s)", method, path)
		if len(q) > 0 {
			var params map[string]json.RawMessage
			_ = json.Unmarshal(args, &params)
			order := conv.ObjectOrder(json.NewDecoder(bytes.NewReader(params["query_params"])))
			msg += " with query params: " + conv.ReprObject(q, order)
		}
	case "ListIndexTool":
		if idx == "" || !conv.Bool(a["include_detail"]) {
			return listIndices(c, index, conv.Bool(a["include_detail"]))
		}
		path = index
		msg = "Index information for " + idx
	case "IndexMappingTool":
		path = index + "/_mapping"
		msg = "Mapping for " + idx
	case "SearchIndexTool":
		query, err := conv.ParseJSON(a["query_dsl"])
		if err != nil {
			return "", err
		}
		if conv.Map(query) == nil {
			if conv.List(query) != nil {
				return "", errors.New("list indices must be integers or slices, not str")
			}
			return "", fmt.Errorf("'%s' object does not support item assignment", conv.PythonType(query))
		}
		conv.Map(query)["size"] = min(t.Limit, conv.Int(a["size"]))
		body = conv.NormalizeQueryNumbers(query)
		method = "POST"
		path = index + "/_search"
		if v := conv.Env("OPENSEARCH_QUERY_TIMEOUT"); v != "" {
			q["cancel_after_time_interval"] = v
		}
		msg = "Search results from " + idx + " (JSON format)"
	case "PPLQueryTool":
		query := conv.String(a["query"])
		if size := min(t.Limit, conv.Int(a["size"])); size != 0 {
			query += fmt.Sprintf(" | head %d", size)
		}
		if format := conv.String(a["format"]); format != "" && format != "jdbc" {
			q["format"] = format
		}
		method, path, body, msg = "POST", "/_plugins/_ppl", conv.Object{"query": query}, "PPL query results"
	case "GetClusterStateTool":
		path = "/_cluster/state" + opensearch.Segment(metric) + index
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
		path = index + "/_stats" + opensearch.Segment(metric)
		msg = "Statistics for index: " + idx
	case "GetQueryInsightsTool":
		path = "/_insights/top_queries"
		msg = "Query insights from /_insights/top_queries endpoint"
	case "GetNodesHotThreadsTool":
		path = "/_nodes/hot_threads"
		msg = "Hot threads information from /_nodes/hot_threads endpoint"
	case "GetNodesTool":
		path = "/_nodes" + opensearch.Segment(conv.String(a["node_id"])) + opensearch.Segment(metric)
		msg = "Detailed node information for all nodes"
		if id := conv.String(a["node_id"]); id != "" {
			msg = "Detailed node information for nodes: " + id
		}
	default:
		return catTable(c, t.Key, a)
	}
	if metric != "" && (t.Key == "GetNodesTool" || t.Key == "GetIndexStatsTool") {
		msg += " (metrics: " + metric + ")"
	}
	var raw json.RawMessage
	v, err := c.Send(method, path, q, body, headers, &raw)
	if err != nil {
		return "", err
	}
	if t.Key == "SearchIndexTool" && strings.EqualFold(conv.String(a["format"]), "csv") {
		return "Search results from " + idx + " (CSV format):\n" + searchCSV(raw), nil
	}
	if t.Key == "GetNodesHotThreadsTool" {
		return msg + ":\n" + conv.Plain(v), nil
	}
	return msg + ":\n" + conv.Display(v), nil
}

func listIndices(c *opensearch.Client, index string, detail bool) (string, error) {
	v, err := c.Request("GET", "/_cat/indices"+index, conv.Object{"format": "json"}, nil)
	note := ""
	var e *opensearch.ResponseError
	if errors.As(err, &e) && e.Status == 403 {
		data, err := c.Request("GET", "/_resolve/index"+cmp.Or(index, "/*"), nil, nil)
		if err != nil {
			return "", err
		}
		rows := []any{}
		for _, r := range conv.List(conv.Get(data, "indices")) {
			rows = append(rows, conv.Object{"index": conv.Get(r, "name")})
		}
		v = rows
		note = "\nNote: insufficient permissions for _cat/indices (requires cluster_monitor and indices_monitor). Falling back to _resolve/index. Showing index names only — health, size, and doc count are unavailable."
	} else if err != nil {
		return "", err
	}
	if detail {
		return "All indices information:\n" + conv.JSON(v) + note, nil
	}
	n := []any{}
	for _, r := range conv.List(v) {
		if x, ok := conv.Map(r)["index"]; ok {
			n = append(n, x)
		}
	}
	return "Indices:\n" + conv.JSON(n), nil
}

func catTable(c *opensearch.Client, key string, a conv.Object) (string, error) {
	q := conv.Object{"format": "json"}
	idx := conv.String(a["index"])
	var path, msg, empty string
	var cols []string
	switch key {
	case "GetShardsTool":
		path = "shards" + opensearch.Segment(idx)
		cols = strings.Fields("index shard prirep state docs store ip node")
	case "GetSegmentsTool":
		path = "segments" + opensearch.Segment(idx)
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
		if metrics := conv.String(a["metrics"]); metrics != "" {
			q["h"] = metrics
			msg += " (metrics: " + metrics + ")"
		}
	default:
		return "", fmt.Errorf("Unknown or disabled tool: %s", key)
	}
	var raw json.RawMessage
	data, err := c.Send("GET", "/_cat/"+path, q, nil, nil, &raw)
	if err != nil {
		return "", err
	}
	if v := conv.Get(data, "error"); v != nil {
		return "", errors.New(conv.Display(v))
	}
	rows := conv.List(data)
	if len(cols) == 0 {
		// CAT table headers follow the first row's wire order.
		dec := json.NewDecoder(bytes.NewReader(raw))
		_, _ = dec.Token()
		cols = conv.ObjectOrder(dec)
	}
	if path == "tasks" {
		n := conv.Int(a["limit"])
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
			v, ok := conv.Map(row)[col]
			fields[i] = "N/A"
			if ok {
				fields[i] = conv.Plain(v)
			}
		}
		b.WriteString(strings.Join(fields, " | ") + "\n")
	}
	return b.String(), nil
}
