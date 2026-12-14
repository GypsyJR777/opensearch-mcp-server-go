// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"opensearch-mcp-server-go/internal/conv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func cleanEnv(t *testing.T) {
	t.Helper()
	for _, s := range os.Environ() {
		key, _, _ := strings.Cut(s, "=")
		if strings.HasPrefix(key, "OPENSEARCH_") || strings.HasPrefix(key, "AWS_") || strings.HasPrefix(key, "MEMORY_") || strings.HasPrefix(key, "MCP_OAUTH_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func testApp(t *testing.T, args ...string) *app {
	t.Helper()
	o, err := parseOptions(args)
	if err != nil {
		t.Fatal(err)
	}
	s, err := loadApp(o)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("testdata/openapi.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.readSpec(data); err != nil {
		t.Fatal(err)
	}
	if err = s.register(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func callTool(t *testing.T, s *app, name string, args conv.Object, h http.Header, wantError bool) string {
	t.Helper()
	r := s.call(t.Context(), name, json.RawMessage(conv.JSON(args)), h)
	text := r.Content[0].(*mcp.TextContent).Text
	if r.IsError != wantError {
		t.Fatalf("%s: unexpected isError=%t: %s", name, r.IsError, text)
	}
	return text
}

func fixture(t *testing.T, contents string) string {
	path := filepath.Join(t.TempDir(), "settings.yaml")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCatalog(t *testing.T) {
	cleanEnv(t)
	s := testApp(t)
	if len(s.enabled) != 9 || !strings.Contains(s.instructions, "opensearch_url") {
		t.Fatal(s.instructions, len(s.enabled))
	}
	for _, tool := range s.advertised {
		schema := conv.Map(tool.InputSchema)
		if !slices.Contains(conv.Names(schema["required"]), "opensearch_url") || conv.Get(schema, "properties", "opensearch_cluster_name") != nil || tool.Meta["category"] != "core_tools" {
			t.Error(tool.Name)
		}
	}
	t.Setenv("OPENSEARCH_ENABLED_CATEGORIES", "analytics,agentic_memory,search_relevance")
	t.Setenv("OPENSEARCH_SETTINGS_ALLOW_WRITE", "false")
	s = testApp(t, "--tool.ListIndexTool.display_name=MyList", "--tool.ListIndexTool.args.index.description", "My index")
	if s.enabled["MyList"] == nil || conv.Get(s.enabled["MyList"].Schema, "properties", "index", "description") != "My index" || s.enabled["CreateQuerySetTool"] != nil || s.enabled["PPLQueryTool"] == nil {
		t.Fatal("overrides or write filter")
	}
	for _, method := range []string{"POST", "put", "DELETE", "PATCH"} {
		if text := callTool(t, s, "GenericOpenSearchApiTool", conv.Object{"path": "/", "method": method}, nil, true); !strings.Contains(text, "Write operations are disabled") {
			t.Fatal(text)
		}
	}
	t.Setenv("OPENSEARCH_SETTINGS_ALLOW_WRITE_CATEGORIES", "search_relevance")
	if testApp(t).enabled["CreateQuerySetTool"] == nil {
		t.Fatal("category exemption")
	}
	t.Setenv("AWS_OPENSEARCH_SERVERLESS", "true")
	s = testApp(t)
	if s.enabled["ClusterHealthTool"] != nil || s.enabled["PPLQueryTool"] == nil {
		t.Fatal("serverless capabilities")
	}
}

func TestMulti(t *testing.T) {
	cleanEnv(t)
	path := fixture(t, `clusters:
  beta:
    opensearch_url: https://example.invalid
    is_serverless: true
  alpha:
    opensearch_url: https://example.invalid
tools:
  SearchIndexTool:
    display_name: Find
tool_filters:
  disabled_tools: [ListIndexTool]
  enabled_categories: [analytics]
`)
	s := testApp(t, "--mode", "multi", "--config", path)
	if s.enabled["Find"] == nil || s.enabled["ListIndexTool"] != nil || s.enabled["PPLQueryTool"] == nil || conv.Get(s.enabled["Find"].Schema, "properties", "opensearch_url") != nil {
		t.Fatal("multi-mode registry")
	}
	if got := callTool(t, s, "ListClustersTool", conv.Object{}, nil, false); got != "Available clusters:\n[\"beta\",\"alpha\"]" {
		t.Fatal(got)
	}
	for _, x := range []struct {
		name, expected string
		args           conv.Object
	}{
		{"ClusterHealthTool", "not supported on OpenSearch Serverless", conv.Object{"opensearch_cluster_name": "beta"}},
		{"Find", "Missing required fields", conv.Object{}},
		{"ListIndexTool", "Unknown or disabled tool", conv.Object{}},
		{"GetShardsTool", "not found in configuration", conv.Object{"opensearch_cluster_name": "missing", "index": "logs"}},
	} {
		if text := callTool(t, s, x.name, x.args, nil, true); !strings.Contains(text, x.expected) {
			t.Fatal(text)
		}
	}
}

func TestHeaderClusters(t *testing.T) {
	cleanEnv(t)
	t.Setenv("OPENSEARCH_HEADER_AUTH", "true")
	s := testApp(t, "--mode=multi")
	h := http.Header{}
	h.Set("opensearch-url", "https://first.invalid, https://second.invalid")
	h.Set("opensearch-cluster-name", "First,Second")
	h.Set("aws-service-name", "aoss,es")
	h.Set("aws-region", "r1,r2")
	h.Set("Authorization", "Bearer test")
	if got := callTool(t, s, "ListClustersTool", conv.Object{}, h, false); !strings.Contains(got, `["First","Second"]`) {
		t.Fatal(got)
	}
}

// Expectations captured from the original server with the same HTTP responses.
func TestToolRequests(t *testing.T) {
	cleanEnv(t)
	t.Setenv("MEMORY_TOOLS_ENABLED", "true")
	t.Setenv("OPENSEARCH_ENABLED_TOOLS_REGEX", ".*")
	t.Setenv("OPENSEARCH_NO_AUTH", "true")
	var cases map[string]struct {
		Arguments conv.Object
		Requests  []string
		Prefix    string
		Body      any
	}
	data, err := os.ReadFile("testdata/calls.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []string
	var first []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		if path == "/" {
			fmt.Fprint(w, `{"version":{"number":"3.6.0"}}`)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+path)
		if len(calls) == 1 {
			first, _ = io.ReadAll(r.Body)
		}
		switch {
		case strings.HasPrefix(path, "/_cat/"):
			fmt.Fprint(w, `[{"index":"logs","shard":"1","prirep":"a","state":"up","docs":2,"store":0,"ip":"123","node":"a"}]`)
		case strings.HasSuffix(path, "/_mapping"):
			fmt.Fprint(w, `{"logs":{"mappings":{"properties":{"level":{"type":"keyword"},"n":{"type":"integer"}}}}}`)
		case strings.HasSuffix(path, "/_search"):
			fmt.Fprint(w, `{"hits":{"total":{"value":1},"hits":[{"_source":{"level":"red","n":4},"_id":"d"}]},"aggregations":{"n":{"values":{"50.0":2,"90.0":4}}}}`)
		case strings.HasSuffix(path, "/_count"):
			fmt.Fprint(w, `{"count":1}`)
		case strings.HasSuffix(path, "/_ppl"):
			fmt.Fprint(w, `{"datarows":[["x",2,["y"]]]}`)
		default:
			fmt.Fprint(w, `{"ok":true}`)
		}
	}))
	defer server.Close()
	t.Setenv("OPENSEARCH_URL", server.URL)
	s := testApp(t)
	if len(cases) != 52 || len(s.enabled) != len(cases) {
		t.Fatalf("expected 52 tools, got %d", len(s.enabled))
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mu.Lock()
			calls = nil
			first = nil
			mu.Unlock()
			text := callTool(t, s, name, tc.Arguments, nil, false)
			mu.Lock()
			defer mu.Unlock()
			if !strings.HasPrefix(text, tc.Prefix) || !slices.Equal(calls, tc.Requests) {
				t.Errorf("got %s, %v; want %s, %v", text, calls, tc.Prefix, tc.Requests)
			}
			if tc.Body != nil {
				var v any
				if json.Unmarshal(first, &v) != nil || !reflect.DeepEqual(v, tc.Body) {
					t.Errorf("body %s, want %v", first, tc.Body)
				}
			}
			if name == "MsearchTool" && string(first) != "{}\n{}\n" {
				t.Errorf("bad NDJSON %q", first)
			}
		})
	}
}

