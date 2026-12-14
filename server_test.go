// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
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
	"testing/iotest"
	"time"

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

func callTool(t *testing.T, s *app, name string, args object, h http.Header, wantError bool) string {
	t.Helper()
	r := s.call(t.Context(), name, json.RawMessage(jsonText(args)), h)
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
		schema := obj(tool.InputSchema)
		if !slices.Contains(names(schema["required"]), "opensearch_url") || get(schema, "properties", "opensearch_cluster_name") != nil || tool.Meta["category"] != "core_tools" {
			t.Error(tool.Name)
		}
	}
	t.Setenv("OPENSEARCH_ENABLED_CATEGORIES", "analytics,agentic_memory,search_relevance")
	t.Setenv("OPENSEARCH_SETTINGS_ALLOW_WRITE", "false")
	s = testApp(t, "--tool.ListIndexTool.display_name=MyList", "--tool.ListIndexTool.args.index.description", "My index")
	if s.enabled["MyList"] == nil || get(s.enabled["MyList"].Schema, "properties", "index", "description") != "My index" || s.enabled["CreateQuerySetTool"] != nil || s.enabled["PPLQueryTool"] == nil {
		t.Fatal("overrides or write filter")
	}
	for _, method := range []string{"POST", "put", "DELETE", "PATCH"} {
		if text := callTool(t, s, "GenericOpenSearchApiTool", object{"path": "/", "method": method}, nil, true); !strings.Contains(text, "Write operations are disabled") {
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
	if s.enabled["Find"] == nil || s.enabled["ListIndexTool"] != nil || s.enabled["PPLQueryTool"] == nil || get(s.enabled["Find"].Schema, "properties", "opensearch_url") != nil {
		t.Fatal("multi-mode registry")
	}
	if got := callTool(t, s, "ListClustersTool", object{}, nil, false); got != "Available clusters:\n[\"beta\",\"alpha\"]" {
		t.Fatal(got)
	}
	for _, x := range []struct {
		name, expected string
		args           object
	}{
		{"ClusterHealthTool", "not supported on OpenSearch Serverless", object{"opensearch_cluster_name": "beta"}},
		{"Find", "Missing required fields", object{}},
		{"ListIndexTool", "Unknown or disabled tool", object{}},
		{"GetShardsTool", "not found in configuration", object{"opensearch_cluster_name": "missing", "index": "logs"}},
	} {
		if text := callTool(t, s, x.name, x.args, nil, true); !strings.Contains(text, x.expected) {
			t.Fatal(text)
		}
	}
}

func TestConnectionIsolation(t *testing.T) {
	cleanEnv(t)
	t.Setenv("OPENSEARCH_USERNAME", "admin")
	t.Setenv("OPENSEARCH_PASSWORD", "secret")
	t.Setenv("AWS_PROFILE", "operator")
	s := testApp(t)
	args := object{"opensearch_url": "https://user:pw@example.invalid/path;sessionid=secret?secret=1"}
	if _, err := s.connect(t.Context(), args, nil); err == nil || !strings.Contains(err.Error(), "No caller-supplied credentials") {
		t.Fatal(err)
	}
	args["opensearch_no_auth"] = true
	c, err := s.connect(t.Context(), args, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "https://example.invalid/path" || c.user != "" || c.creds != nil {
		t.Fatal("inherited credentials")
	}
	t.Setenv("OPENSEARCH_SSRF_GUARD", "true")
	for _, host := range []string{"127.0.0.1", "[::1]", "[::ffff:127.0.0.1]", "[64:ff9b::7f00:1]", "169.254.169.254", "10.0.0.1"} {
		args["opensearch_url"] = "https://" + host
		if _, err := s.connect(t.Context(), args, nil); err == nil || !strings.Contains(err.Error(), "non-public") {
			t.Fatal(host, err)
		}
	}
	t.Setenv("OPENSEARCH_DYNAMIC_CONNECTION", "false")
	s = testApp(t)
	if _, err = s.connect(t.Context(), args, nil); err == nil || !strings.Contains(err.Error(), "overrides are disabled") {
		t.Fatal(err)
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
	if got := callTool(t, s, "ListClustersTool", object{}, h, false); !strings.Contains(got, `["First","Second"]`) {
		t.Fatal(got)
	}
	c, err := s.connect(t.Context(), object{"opensearch_cluster_name": "second"}, h)
	if err != nil || c.base != "https://second.invalid" || c.bearer != "test" {
		t.Fatal(err)
	}
	if !s.serverless(object{"opensearch_cluster_name": "first"}, h) {
		t.Fatal("serverless")
	}
	h.Set("aws-region", "r1")
	if _, err = headerCluster(h, "First"); err == nil {
		t.Fatal("misaligned regions")
	}
	h.Set("opensearch-cluster-name", "First,First")
	if _, _, err = headerSources(h); err == nil {
		t.Fatal("duplicate clusters")
	}
}

// Expectations captured from the original server with the same HTTP responses.
func TestToolRequests(t *testing.T) {
	cleanEnv(t)
	t.Setenv("MEMORY_TOOLS_ENABLED", "true")
	t.Setenv("OPENSEARCH_ENABLED_TOOLS_REGEX", ".*")
	t.Setenv("OPENSEARCH_NO_AUTH", "true")
	var cases map[string]struct {
		Arguments object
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
			reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ListClustersTool", Arguments: object{}})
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

func TestSearchQueryNumbers(t *testing.T) {
	query, err := parseJSON(`{"query":{"range":{"ts":{"gte":1.7356896e12}}},"values":[1e-5,"1e-5",9223372036854775807]}`)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"query":{"range":{"ts":{"gte":1735689600000}}},"values":[0.00001,"1e-5",9223372036854775807]}`
	if got := jsonText(normalizeQueryNumbers(query)); got != want {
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
		if _, err := parseJSON(query); err == nil || err.Error() != "query is not valid JSON: "+want {
			t.Errorf("%q: %v", query, err)
		}
	}
	err := responseError{status: 404, raw: `{"error":{"type":"missing","reason":"no 'index'"},"status":404}`}
	if err.Error() != `NotFoundError(404, '{"error":{"type":"missing","reason":"no \'index\'"},"status":404}')` {
		t.Fatal(err.Error())
	}
}

func TestSingleDistributionMatchesPython(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/logs/_mapping":
			fmt.Fprint(w, `{"logs":{"mappings":{"properties":{"count":{"type":"integer"},"latency":{"type":"float"}}}}}`)
		case "/logs/_search":
			var hits []string
			for i := range 20 {
				hits = append(hits, fmt.Sprintf(`{"_source":{"count":%d,"latency":%d.0}}`, i, i))
			}
			fmt.Fprintf(w, `{"hits":{"hits":[%s]}}`, strings.Join(hits, ","))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	c := &client{ctx: t.Context(), http: backend.Client(), base: backend.URL}
	text, err := analyze(c, "DataDistributionTool", object{
		"index": "logs", "queryType": "dsl", "timeField": "ts", "selectionTimeRangeStart": "2025-01-02", "selectionTimeRangeEnd": "2025-01-03",
	})
	// Grouped integer keys have zero divergence in the reference implementation.
	if err != nil || strings.Contains(text, `"field":"count"`) || !strings.Contains(text, `"field":"latency"`) || strings.Count(text, `"baselinePercentage":null`) != 5 {
		t.Fatal(text, err)
	}
}

type testRoundTrip func(*http.Request) (*http.Response, error)

func (f testRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportFallback(t *testing.T) {
	// Attempt counts measured against the Python buffered connection.
	for _, tc := range []struct {
		name, method       string
		cause              error
		failures, attempts int
		guarded, success   bool
	}{
		{"timeout recovers", "GET", context.DeadlineExceeded, 1, 2, false, true},
		{"timeout exhausted", "GET", context.DeadlineExceeded, 5, 2, false, false},
		{"guard skips fallback", "GET", context.DeadlineExceeded, 1, 1, true, false},
		{"disconnect recovers", "GET", io.EOF, 5, 6, false, true},
		{"disconnect exhausted", "GET", io.EOF, 20, 16, false, false},
		{"post disconnect", "POST", io.EOF, 20, 8, false, false},
		{"truncated response", "GET", io.ErrUnexpectedEOF, 20, 8, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			transport := testRoundTrip(func(r *http.Request) (*http.Response, error) {
				n++
				res := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}
				if n <= tc.failures {
					if tc.cause == io.ErrUnexpectedEOF {
						res.Body = io.NopCloser(iotest.ErrReader(tc.cause))
						res.ContentLength = 10
						return res, nil
					}
					return nil, tc.cause
				}
				return res, nil
			})
			c := &client{ctx: t.Context(), base: "http://test.invalid", http: &http.Client{Transport: transport}}
			if tc.guarded {
				c.http.CheckRedirect = noRedirect
			}
			_, err := c.request(tc.method, "/_search", nil, nil)
			if (err == nil) != tc.success || n != tc.attempts {
				t.Fatalf("got %d attempts, err=%v", n, err)
			}
			if !tc.success && !errors.Is(err, tc.cause) {
				t.Fatalf("missing cause: %v", err)
			}
		})
	}
}

func TestMissingAWSProfile(t *testing.T) {
	cleanEnv(t)
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	s := testApp(t)
	a := object{"opensearch_url": "https://example.invalid", "aws_profile": "absent-for-parity", "aws_region": "us-west-2"}
	_, err := s.connect(t.Context(), a, nil)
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
			args := json.RawMessage(jsonText(object{"opensearch_cluster_name": name}))
			result := s.call(t.Context(), "ClusterHealthTool", args, nil)
			if result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, jsonText(name)) {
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
