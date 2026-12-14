// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const profileName = "mcp-integration"

func (s suite) profile(t *testing.T) env {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials")
	body := fmt.Sprintf("[%s]\naws_access_key_id = %s\naws_secret_access_key = %s\n", profileName, s.key, s.secret)
	if s.token != "" {
		body += "aws_session_token = " + s.token + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return env{"AWS_SHARED_CREDENTIALS_FILE": path}
}

func (s suite) headers() env {
	if s.aws() {
		return env{"opensearch-url": s.url, "aws-region": s.region, "aws-access-key-id": s.key, "aws-secret-access-key": s.secret, "aws-session-token": s.token, "aws-service-name": "es"}
	}
	return env{"opensearch-url": s.url, "Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(s.user+":"+s.password))}
}

func (s suite) auth(t *testing.T) {
	if !s.basic() && !s.aws() {
		t.Skip("requires an authenticated OpenSearch cluster")
	}
	basic := env{"OPENSEARCH_URL": s.url, "OPENSEARCH_USERNAME": s.user, "OPENSEARCH_PASSWORD": s.password}
	header := env{"OPENSEARCH_HEADER_AUTH": "true"}
	checkList := func(t *testing.T, c *mcp.ClientSession) {
		t.Run("list_index", func(t *testing.T) { call(t, c, "ListIndexTool", nil, false, "All indices information:", s.index) })
	}
	checkSearch := func(t *testing.T, c *mcp.ClientSession) {
		t.Run("search_index", func(t *testing.T) {
			call(t, c, "SearchIndexTool", object{"index": s.index, "query_dsl": `{"query":{"match_all":{}}}`}, false, "Test document")
		})
	}
	checkTools := func(t *testing.T, c *mcp.ClientSession) {
		t.Run("list_tools", func(t *testing.T) { expectTools(t, list(t, c), []string{"ListIndexTool"}, nil) })
	}
	t.Run("basic_auth", func(t *testing.T) {
		if !s.basic() {
			t.Skip("requires IT_BASIC_AUTH_*")
		}
		c := s.start(t, basic).connect(t, nil)
		checkTools(t, c)
		checkList(t, c)
		checkSearch(t, c)
	})
	t.Run("header_auth", func(t *testing.T) {
		srv := s.start(t, header)
		c := srv.connect(t, s.headers())
		checkList(t, c)
		checkSearch(t, c)
		t.Run("generic_api", func(t *testing.T) {
			call(t, c, "GenericOpenSearchApiTool", object{"path": "/_cluster/health", "method": "GET"}, false, "OpenSearch API Response")
		})
		t.Run("header_auth_overrides_basic_auth", func(t *testing.T) {
			vars := merge(header, env{"OPENSEARCH_URL": s.url, "OPENSEARCH_USERNAME": "wrong", "OPENSEARCH_PASSWORD": "wrong"})
			c := s.start(t, vars).connect(t, s.headers())
			call(t, c, "ListIndexTool", nil, false, "All indices information:", s.index)
		})
		t.Run("expired_aws_token_header_auth", func(t *testing.T) {
			invalid := suite{url: s.url, region: s.region, key: "invalid-key", secret: "invalid-secret", token: "invalid-token"}
			call(t, srv.connect(t, invalid.headers()), "ListIndexTool", nil, true)
		})
	})
	t.Run("wrong_password_basic_auth", func(t *testing.T) {
		if !s.basic() {
			t.Skip("requires IT_BASIC_AUTH_*")
		}
		c := s.start(t, merge(basic, env{"OPENSEARCH_PASSWORD": "wrong-password"})).connect(t, nil)
		call(t, c, "ListIndexTool", nil, true)
	})
	t.Run("no_auth_rejected_by_auth_cluster", func(t *testing.T) {
		c := s.start(t, env{"OPENSEARCH_URL": s.url, "OPENSEARCH_NO_AUTH": "true"}).connect(t, nil)
		call(t, c, "ClusterHealthTool", nil, true)
	})

	checkCluster := func(t *testing.T, c *mcp.ClientSession) {
		t.Run("cluster_health", func(t *testing.T) { checkHealth(t, response(t, call(t, c, "ClusterHealthTool", nil, false))) })
	}
	t.Run("aws_credentials", func(t *testing.T) {
		if !s.aws() {
			t.Skip("requires IT_AWS_*")
		}
		c := s.start(t, s.defaults()).connect(t, nil)
		checkTools(t, c)
		checkCluster(t, c)
		t.Run("count", func(t *testing.T) { response(t, call(t, c, "CountTool", object{"index": s.index}, false), "count") })
	})
	t.Run("iam_role", func(t *testing.T) {
		if !s.aws() || s.role == "" {
			t.Skip("requires IT_AWS_* and IT_IAM_ROLE_ARN")
		}
		c := s.start(t, merge(s.defaults(), env{"AWS_IAM_ARN": s.role})).connect(t, nil)
		checkCluster(t, c)
		checkList(t, c)
	})
	for _, mode := range []string{"cli", "env"} {
		t.Run("aws_profile_"+mode, func(t *testing.T) {
			if !s.aws() {
				t.Skip("requires IT_AWS_*")
			}
			vars := merge(s.profile(t), env{"OPENSEARCH_URL": s.url, "AWS_REGION": s.region})
			var args []string
			if mode == "cli" {
				args = []string{"--profile", profileName}
			} else {
				vars["AWS_PROFILE"] = profileName
			}
			c := s.start(t, vars, args...).connect(t, nil)
			checkList(t, c)
			t.Run("get_shards", func(t *testing.T) {
				call(t, c, "GetShardsTool", object{"index": s.index}, false, s.index, "shard", "prirep", "state")
			})
		})
	}
}