func TestTransports(t *testing.T) {
	cleanEnv(t)
	s := testApp(t, "--mode", "multi")
	server := httptest.NewServer(s.handler())
	defer server.Close()
	res, err := http.Get(server.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	for name, tr := range map[string]mcp.Transport{
		"stream": &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp"},
		"sse":    &mcp.SSEClientTransport{Endpoint: server.URL + "/sse"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, tr, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			got, err := session.ListTools(ctx, nil)
			if err != nil || len(got.Tools) != 10 {
				t.Fatal(err, got)
			}
			reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ListClustersTool", Arguments: conv.Object{}})
			if err != nil || reply.IsError || reply.Content[0].(*mcp.TextContent).Text != "Available clusters:\n[]" {
				t.Fatal(err, reply)
			}
		})
	}
}

func TestSearchCSVPreservesValues(t *testing.T) {
	raw := json.RawMessage(`{"hits":{"hits":[{"_id":"1","_index":"logs","_score":1.0,"_source":{"arr":[{"z":"é","a":"🤝"}],"line":"one\ntwo\rthree\r\n\"four\"","space":" leading"}}]},"aggregations":{"city":{"value":"Москва"}}}`)
	want := "SEARCH HITS:\n_id,_index,_score,arr,arr.a,arr.z,line,space\r\n" +
		"1,logs,1.0," + `"[{""z"": ""\u00e9"", ""a"": ""\ud83e\udd1d""}]",🤝,é,` +
		"\"one\ntwo\rthree\r\n\"\"four\"\"\", leading\r\n\n\nAGGREGATIONS:\n" +
		`{"city":{"value":"\u041c\u043e\u0441\u043a\u0432\u0430"}}`
	if got := searchCSV(raw); got != want {
		t.Fatalf("CSV mismatch\n got %q\nwant %q", got, want)
	}
}

