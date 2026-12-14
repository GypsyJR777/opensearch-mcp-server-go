// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func (s suite) aws() bool   { return s.key != "" && s.secret != "" }
func (s suite) basic() bool { return s.user != "" && s.password != "" }

func (s suite) credentials() env {
	return env{"AWS_REGION": s.region, "AWS_ACCESS_KEY_ID": s.key, "AWS_SECRET_ACCESS_KEY": s.secret, "AWS_SESSION_TOKEN": s.token}
}

func (s suite) defaults() env {
	vars := env{"OPENSEARCH_URL": s.url}
	switch {
	case s.aws():
		return merge(vars, s.credentials())
	case s.basic():
		vars["OPENSEARCH_USERNAME"] = s.user
		vars["OPENSEARCH_PASSWORD"] = s.password
	default:
		vars["OPENSEARCH_NO_AUTH"] = "true"
	}
	return vars
}

func verifyTLS() bool { return !strings.EqualFold(os.Getenv("OPENSEARCH_SSL_VERIFY"), "false") }

// Use the REST API independently of the MCP server to set up and remove fixtures.
func (s *suite) seed(t *testing.T) {
	t.Helper()
	if (s.key == "") != (s.secret == "") || (s.user == "") != (s.password == "") {
		t.Fatal("incomplete IT_AWS_* or IT_BASIC_AUTH_* credential pair")
	}
	suffix := strings.ToLower(rand.Text()[:10])
	s.index = cmp.Or(os.Getenv("IT_TEST_INDEX"), "mcp-integration-test-"+suffix)
	s.metric = cmp.Or(os.Getenv("IT_METRIC_TEST_INDEX"), "mcp-integration-metric-test-"+suffix)
	valid := regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	if !valid.MatchString(s.index) || !valid.MatchString(s.metric) || s.index == s.metric {
		t.Fatal("expected distinct, simple lowercase test index names")
	}
	client := &http.Client{
		Timeout:       30 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: !verifyTLS()}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(client.CloseIdleConnections)
	for _, fixture := range []struct {
		index, file string
		fields      env
	}{
		{s.index, "documents", env{"title": "text", "category": "keyword", "timestamp": "date", "value": "integer"}},
		{s.metric, "metrics", env{"service": "keyword", "timestamp": "date", "latency": "float", "cpu": "float", "memory": "integer"}},
	} {
		props := object{}
		for name, kind := range fixture.fields {
			props[name] = object{"type": kind}
		}
		mapping, err := json.Marshal(object{"mappings": object{"properties": props}})
		if err != nil {
			t.Fatal(err)
		}
		path := "/" + fixture.index
		// PUT fails for a pre-existing index. Only register cleanup after successful creation.
		if _, err := s.rest(t.Context(), client, "PUT", path, mapping); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := s.rest(context.Background(), client, "DELETE", path, nil); err != nil {
				t.Error(err)
			}
		})
		data, err := os.ReadFile("testdata/" + fixture.file + ".jsonl")
		if err != nil {
			t.Fatal(err)
		}
		var bulk bytes.Buffer
		for i, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			fmt.Fprintf(&bulk, "{\"index\":{\"_id\":\"%d\"}}\n%s\n", i+1, line)
		}
		result, err := s.rest(t.Context(), client, "POST", path+"/_bulk?refresh=true", bulk.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if result["errors"] != false {
			t.Fatalf("bulk indexing failed: %v", result)
		}
	}
}

func (s suite) rest(ctx context.Context, client *http.Client, method, path string, body []byte) (object, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.Contains(path, "/_bulk") {
		req.Header.Set("Content-Type", "application/x-ndjson")
	}
	if s.aws() {
		creds := aws.Credentials{AccessKeyID: s.key, SecretAccessKey: s.secret, SessionToken: s.token}
		hash := fmt.Sprintf("%x", sha256.Sum256(body))
		if err := v4.NewSigner().SignHTTP(ctx, creds, req, hash, "es", s.region, time.Now()); err != nil {
			return nil, err
		}
	} else if s.basic() {
		req.SetBasicAuth(s.user, s.password)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 400))
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, res.Status, msg)
	}
	var result object
	err = json.NewDecoder(res.Body).Decode(&result)
	return result, err
}
