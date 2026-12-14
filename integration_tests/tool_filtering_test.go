// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import "testing"

func (s suite) filters(t *testing.T) {
	enabled := []string{"ListIndexTool", "ClusterHealthTool"}
	nonCore := []string{"GetClusterStateTool", "CatNodesTool"}
	for _, tc := range []struct {
		name            string
		vars            env
		args            []string
		present, absent []string
	}{
		{"custom_display_name_via_cli", nil, []string{"--tool.ListIndexTool.display_name=MyCustomList"}, []string{"MyCustomList"}, []string{"ListIndexTool"}},
		{"enabled_tools_env", env{"OPENSEARCH_ENABLED_TOOLS": "ListIndexTool,ClusterHealthTool"}, nil, enabled, nonCore},
		{"disabled_tools_env", env{"OPENSEARCH_DISABLED_TOOLS": "SearchIndexTool,GenericOpenSearchApiTool"}, nil, []string{"ListIndexTool"}, []string{"SearchIndexTool", "GenericOpenSearchApiTool"}},
		{"regex_filtering_env", env{"OPENSEARCH_ENABLED_TOOLS_REGEX": ".*Index.*"}, nil, []string{"ListIndexTool", "IndexMappingTool", "SearchIndexTool"}, nonCore},
		{"category_filtering_env", env{"OPENSEARCH_ENABLED_CATEGORIES": "core_tools"}, nil, []string{"ListIndexTool"}, nil},
		{"enabled_tools_yaml", nil, []string{"--config", config(t, object{"version": "1.0", "tool_filters": object{"enabled_tools": enabled}})}, enabled, nonCore},
		{"disabled_tools_yaml", nil, []string{"--config", config(t, object{"version": "1.0", "tool_filters": object{"disabled_tools": []string{"SearchIndexTool"}}})}, []string{"ListIndexTool"}, []string{"SearchIndexTool"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := env{"OPENSEARCH_URL": "https://server.invalid", "OPENSEARCH_USERNAME": "test", "OPENSEARCH_PASSWORD": "test"}
			c := s.start(t, merge(vars, tc.vars), tc.args...).connect(t, nil)
			expectTools(t, list(t, c), tc.present, tc.absent)
		})
	}
}
