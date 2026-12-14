// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"
)

func Validate(key string, a conv.Object) error {
	if key == "AddAgenticMemoriesTool" {
		kind := conv.String(a["payload_type"])
		need, forbid := "messages", "structured_data"
		if kind == "data" {
			need, forbid = forbid, need
		}
		if kind == "data" || kind == "conversational" {
			if _, ok := a[need]; !ok {
				return fmt.Errorf("'%s' field is required when payload_type is '%s'", need, kind)
			}
			if _, ok := a[forbid]; ok {
				return fmt.Errorf("'%s' should not be provided when payload_type is '%s'", forbid, kind)
			}
		}
		for _, field := range []string{"messages", "structured_data", "binary_data"} {
			if _, ok := a[field]; ok {
				return nil
			}
		}
		return errors.New("At least one content field (messages, structured_data, or binary_data) must be provided")
	}
	if key == "UpdateAgenticMemoryTool" {
		kind := conv.String(a["type"])
		groups := map[string][]string{"working": {"messages", "structured_data", "binary_data"}, "long-term": {"memory"}, "sessions": {"summary", "agents", "additional_info"}}
		for k, fields := range groups {
			if k != kind {
				for _, f := range fields {
					if _, ok := a[f]; ok {
						return fmt.Errorf("Field '%s' should not be provided when updating %s memory", f, kind)
					}
				}
			}
		}
		if kind != "sessions" {
			fields := append(groups[kind], "tags", "metadata")
			if !slices.ContainsFunc(fields, func(f string) bool { _, ok := a[f]; return ok }) {
				return fmt.Errorf("At least one field (%s) must be provided for updating %s memory", strings.Join(fields, ", "), kind)
			}
		}
	}
	return nil
}

func quote(v any) string { return strings.ReplaceAll(url.QueryEscape(conv.String(v)), "+", "%20") }
func Agentic(c *opensearch.Client, key string, a conv.Object) (string, error) {
	path := "/_plugins/_ml/memory_containers/" + quote(a["memory_container_id"]) + "/memories"
	if a["type"] != nil {
		path += "/" + quote(a["type"])
	}
	if a["id"] != nil {
		path += "/" + quote(a["id"])
	}
	var body any = conv.Without(a, "memory_container_id", "type", "id")
	var method, msg string
	switch key {
	case "CreateAgenticMemorySessionTool":
		method, msg = "POST", "Session created"
		path += "/sessions"
	case "AddAgenticMemoriesTool":
		method, msg = "POST", "Memories added"
	case "GetAgenticMemoryTool":
		method, msg, body = "GET", fmt.Sprintf("Memory %s (%s)", a["id"], a["type"]), nil
	case "UpdateAgenticMemoryTool":
		method, msg = "PUT", "Memory updated"
	case "DeleteAgenticMemoryByIDTool":
		method, msg, body = "DELETE", "Memory deleted", nil
	case "DeleteAgenticMemoryByQueryTool":
		method, msg = "POST", "Memories deleted by query"
		path += "/_delete_by_query"
	case "SearchAgenticMemoryTool":
		method, msg = "GET", fmt.Sprintf("Search results (%s)", a["type"])
		path += "/_search"
	}
	v, err := c.Request(method, path, nil, body)
	return msg + ":\n" + conv.JSON(v), err
}

const recencyScript = "double relevance = _score;long now = params.now_ms;long created = doc['created_at'].value.toInstant().toEpochMilli();double ageHours = (now - created) / 3600000.0;double decay = Math.exp(-0.693 * Math.max(0, ageHours - params.offset_hours) / params.half_life_hours);return relevance * decay;"