func TestMissingAWSProfile(t *testing.T) {
	cleanEnv(t)
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	s := testApp(t)
	a := conv.Object{"opensearch_url": "https://example.invalid", "aws_profile": "absent-for-parity", "aws_region": "us-west-2"}
	_, err := s.backend.Connect(t.Context(), a, nil)
	if err == nil || err.Error() != "Failed to create boto3 session with the requested profile 'absent-for-parity': The config profile (absent-for-parity) could not be found" {
		t.Fatalf("unexpected profile error: %v", err)
	}
}

func TestConcurrentClusterRouting(t *testing.T) {
	cleanEnv(t)
	backend := func(name, version string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, _, ok := r.BasicAuth()
			if !ok || user != name {
				t.Errorf("wrong credentials for %s", name)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/" {
				fmt.Fprintf(w, `{"version":{"number":%q}}`, version)
				return
			}
			fmt.Fprintf(w, `{"cluster_name":%q}`, name)
		}))
	}
	first, second := backend("first", "1.3.20"), backend("second", "3.10.1")
	defer first.Close()
	defer second.Close()
	file := fixture(t, fmt.Sprintf(`clusters:
  first: {opensearch_url: %s, opensearch_username: first, opensearch_password: test}
  second: {opensearch_url: %s, opensearch_username: second, opensearch_password: test}
tool_filters:
  enabled_tools_regex: ['.*']
`, first.URL, second.URL))
	s := testApp(t, "--mode", "multi", "--config", file)
	var wg sync.WaitGroup
	for i := range 12 {
		name := []string{"first", "second"}[i%2]
		wg.Go(func() {
			args := json.RawMessage(conv.JSON(conv.Object{"opensearch_cluster_name": name}))
			result := s.call(t.Context(), "ClusterHealthTool", args, nil)
			if result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, conv.JSON(name)) {
				t.Errorf("unexpected health response for %s: %v", name, result.Content)
			}
			insights := s.call(t.Context(), "GetQueryInsightsTool", args, nil)
			if insights.IsError != (name == "first") || (insights.IsError && !strings.Contains(insights.Content[0].(*mcp.TextContent).Text, "1.3.20")) {
				t.Errorf("unexpected version gating for %s: %v", name, insights.Content)
			}
		})
	}
	wg.Wait()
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
	if _, err := generatedBody("invalid", false); err == nil {
		t.Fatal("expected invalid body")
	}
}
