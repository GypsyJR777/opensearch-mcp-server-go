// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type authTransport string

func (token authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(r)
}

func TestOAuth(t *testing.T) {
	cleanEnv(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var exchanged, received atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/keys":
			json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test", Algorithm: "RS256", Use: "sig"}}})
		case "/token":
			user, pw, _ := r.BasicAuth()
			if user != "mcp+client" || pw != "s%3A1" || r.FormValue("audience") != "search" || r.FormValue("subject_token") == "" {
				t.Error("wrong token exchange request")
			}
			exchanged.Add(1)
			fmt.Fprint(w, `{"access_token":"backend-only","token_type":"Bearer","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","expires_in":60}`)
		case "/":
			fmt.Fprint(w, `{"version":{"number":"3.6.0"}}`)
		case "/_cat/indices":
			if bearerToken(r.Header) != "backend-only" {
				t.Error("incorrect backend credentials")
			}
			received.Add(1)
			fmt.Fprint(w, `[{"index":"logs"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	for k, v := range map[string]string{"ENABLED": "yes", "CLIENT_ID": "mcp client", "CLIENT_SECRET": "s:1", "ISSUER_URL": backend.URL, "RESOURCE_URL": backend.URL + "/mcp", "JWKS_URL": backend.URL + "/keys", "TOKEN_URL": backend.URL + "/token", "OPENSEARCH_AUDIENCE": "search", "ALGORITHMS": "RS256", "REQUIRED_SCOPES": "read"} {
		t.Setenv("MCP_OAUTH_"+k, v)
	}
	t.Setenv("OPENSEARCH_URL", backend.URL)
	t.Setenv("OPENSEARCH_NO_AUTH", "true")
	s := testApp(t)
	s.oauth, err = loadOAuth("single")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.handler())
	defer server.Close()
	signed := func(scope, aud string) string {
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"sub": "user", "iss": backend.URL, "aud": aud, "scope": scope, "exp": time.Now().Add(time.Minute).Unix()})
		token.Header["kid"] = "test"
		raw, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, tc := range []struct {
		path, token string
		status      int
	}{
		{"/health", "", 200}, {"/.well-known/oauth-protected-resource/mcp", "", 200}, {"/mcp", "", 401}, {"/messages/", "bad", 401}, {"/sse", signed("other", s.oauth.resource), 403}, {"/mcp", signed("read", "search"), 401},
	} {
		r, _ := http.NewRequest("GET", server.URL+tc.path, nil)
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.status {
			t.Errorf("%s: %d", tc.path, res.StatusCode)
		}
	}
	cl := &http.Client{Transport: authTransport(signed("read", s.oauth.resource+"/"))}
	for _, tr := range []mcp.Transport{
		&mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: cl},
		&mcp.SSEClientTransport{Endpoint: server.URL + "/sse", HTTPClient: cl},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, tr, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ListIndexTool", Arguments: object{}})
		session.Close()
		cancel()
		if err != nil || reply.IsError {
			t.Fatal(err, reply)
		}
	}
	if received.Load() != 2 || exchanged.Load() != 2 {
		t.Fatal("missing exchange or request", received.Load(), exchanged.Load())
	}
	if _, err := s.oauth.exchange(t.Context(), "backend-only"); err == nil {
		t.Fatal("accepted subject token as exchanged token")
	}
	if _, err := s.connect(t.Context(), object{"opensearch_url": "https://example.invalid"}, http.Header{}); err == nil || !strings.Contains(err.Error(), "overrides") {
		t.Fatal(err)
	}
	for _, u := range []string{"http://example.org", "https://bad:pass@host", "https://host:99999", "https://host?key=value", "http://localhost.example.com"} {
		if oauthURL(u, "url") == nil {
			t.Error(u)
		}
	}
}

func TestBackend(t *testing.T) {
	cleanEnv(t)
	var retries atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `{"version":{"number":"2.5.0"}}`)
		case "/_cat/indices":
			w.WriteHeader(403)
		case "/_resolve/index/*":
			fmt.Fprint(w, `{"indices":[{"name":"logs"}]}`)
		case "/logs/_search":
			var a object
			json.NewDecoder(r.Body).Decode(&a)
			if integer(a["size"]) != 8 || r.URL.Query().Get("cancel_after_time_interval") != "10s" {
				t.Error("search options", a)
			}
			fmt.Fprint(w, `{"hits":{"hits":[{"_source":{"a":{"b":"v"},"c":[1,2]},"_index":"logs","_id":"1","_score":1}]}}`)
		case "/sig":
			if !strings.Contains(r.Header.Get("Authorization"), "us-east-1/aoss/aws4_request") || r.Header.Get("X-Amz-Security-Token") != "temp" {
				t.Error("incorrect SigV4 request")
			}
			fmt.Fprint(w, `{}`)
		case "/big":
			fmt.Fprint(w, strings.Repeat("x", 7000))
		case "/retry":
			if retries.Add(1) < 4 {
				w.WriteHeader(503)
			} else {
				fmt.Fprint(w, `{"ok":true}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	t.Setenv("OPENSEARCH_URL", backend.URL)
	t.Setenv("OPENSEARCH_USERNAME", "admin")
	t.Setenv("OPENSEARCH_PASSWORD", "secret")
	t.Setenv("OPENSEARCH_ENABLED_TOOLS_REGEX", ".*")
	t.Setenv("OPENSEARCH_QUERY_TIMEOUT", "10s")
	s := testApp(t, "--tool.SearchIndexTool.max_size_limit=8")
	if s.enabled["GetExperimentTool"] != nil {
		t.Fatal("incompatible version")
	}
	if text := callTool(t, s, "ListIndexTool", object{}, nil, false); !strings.Contains(text, "Falling back to _resolve/index") {
		t.Fatal(text)
	}
	if text := callTool(t, s, "SearchIndexTool", object{"index": "logs", "query_dsl": "{}", "format": "csv"}, nil, false); !strings.Contains(text, "_id,_index,_score,a.b,c\r\n1,logs,1,v,\"[1, 2]\"") {
		t.Fatal(text)
	}
	callTool(t, s, "GenericOpenSearchApiTool", object{"path": "/retry"}, nil, false)
	t.Setenv("OPENSEARCH_MAX_RESPONSE_SIZE", "100")
	if text := callTool(t, s, "GenericOpenSearchApiTool", object{"path": "/big"}, nil, true); !strings.Contains(text, "exceeded limit of 100 bytes") {
		t.Fatal(text)
	}
	t.Setenv("OPENSEARCH_HEADER_AUTH", "true")
	s = testApp(t)
	h := http.Header{}
	for k, v := range map[string]string{"opensearch-url": backend.URL, "aws-access-key-id": "test", "aws-secret-access-key": "test", "aws-session-token": "temp", "aws-region": "us-east-1", "aws-service-name": "aoss"} {
		h.Set(k, v)
	}
	callTool(t, s, "GenericOpenSearchApiTool", object{"path": "/sig"}, h, false)
}

func TestTLSAuthorityKeyIdentifier(t *testing.T) {
	cfg, err := tlsConfig(object{})
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{Version: 3, IsCA: true}
	issued := &x509.Certificate{Version: 3, AuthorityKeyId: []byte{1}}
	missing := &x509.Certificate{Version: 3}
	for _, tc := range []struct {
		name  string
		chain []*x509.Certificate
		valid bool
	}{
		{"trust anchor", []*x509.Certificate{root}, true},
		{"issued", []*x509.Certificate{issued, root}, true},
		{"missing on leaf", []*x509.Certificate{missing, root}, false},
		{"missing on intermediate", []*x509.Certificate{issued, missing, root}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{tc.chain}}
			if err := cfg.VerifyConnection(state); (err == nil) != tc.valid {
				t.Fatalf("unexpected verification result: %v", err)
			}
		})
	}
}