func memoryQuery(a, scope conv.Object, tags []string) conv.Object {
	var filters []conv.Object
	for _, k := range []string{"user_id", "agent_id", "session_id"} {
		if scope[k] != nil {
			filters = append(filters, conv.Object{"term": conv.Object{k: scope[k]}})
		}
	}
	for _, tag := range tags {
		filters = append(filters, conv.Object{"term": conv.Object{"tags": tag}})
	}
	all := strings.TrimSpace(conv.String(a["query"]))
	rank := all != "" && all != "*"
	order := "created_at"
	query := conv.Object{"match_all": conv.Object{}}
	if rank {
		query = conv.Object{"match": conv.Object{"memory_text": a["query"]}}
		order = "_score"
	}
	if len(filters) > 0 {
		query = conv.Object{"bool": conv.Object{"must": query, "filter": filters}}
	}
	if rank {
		params := conv.Object{"now_ms": time.Now().UnixMilli(), "offset_hours": 24, "half_life_hours": 168}
		for _, k := range []string{"offset_hours", "half_life_hours"} {
			if v := a["recency_"+k]; v != nil {
				params[k] = v
			}
		}
		query = conv.Object{"script_score": conv.Object{"query": query, "script": conv.Object{"source": recencyScript, "lang": "painless", "params": params}}}
	}
	return conv.Object{"size": min(cmp.Or(conv.Int(a["size"]), 10), 100), "sort": []conv.Object{{order: conv.Object{"order": "desc"}}}, "_source": true, "query": query}
}

func Execute(ctx context.Context, c *opensearch.Client, profile, key string, a conv.Object) (string, error) {
	index := cmp.Or(conv.Env("MEMORY_INDEX_NAME"), "agent-memory")
	path := opensearch.Segment(index)
	if key == "DeleteMemoryTool" {
		v, err := c.Request("DELETE", path+"/_doc/"+quote(a["memory_id"]), nil, nil)
		return fmt.Sprintf("Memory %s deleted (result: %s).", a["memory_id"], cmp.Or(conv.String(conv.Get(v, "result")), "unknown")), err
	}
	scope := conv.Object{}
	for _, k := range []string{"user_id", "agent_id", "session_id"} {
		v := conv.String(a[k])
		if k != "session_id" && v == "" {
			v = conv.Env("MEMORY_" + strings.ToUpper(k))
		}
		if v != "" {
			scope[k] = v
		}
	}
	rawTags := conv.String(a["tags"])
	tags := conv.Split(rawTags)
	exists, err := c.Request("HEAD", path, nil, nil)
	if key == "SaveMemoryTool" {
		if exists != true {
			if err := createMemoryIndex(ctx, c, profile, a, index); err != nil {
				return "", err
			}
		}
		now := time.Now().UTC().Format("2006-01-02T15:04:05.000000-07:00")
		scope["memory_text"] = a["memory"]
		scope["created_at"] = now
		scope["updated_at"] = now
		if rawTags != "" {
			scope["tags"] = tags
		}
		v, err := c.Request("POST", path+"/_doc", nil, scope)
		return fmt.Sprintf("Memory saved (id: %s):\n\"%s\"", cmp.Or(conv.String(conv.Get(v, "_id")), "unknown"), a["memory"]), err
	}
	if err != nil {
		return "", err
	}
	if exists != true {
		return "No memories found. The memory index has not been created yet. Use SaveMemoryTool to store your first memory.", nil
	}
	v, err := c.Request("POST", path+"/_search", nil, memoryQuery(a, scope, tags))
	if err != nil {
		return "", err
	}
	var results []conv.Object
	for _, hit := range conv.List(conv.Get(v, "hits", "hits")) {
		src := conv.Map(conv.Get(hit, "_source"))
		row := conv.Object{}
		for _, k := range []string{"user_id", "agent_id", "session_id", "tags"} {
			switch value := src[k].(type) {
			case string:
				if value != "" {
					row[k] = value
				}
			case []any:
				if len(value) != 0 {
					row[k] = value
				}
			}
		}
		row["id"] = conv.Get(hit, "_id")
		row["score"] = conv.Get(hit, "_score")
		row["memory"] = conv.String(src["memory_text"])
		row["created_at"] = src["created_at"]
		results = append(results, row)
	}
	if len(results) == 0 {
		return "No matching memories found.", nil
	}
	return fmt.Sprintf("Found %d matching memories:\n%s", len(results), conv.JSON(results)), nil
}
