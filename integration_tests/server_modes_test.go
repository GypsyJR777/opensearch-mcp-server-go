// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func expectTools(t *testing.T, tools map[string]*mcp.Tool, present, absent []string) {
	t.Helper()
	for _, name := range present {
		if tools[name] == nil {
			t.Errorf("missing tool %s", name)
		}
	}
	for _, name := range absent {
		if tools[name] != nil {
			t.Errorf("unexpected tool %s", name)
		}
	}
}

func (s suite) metadata(t *testing.T, c *mcp.ClientSession) {
	tools := list(t, c)
	t.Run("core_tools_have_category_in_meta", func(t *testing.T) {
		for _, name := range []string{"ListIndexTool", "SearchIndexTool", "ClusterHealthTool", "GetShardsTool"} {
			if tool := tools[name]; tool == nil || tool.Meta["category"] != "core_tools" {
				t.Errorf("missing core tool or category: %s", name)
			}
		}
	})
	t.Run("all_listed_tools_have_known_category_or_no_meta", func(t *testing.T) {
		for name, tool := range tools {
			if tool.Meta == nil {
				continue
			}
			switch tool.Meta["category"] {
			case "core_tools", "memory", "search_relevance", "agentic_memory", "observability", "skills", "analytics":
			default:
				t.Errorf("%s has unexpected metadata %v", name, tool.Meta)
			}
		}
	})
	t.Run("list_tools_returns_tools", func(t *testing.T) {
		if len(tools) < 9 {
			t.Fatalf("expected at least 9 tools, got %d", len(tools))
		}
	})
}

func fields(t *testing.T, c *mcp.ClientSession, present bool, names ...string) {
	t.Helper()
	for name, tool := range list(t, c) {
		if name == "ListClustersTool" {
			continue
		}
		props, _ := tool.InputSchema.(object)["properties"].(object)
		for _, key := range names {
			if _, ok := props[key]; ok != present {
				t.Errorf("%s: expected %s presence=%t", name, key, present)
			}
		}
	}
}

func (s suite) modes(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		srv := s.start(t, s.defaults())
		c := srv.connect(t, nil)
		t.Run("tools_available", func(t *testing.T) { expectTools(t, list(t, c), []string{"ListIndexTool", "SearchIndexTool"}, nil) })
		t.Run("no_cluster_name_param_required", func(t *testing.T) { fields(t, c, false, "opensearch_cluster_name") })
		t.Run("tool_call_without_cluster_name", func(t *testing.T) { call(t, c, "ListIndexTool", nil, false, s.index) })
		t.Run("sse", func(t *testing.T) {
			session := connect(t, &mcp.SSEClientTransport{Endpoint: string(srv) + "/sse"})
			expectTools(t, list(t, session), []string{"ListIndexTool"}, nil)
			call(t, session, "ListIndexTool", nil, false, s.index)
		})
	})
	t.Run("multi", func(t *testing.T) {
		cluster := object{"opensearch_url": s.url, "ssl_verify": verifyTLS()}
		vars := env{}
		switch {
		case s.basic():
			cluster["opensearch_username"] = s.user
			cluster["opensearch_password"] = s.password
		case s.aws():
			cluster["aws_region"] = s.region
			vars = s.credentials()
		default:
			cluster["opensearch_no_auth"] = true
		}
		file := config(t, object{"version": "1.0", "clusters": object{"cluster1": cluster, "cluster2": cluster}})
		c := s.start(t, vars, "--mode", "multi", "--config", file).connect(t, nil)
		t.Run("tools_include_cluster_name_param", func(t *testing.T) { fields(t, c, true, "opensearch_cluster_name") })
		t.Run("call_tool_with_cluster_name", func(t *testing.T) {
			call(t, c, "ListIndexTool", object{"opensearch_cluster_name": "cluster1"}, false, s.index)
		})
		t.Run("call_tool_with_second_cluster", func(t *testing.T) {
			call(t, c, "ListIndexTool", object{"opensearch_cluster_name": "cluster2"}, false, s.index)
		})
		t.Run("call_tool_without_cluster_name_errors", func(t *testing.T) { call(t, c, "ListIndexTool", nil, true, "opensearch_cluster_name") })
		t.Run("call_tool_with_nonexistent_cluster_errors", func(t *testing.T) {
			call(t, c, "ListIndexTool", object{"opensearch_cluster_name": "nonexistent_cluster"}, true, "nonexistent_cluster")
		})
	})
}

func (s suite) dynamic(t *testing.T) {
	overrides := []string{"opensearch_url", "opensearch_username", "opensearch_password", "opensearch_no_auth", "aws_region", "aws_iam_arn", "aws_profile", "aws_opensearch_serverless", "opensearch_ssl_verify", "opensearch_timeout"}
	zero := s.start(t, nil).connect(t, nil)
	t.Run("override_fields_exposed_in_schemas", func(t *testing.T) { fields(t, zero, true, overrides...) })
	inline := func() object {
		args := object{"opensearch_url": s.url}
		if s.basic() {
			args["opensearch_username"] = s.user
			args["opensearch_password"] = s.password
		} else if s.aws() {
			args["aws_region"] = s.region
			args["aws_profile"] = profileName
		} else {
			args["opensearch_no_auth"] = true
		}
		return args
	}
	t.Run("tool_call_with_inline_connection_params", func(t *testing.T) {
		c := zero
		if !s.basic() && s.aws() {
			c = s.start(t, s.profile(t)).connect(t, nil)
		}
		call(t, c, "ListIndexTool", inline(), false, s.index)
	})
	t.Run("inline_params_take_precedence_over_server_config", func(t *testing.T) {
		vars := env{"OPENSEARCH_URL": "http://wrong.invalid:9200", "OPENSEARCH_DYNAMIC_CONNECTION": "true"}
		if !s.basic() && s.aws() {
			vars = merge(vars, s.profile(t))
		}
		c := s.start(t, vars).connect(t, nil)
		call(t, c, "ClusterHealthTool", inline(), false)
	})
	t.Run("caller_url_with_iam_role_and_profile_succeeds", func(t *testing.T) {
		if !s.aws() || s.role == "" {
			t.Skip("requires IT_AWS_* and IT_IAM_ROLE_ARN")
		}
		c := s.start(t, s.profile(t)).connect(t, nil)
		call(t, c, "ListIndexTool", object{"opensearch_url": s.url, "aws_profile": profileName, "aws_iam_arn": s.role, "aws_region": s.region}, false)
	})
	configured := s.start(t, s.defaults()).connect(t, nil)
	t.Run("override_fields_hidden_when_url_configured", func(t *testing.T) { fields(t, configured, false, overrides...) })
	t.Run("cluster_name_not_exposed_in_single_mode", func(t *testing.T) { fields(t, configured, false, "opensearch_cluster_name") })
}
