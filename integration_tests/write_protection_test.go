// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import "testing"

func (s suite) writeProtection(t *testing.T) {
	const api = "GenericOpenSearchApiTool"
	const blocked = "Write operations are disabled"
	path := "/" + s.index + "/_doc"
	post := object{"path": path, "method": "POST", "body": object{"test": "data"}}
	health := object{"path": "/_cluster/health", "method": "GET"}
	disabled := merge(s.defaults(), env{"OPENSEARCH_SETTINGS_ALLOW_WRITE": "false"})
	t.Run("categories", func(t *testing.T) {
		vars := merge(disabled, env{"OPENSEARCH_SETTINGS_ALLOW_WRITE_CATEGORIES": "search_relevance", "OPENSEARCH_ENABLED_CATEGORIES": "core_tools,search_relevance"})
		c := s.start(t, vars).connect(t, nil)
		t.Run("search_relevance_write_tools_available", func(t *testing.T) {
			expectTools(t, list(t, c), []string{"CreateQuerySetTool", "CreateSearchConfigurationTool", "DeleteQuerySetTool", "CreateExperimentTool"}, nil)
		})
		t.Run("generic_api_write_still_blocked", func(t *testing.T) { call(t, c, api, post, true, blocked) })
		t.Run("generic_api_read_still_works", func(t *testing.T) { call(t, c, api, health, false, "OpenSearch API Response") })
		t.Run("core_tools_read_still_works", func(t *testing.T) { call(t, c, "ClusterHealthTool", nil, false) })
	})
	t.Run("disabled", func(t *testing.T) {
		c := s.start(t, disabled).connect(t, nil)
		t.Run("generic_api_post_blocked", func(t *testing.T) { call(t, c, api, post, true, blocked) })
		t.Run("generic_api_put_blocked", func(t *testing.T) {
			call(t, c, api, object{"path": path + "/999", "method": "PUT", "body": post["body"]}, true, blocked)
		})
		t.Run("generic_api_delete_blocked", func(t *testing.T) { call(t, c, api, object{"path": path + "/999", "method": "DELETE"}, true, blocked) })
		t.Run("generic_api_get_still_works", func(t *testing.T) { call(t, c, api, health, false, "OpenSearch API Response") })
	})
	t.Run("generic_api_post_succeeds", func(t *testing.T) {
		c := s.start(t, merge(s.defaults(), env{"OPENSEARCH_SETTINGS_ALLOW_WRITE": "true"})).connect(t, nil)
		doc := path + "/write-test"
		call(t, c, api, object{"path": doc, "method": "PUT", "body": object{"title": "write test", "category": "test", "value": 0}}, false, "OpenSearch API Response")
		call(t, c, api, object{"path": doc, "method": "DELETE"}, false, "OpenSearch API Response")
	})
}
