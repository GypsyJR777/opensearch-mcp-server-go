// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"
)

func TestMemoryContent(t *testing.T) {
	t.Setenv("MEMORY_INDEX_NAME", "memories")
	t.Setenv("MEMORY_USER_ID", "default-user")
	t.Setenv("MEMORY_AGENT_ID", "default-agent")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "HEAD /memories":
			return
		case "POST /memories/_doc":
			var doc conv.Object
			if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
				t.Error(err)
				return
			}
			if doc["user_id"] != "default-user" || doc["agent_id"] != "custom" || doc["memory_text"] != "sample" || doc["created_at"] == nil || doc["created_at"] != doc["updated_at"] {
				t.Errorf("wrong memory document: %v", doc)
			}
			tags, ok := doc["tags"].([]any)
			if !ok || len(tags) != 0 {
				t.Errorf("want an empty tags array for a nonempty delimiter string, got %v", doc)
			}
			fmt.Fprint(w, `{"_id":"a"}`)
		case "POST /memories/_search":
			fmt.Fprint(w, `{"hits":{"hits":[
    {"_id":"a","_score":1,"_source":{"memory_text":"sample","tags":[],"agent_id":"","session_id":"","user_id":""}},
    {"_id":"b","_score":2,"_source":{"memory_text":"other","tags":["blue"],"agent_id":"assistant","session_id":"123","user_id":"user"}}
   ]}}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	cfg := opensearch.Config{Mode: "multi", Clusters: map[string]conv.Object{"test": {"opensearch_url": srv.URL, "opensearch_no_auth": true}}}
	client, err := cfg.Connect(t.Context(), conv.Object{"opensearch_cluster_name": "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	saved, err := Execute(t.Context(), client, "", "SaveMemoryTool", conv.Object{"memory": "sample", "agent_id": "custom", "tags": " , "})
	if err != nil || saved != "Memory saved (id: a):\n\"sample\"" {
		t.Fatalf("save: %q, %v", saved, err)
	}
	result, err := Execute(t.Context(), client, "", "SearchMemoryTool", conv.Object{"query": "*"})
	if err != nil {
		t.Fatal(err)
	}
	prefix, body, _ := strings.Cut(result, "\n")
	var rows []conv.Object
	if json.Unmarshal([]byte(body), &rows) != nil || len(rows) != 2 || prefix != "Found 2 matching memories:" {
		t.Fatal(result)
	}
	if !reflect.DeepEqual(rows[0], conv.Object{"id": "a", "memory": "sample", "score": float64(1), "created_at": nil}) {
		t.Errorf("unexpected empty optional fields: %v", rows[0])
	}
	if rows[1]["user_id"] != "user" || rows[1]["agent_id"] != "assistant" || rows[1]["session_id"] != "123" || !reflect.DeepEqual(rows[1]["tags"], []any{"blue"}) {
		t.Errorf("missing optional fields: %v", rows[1])
	}
}

func TestMemoryQuery(t *testing.T) {
	for _, query := range []string{"*", "", "    "} {
		body := memoryQuery(conv.Object{"query": query}, nil, nil)
		if conv.Get(body, "query", "match_all") == nil || body["size"] != 10 || conv.JSON(body["sort"]) != `[{"created_at":{"order":"desc"}}]` {
			t.Errorf("expected unranked query for %q: %v", query, body)
		}
	}
	scope := conv.Object{"user_id": "u", "agent_id": "a", "session_id": "s"}
	body := memoryQuery(conv.Object{"query": "pizza", "size": 250, "recency_offset_hours": 0, "recency_half_life_hours": 12}, scope, []string{"food", "favorite"})
	score := conv.Get(body, "query", "script_score")
	params := conv.Map(conv.Get(score, "script", "params"))
	if body["size"] != 100 || params["offset_hours"] != 0 || params["half_life_hours"] != 12 || params["now_ms"] == nil || conv.JSON(body["sort"]) != `[{"_score":{"order":"desc"}}]` {
		t.Errorf("wrong ranking: %v", body)
	}
	if conv.Get(score, "query", "bool", "must", "match", "memory_text") != "pizza" {
		t.Errorf("missing match: %v", score)
	}
	if filters := conv.JSON(conv.Get(score, "query", "bool", "filter")); filters != `[{"term":{"user_id":"u"}},{"term":{"agent_id":"a"}},{"term":{"session_id":"s"}},{"term":{"tags":"food"}},{"term":{"tags":"favorite"}}]` {
		t.Errorf("wrong filters: %s", filters)
	}
}
