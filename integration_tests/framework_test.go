// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
)

type object = map[string]any
type env = map[string]string

type suite struct {
	binary, index, metric            string
	url, user, password              string
	key, secret, token, region, role string
}

func TestIntegration(t *testing.T) {
	s := suite{
		binary:   filepath.Join(t.TempDir(), "server"),
		url:      strings.TrimRight(os.Getenv("IT_OPENSEARCH_URL"), "/"),
		user:     os.Getenv("IT_BASIC_AUTH_USERNAME"),
		password: os.Getenv("IT_BASIC_AUTH_PASSWORD"),
		key:      os.Getenv("IT_AWS_ACCESS_KEY_ID"),
		secret:   os.Getenv("IT_AWS_SECRET_ACCESS_KEY"),
		token:    os.Getenv("IT_AWS_SESSION_TOKEN"),
		region:   os.Getenv("IT_AWS_REGION"),
		role:     os.Getenv("IT_IAM_ROLE_ARN"),
	}
	if s.region == "" {
		s.region = "us-west-2"
	}
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", s.binary, "..").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	t.Run("errors", s.connectionErrors)
	t.Run("tool_filtering", s.filters)
	t.Run("cluster", func(t *testing.T) {
		if s.url == "" {
			t.Skip("set IT_OPENSEARCH_URL to run cluster tests")
		}
		s.seed(t)
		t.Run("tools", func(t *testing.T) {
			c := s.start(t, merge(s.defaults(), env{"OPENSEARCH_ENABLED_TOOLS_REGEX": ".*"})).connect(t, nil)
			s.tools(t, c)
			s.metadata(t, c)
		})
		t.Run("server_modes", s.modes)
		t.Run("dynamic_connection", s.dynamic)
		t.Run("auth", s.auth)
		t.Run("write_protection", s.writeProtection)
		t.Run("concurrency", s.concurrent)
	})
}

func merge[T any](a, b map[string]T) map[string]T {
	out := maps.Clone(a)
	maps.Copy(out, b)
	return out
}

func config(t *testing.T, data object) string {
	t.Helper()
	buf, err := yaml.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, buf, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

type server string

func (s suite) start(t *testing.T, vars env, args ...string) server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	listener.Close()
	base := "http://" + addr
	ctx, stop := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, s.binary, append([]string{"--transport", "stream", "--host", "127.0.0.1", "--port", port}, args...)...)
	// Keep local .env files, profiles and ambient credentials out of every test process.
	cmd.Dir = t.TempDir()
	clean := env{"HOME": cmd.Dir, "AWS_EC2_METADATA_DISABLED": "true", "OPENSEARCH_SSL_VERIFY": os.Getenv("OPENSEARCH_SSL_VERIFY")}
	for k, v := range merge(clean, vars) {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if err := cmd.Start(); err != nil {
		stop()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	probe := http.Client{Timeout: time.Second}
	defer probe.CloseIdleConnections()
	deadline := time.After(75 * time.Second)
	for {
		select {
		case <-done:
			t.Fatalf("server exited at startup: %s", cmd.ProcessState)
		case <-deadline:
			t.Fatal("server startup timed out")
		case <-time.After(50 * time.Millisecond):
			res, err := probe.Get(base + "/health")
			if err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusOK {
					return server(base)
				}
			}
		}
	}
}

type withHeaders struct {
	transport *http.Transport
	headers   env
}

func (h withHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	for k, v := range h.headers {
		r.Header.Set(k, v)
	}
	return h.transport.RoundTrip(r)
}

func (srv server) transport(tr *http.Transport, headers env) *mcp.StreamableClientTransport {
	httpClient := &http.Client{Transport: withHeaders{tr, headers}, Timeout: 30 * time.Second}
	return &mcp.StreamableClientTransport{Endpoint: string(srv) + "/mcp", HTTPClient: httpClient}
}

func (srv server) connect(t *testing.T, headers env) *mcp.ClientSession {
	t.Helper()
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return connect(t, srv.transport(tr, headers))
}

func openSession(ctx context.Context, tr mcp.Transport) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "integration-tests", Version: "1"}, nil)
	return client.Connect(ctx, tr, nil)
}

func connect(t *testing.T, tr mcp.Transport) *mcp.ClientSession {
	t.Helper()
	c, err := openSession(t.Context(), tr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func list(t *testing.T, c *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	result, err := c.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := make(map[string]*mcp.Tool)
	for _, tool := range result.Tools {
		tools[tool.Name] = tool
	}
	if len(tools) == 0 {
		t.Fatal("empty tools/list")
	}
	return tools
}

// Check both the protocol flag and the error text contract.
func invoke(ctx context.Context, c *mcp.ClientSession, name string, args object, wantError bool) (string, error) {
	if args == nil {
		args = object{}
	}
	result, err := c.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	var parts []string
	for _, item := range result.Content {
		if part, ok := item.(*mcp.TextContent); ok {
			parts = append(parts, part.Text)
		}
	}
	text := strings.Join(parts, "\n")
	prefix := strings.HasPrefix(text, "Error") || strings.HasPrefix(text, "Input validation error") || strings.HasPrefix(text, "Missing required field")
	if result.IsError != wantError || prefix != wantError {
		return "", fmt.Errorf("%s: expected error=%t, got isError=%t, %.400s", name, wantError, result.IsError, text)
	}
	return text, nil
}

func call(t *testing.T, c *mcp.ClientSession, name string, args object, wantError bool, contains ...string) string {
	t.Helper()
	text, err := invoke(t.Context(), c, name, args, wantError)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range contains {
		if !strings.Contains(text, part) && !(wantError && strings.Contains(strings.ToLower(text), strings.ToLower(part))) {
			t.Fatalf("%s: missing %q in %.400s", name, part, text)
		}
	}
	return text
}

func response(t *testing.T, text string, keys ...string) object {
	t.Helper()
	var result object
	start := strings.IndexByte(text, '{')
	if start < 0 || json.Unmarshal([]byte(text[start:]), &result) != nil {
		t.Fatalf("expected JSON object in %.400s", text)
	}
	requireKeys(t, result, keys...)
	return result
}

func requireKeys(t *testing.T, data object, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, ok := data[key]; !ok {
			t.Fatalf("missing key %s in %v", key, data)
		}
	}
}
