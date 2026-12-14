// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package opensearch

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"strings"
	"testing"

	"opensearch-mcp-server-go/internal/conv"
)

func TestTLSAuthorityKeyIdentifier(t *testing.T) {
	cfg, err := tlsConfig(conv.Object{})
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

func TestOAuthURL(t *testing.T) {
	for _, u := range []string{"http://example.org", "https://bad:pass@host", "https://host:99999", "https://host?key=value", "http://localhost.example.com"} {
		if oauthURL(u, "url") == nil {
			t.Error(u)
		}
	}
}

func TestHeaderCredentials(t *testing.T) {
	s := Config{Mode: "multi", HeaderAuth: true}
	h := http.Header{}
	h.Set("opensearch-url", "https://first.invalid, https://second.invalid")
	h.Set("opensearch-cluster-name", "First,Second")
	h.Set("aws-service-name", "aoss,es")
	h.Set("aws-region", "r1,r2")
	h.Set("Authorization", "Bearer test")
	c, err := s.Connect(t.Context(), conv.Object{"opensearch_cluster_name": "second"}, h)
	if err != nil || c.base != "https://second.invalid" || c.bearer != "test" {
		t.Fatal(err)
	}
	if !s.Serverless(conv.Object{"opensearch_cluster_name": "first"}, h) {
		t.Fatal("serverless")
	}
	h.Set("aws-region", "r1")
	if _, err = headerCluster(h, "First"); err == nil {
		t.Fatal("misaligned regions")
	}
	h.Set("opensearch-cluster-name", "First,First")
	if _, _, err = HeaderSources(h); err == nil {
		t.Fatal("duplicate clusters")
	}
}

func TestConnectionIsolation(t *testing.T) {
	t.Setenv("OPENSEARCH_SSRF_GUARD", "false")
	t.Setenv("OPENSEARCH_ALLOW_AMBIENT_AWS_FALLBACK", "false")
	t.Setenv("OPENSEARCH_USERNAME", "admin")
	t.Setenv("OPENSEARCH_PASSWORD", "secret")
	t.Setenv("AWS_PROFILE", "operator")
	s := Config{Mode: "single", Dynamic: true, Base: conv.Object{"opensearch_url": nil, "opensearch_no_auth": nil}}
	args := conv.Object{"opensearch_url": "https://user:pw@example.invalid/path;sessionid=secret?secret=1"}
	if _, err := s.Connect(t.Context(), args, nil); err == nil || !strings.Contains(err.Error(), "No caller-supplied credentials") {
		t.Fatal(err)
	}
	args["opensearch_no_auth"] = true
	c, err := s.Connect(t.Context(), args, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "https://example.invalid/path" || c.user != "" || c.creds != nil {
		t.Fatal("inherited credentials")
	}
	t.Setenv("OPENSEARCH_SSRF_GUARD", "true")
	for _, host := range []string{"127.0.0.1", "[::1]", "[::ffff:127.0.0.1]", "[64:ff9b::7f00:1]", "169.254.169.254", "10.0.0.1"} {
		args["opensearch_url"] = "https://" + host
		if _, err := s.Connect(t.Context(), args, nil); err == nil || !strings.Contains(err.Error(), "non-public") {
			t.Fatal(host, err)
		}
	}
	s.Dynamic = false
	if _, err = s.Connect(t.Context(), args, nil); err == nil || !strings.Contains(err.Error(), "overrides are disabled") {
		t.Fatal(err)
	}
}
