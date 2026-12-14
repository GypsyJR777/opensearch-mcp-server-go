// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

func validateMemory(key string, a object) error {
	if key == "AddAgenticMemoriesTool" {
		kind := str(a["payload_type"])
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
		kind := str(a["type"])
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

func quote(v any) string { return strings.ReplaceAll(url.QueryEscape(str(v)), "+", "%20") }
func agentic(c *client, key string, a object) (string, error) {
	path := "/_plugins/_ml/memory_containers/" + quote(a["memory_container_id"]) + "/memories"
	if a["type"] != nil {
		path += "/" + quote(a["type"])
	}
	if a["id"] != nil {
		path += "/" + quote(a["id"])
	}
	var body any = mapsWithout(a, "memory_container_id", "type", "id")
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
	v, err := c.request(method, path, nil, body)
	return msg + ":\n" + jsonText(v), err
}

const recencyScript = "double relevance = _score;long now = params.now_ms;long created = doc['created_at'].value.toInstant().toEpochMilli();double ageHours = (now - created) / 3600000.0;double decay = Math.exp(-0.693 * Math.max(0, ageHours - params.offset_hours) / params.half_life_hours);return relevance * decay;"

func memoryQuery(a, scope object, tags []string) object {
	var filters []object
	for _, k := range []string{"user_id", "agent_id", "session_id"} {
		if scope[k] != nil {
			filters = append(filters, object{"term": object{k: scope[k]}})
		}
	}
	for _, tag := range tags {
		filters = append(filters, object{"term": object{"tags": tag}})
	}
	all := strings.TrimSpace(str(a["query"]))
	rank := all != "" && all != "*"
	order := "created_at"
	query := object{"match_all": object{}}
	if rank {
		query = object{"match": object{"memory_text": a["query"]}}
		order = "_score"
	}
	if len(filters) > 0 {
		query = object{"bool": object{"must": query, "filter": filters}}
	}
	if rank {
		params := object{"now_ms": time.Now().UnixMilli(), "offset_hours": 24, "half_life_hours": 168}
		for _, k := range []string{"offset_hours", "half_life_hours"} {
			if v := a["recency_"+k]; v != nil {
				params[k] = v
			}
		}
		query = object{"script_score": object{"query": query, "script": object{"source": recencyScript, "lang": "painless", "params": params}}}
	}
	return object{"size": min(cmp.Or(integer(a["size"]), 10), 100), "sort": []object{{order: object{"order": "desc"}}}, "_source": true, "query": query}
}

func (s *app) memory(c *client, key string, a object) (string, error) {
	index := cmp.Or(env("MEMORY_INDEX_NAME"), "agent-memory")
	path := segment(index)
	if key == "DeleteMemoryTool" {
		v, err := c.request("DELETE", path+"/_doc/"+quote(a["memory_id"]), nil, nil)
		return fmt.Sprintf("Memory %s deleted (result: %s).", a["memory_id"], cmp.Or(str(get(v, "result")), "unknown")), err
	}
	scope := object{}
	for _, k := range []string{"user_id", "agent_id", "session_id"} {
		v := str(a[k])
		if k != "session_id" && v == "" {
			v = env("MEMORY_" + strings.ToUpper(k))
		}
		if v != "" {
			scope[k] = v
		}
	}
	tags := split(str(a["tags"]))
	exists, err := c.request("HEAD", path, nil, nil)
	if key == "SaveMemoryTool" {
		if exists != true {
			if err := s.createMemoryIndex(c, a, index); err != nil {
				return "", err
			}
		}
		now := time.Now().UTC().Format("2006-01-02T15:04:05.000000-07:00")
		scope["memory_text"] = a["memory"]
		scope["created_at"] = now
		scope["updated_at"] = now
		if len(tags) > 0 {
			scope["tags"] = tags
		}
		v, err := c.request("POST", path+"/_doc", nil, scope)
		return fmt.Sprintf("Memory saved (id: %s):\n\"%s\"", cmp.Or(str(get(v, "_id")), "unknown"), a["memory"]), err
	}
	if err != nil {
		return "", err
	}
	if exists != true {
		return "No memories found. The memory index has not been created yet. Use SaveMemoryTool to store your first memory.", nil
	}
	v, err := c.request("POST", path+"/_search", nil, memoryQuery(a, scope, tags))
	if err != nil {
		return "", err
	}
	var results []object
	for _, hit := range list(get(v, "hits", "hits")) {
		src := obj(get(hit, "_source"))
		row := pick(src, "user_id", "agent_id", "session_id", "tags")
		row["id"] = get(hit, "_id")
		row["score"] = get(hit, "_score")
		row["memory"] = str(src["memory_text"])
		row["created_at"] = src["created_at"]
		results = append(results, row)
	}
	if len(results) == 0 {
		return "No matching memories found.", nil
	}
	return fmt.Sprintf("Found %d matching memories:\n%s", len(results), jsonText(results)), nil
}
