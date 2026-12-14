// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s suite) tools(t *testing.T, c *mcp.ClientSession) {
	t.Run("cat_nodes/get_all_nodes", func(t *testing.T) {
		call(t, c, "CatNodesTool", nil, false, "Node information", "node.role")
	})
	t.Run("cat_nodes/get_nodes_with_metrics", func(t *testing.T) {
		call(t, c, "CatNodesTool", object{"metrics": "name,ip,heap.percent"}, false, "name", "ip", "heap.percent")
	})

	t.Run("cluster_health/happy_path", func(t *testing.T) {
		data := response(t, call(t, c, "ClusterHealthTool", nil, false), "cluster_name", "status")
		checkHealth(t, data)
	})

	t.Run("count/count_test_index", func(t *testing.T) {
		data := response(t, call(t, c, "CountTool", object{"index": s.index}, false), "count")
		if data["count"] != float64(3) {
			t.Errorf("count = %v, want 3", data["count"])
		}
	})
	t.Run("count/count_nonexistent_index", func(t *testing.T) {
		call(t, c, "CountTool", object{"index": "nonexistent_xyz_404_test"}, true, "index_not_found_exception")
	})

	selection := object{
		"index": s.index, "timeField": "timestamp",
		"selectionTimeRangeStart": "2025-01-01T00:00:00Z",
		"selectionTimeRangeEnd":   "2025-01-04T00:00:00Z",
	}
	t.Run("data_distribution/data_distribution_single_analysis", func(t *testing.T) {
		data := response(t, call(t, c, "DataDistributionTool", selection, false), "singleAnalysis")
		checkDistribution(t, data["singleAnalysis"], false)
	})
	t.Run("data_distribution/data_distribution_comparison_analysis", func(t *testing.T) {
		data := response(t, call(t, c, "DataDistributionTool", merge(selection, object{
			"selectionTimeRangeStart": "2025-01-02T00:00:00Z",
			"baselineTimeRangeStart":  "2025-01-01T00:00:00Z",
			"baselineTimeRangeEnd":    "2025-01-02T00:00:00Z",
		}), false), "comparisonAnalysis")
		checkDistribution(t, data["comparisonAnalysis"], true)
	})
	t.Run("data_distribution/data_distribution_nonexistent_index", func(t *testing.T) {
		call(t, c, "DataDistributionTool", merge(selection, object{"index": "nonexistent_xyz_404_test"}), true)
	})
	t.Run("data_distribution/data_distribution_no_data_in_range", func(t *testing.T) {
		call(t, c, "DataDistributionTool", merge(selection, object{
			"selectionTimeRangeStart": "2020-01-01T00:00:00Z",
			"selectionTimeRangeEnd":   "2020-01-02T00:00:00Z",
		}), true, "No data found")
	})
	t.Run("data_distribution/data_distribution_with_custom_size", func(t *testing.T) {
		call(t, c, "DataDistributionTool", merge(selection, object{"size": 2}), false, "DataDistributionTool result")
	})
	t.Run("data_distribution/data_distribution_with_dsl_filter", func(t *testing.T) {
		call(t, c, "DataDistributionTool", merge(selection, object{"dsl": `{"match": {"category": "A"}}`}), false, "DataDistributionTool result")
	})

	t.Run("explain/explain_query", func(t *testing.T) {
		call(t, c, "ExplainTool", object{"index": s.index, "id": "1", "body": `{"query": {"match": {"title": "Test document 1"}}}`}, false, "\"matched\"")
	})
	t.Run("explain/explain_nonexistent_doc", func(t *testing.T) {
		call(t, c, "ExplainTool", object{"index": s.index, "id": "nonexistent_id_99999", "body": `{"query": {"match_all": {}}}`}, true, "NotFoundError")
	})

	t.Run("generic_api/get_cluster_health", func(t *testing.T) {
		call(t, c, "GenericOpenSearchApiTool", object{"path": "/_cluster/health", "method": "GET"}, false, "OpenSearch API Response")
	})
	t.Run("generic_api/get_cat_indices", func(t *testing.T) {
		call(t, c, "GenericOpenSearchApiTool", object{"path": "/_cat/indices", "method": "GET", "query_params": object{"format": "json"}}, false, "OpenSearch API Response", s.index)
	})
	t.Run("generic_api/get_with_query_params", func(t *testing.T) {
		call(t, c, "GenericOpenSearchApiTool", object{"path": "/" + s.index + "/_search", "method": "GET", "body": object{"query": object{"match_all": object{}}, "size": 1}}, false, "OpenSearch API Response")
	})
	t.Run("generic_api/invalid_http_method", func(t *testing.T) {
		call(t, c, "GenericOpenSearchApiTool", object{"path": "/_cat/indices", "method": "FOOBAR"}, true, "Invalid HTTP method")
	})
	t.Run("generic_api/path_without_leading_slash", func(t *testing.T) {
		call(t, c, "GenericOpenSearchApiTool", object{"path": "cat/indices", "method": "GET"}, true, "must start with")
	})

	t.Run("get_allocation/get_allocation", func(t *testing.T) {
		call(t, c, "GetAllocationTool", nil, false, "Allocation information")
	})

	t.Run("get_cluster_state/get_full_state", func(t *testing.T) {
		call(t, c, "GetClusterStateTool", nil, false, "Cluster state information", "cluster_name")
	})
	t.Run("get_cluster_state/get_state_with_metric", func(t *testing.T) {
		call(t, c, "GetClusterStateTool", object{"metric": "nodes"}, false, "Cluster state information", "nodes")
	})
	t.Run("get_cluster_state/get_state_with_index", func(t *testing.T) {
		call(t, c, "GetClusterStateTool", object{"metric": "metadata", "index": s.index}, false, "Cluster state information", "metadata", s.index)
	})

	t.Run("get_index_info/get_index_info", func(t *testing.T) {
		call(t, c, "GetIndexInfoTool", object{"index": s.index}, false, "Detailed information for index", s.index, "mappings")
	})
	t.Run("get_index_info/nonexistent_index", func(t *testing.T) {
		call(t, c, "GetIndexInfoTool", object{"index": "nonexistent_xyz_404_test"}, true, "index_not_found_exception")
	})

	t.Run("get_index_stats/get_stats", func(t *testing.T) {
		call(t, c, "GetIndexStatsTool", object{"index": s.index}, false, "Statistics for index", s.index)
	})
	t.Run("get_index_stats/get_stats_with_metric", func(t *testing.T) {
		call(t, c, "GetIndexStatsTool", object{"index": s.index, "metric": "docs,store"}, false, "Statistics for index", "docs", "store")
	})
	t.Run("get_index_stats/nonexistent_index", func(t *testing.T) {
		call(t, c, "GetIndexStatsTool", object{"index": "nonexistent_xyz_404_test"}, true, "index_not_found_exception")
	})

	t.Run("get_long_running_tasks/get_tasks", func(t *testing.T) {
		call(t, c, "GetLongRunningTasksTool", nil, false, "tasks")
	})
	t.Run("get_long_running_tasks/get_tasks_with_limit", func(t *testing.T) {
		call(t, c, "GetLongRunningTasksTool", object{"limit": 5}, false, "tasks")
	})

	t.Run("get_nodes/get_all_nodes", func(t *testing.T) {
		call(t, c, "GetNodesTool", nil, false, "Detailed node information")
	})
	t.Run("get_nodes/get_nodes_with_metric", func(t *testing.T) {
		call(t, c, "GetNodesTool", object{"metric": "jvm,os"}, false, "Detailed node information")
	})

	t.Run("get_segments/get_segments_for_index", func(t *testing.T) {
		call(t, c, "GetSegmentsTool", object{"index": s.index}, false, "Segment information", s.index)
	})
	t.Run("get_segments/get_all_segments", func(t *testing.T) {
		call(t, c, "GetSegmentsTool", nil, false, "Segment information")
	})

	t.Run("get_shards/get_shards", func(t *testing.T) {
		call(t, c, "GetShardsTool", object{"index": s.index}, false, s.index, "shard", "prirep", "state")
	})
	t.Run("get_shards/nonexistent_index", func(t *testing.T) {
		call(t, c, "GetShardsTool", object{"index": "nonexistent_xyz_404_test"}, true, "index_not_found_exception")
	})

	t.Run("index_mapping/get_mapping", func(t *testing.T) {
		call(t, c, "IndexMappingTool", object{"index": s.index}, false, "Mapping for", "title", "category", "timestamp", "value")
	})
	t.Run("index_mapping/nonexistent_index", func(t *testing.T) {
		call(t, c, "IndexMappingTool", object{"index": "nonexistent_xyz_404_test"}, true, "index_not_found_exception")
	})

	t.Run("list_index/list_all_indices", func(t *testing.T) {
		call(t, c, "ListIndexTool", nil, false, "All indices information:", s.index)
	})
	t.Run("list_index/list_specific_index", func(t *testing.T) {
		call(t, c, "ListIndexTool", object{"index": s.index}, false, s.index)
	})
	t.Run("list_index/list_names_only", func(t *testing.T) {
		call(t, c, "ListIndexTool", object{"include_detail": false}, false, "Indices:", s.index)
	})
	t.Run("list_index/nonexistent_index_returns_error", func(t *testing.T) {
		call(t, c, "ListIndexTool", object{"index": "nonexistent_xyz_404_test"}, true, "index_not_found_exception")
	})

	logs := merge(selection, object{"logFieldName": "title"})
	t.Run("log_pattern_analysis/log_pattern_insight_mode_structure", func(t *testing.T) {
		data := response(t, call(t, c, "LogPatternAnalysisTool", logs, false), "logInsights")
		checkInsights(t, data["logInsights"])
	})
	t.Run("log_pattern_analysis/log_pattern_diff_mode_structure", func(t *testing.T) {
		data := response(t, call(t, c, "LogPatternAnalysisTool", merge(logs, object{
			"selectionTimeRangeStart": "2025-01-02T00:00:00Z",
			"baseTimeRangeStart":      "2025-01-01T00:00:00Z",
			"baseTimeRangeEnd":        "2025-01-02T00:00:00Z",
		}), false), "patternMapDifference")
		checkDiff(t, data["patternMapDifference"])
	})
	t.Run("log_pattern_analysis/log_pattern_nonexistent_index", func(t *testing.T) {
		call(t, c, "LogPatternAnalysisTool", merge(logs, object{"index": "nonexistent_xyz_404_test"}), true)
	})
	t.Run("log_pattern_analysis/log_pattern_with_filter", func(t *testing.T) {
		call(t, c, "LogPatternAnalysisTool", merge(logs, object{"filter": "category='A'"}), false, "LogPatternAnalysisTool result")
	})

	metrics := object{
		"index": s.metric, "timeField": "timestamp",
		"selectionTimeRangeStart": "2025-01-02 00:00:00",
		"selectionTimeRangeEnd":   "2025-01-04 00:00:00",
		"baselineTimeRangeStart":  "2025-01-01 00:00:00",
		"baselineTimeRangeEnd":    "2025-01-02 00:00:00",
	}
	t.Run("metric_change_analysis/metric_change_analysis_structure", func(t *testing.T) {
		data := response(t, call(t, c, "MetricChangeAnalysisTool", metrics, false), "percentileAnalysis")
		checkMetrics(t, data["percentileAnalysis"])
	})
	t.Run("metric_change_analysis/metric_change_with_top_n", func(t *testing.T) {
		data := response(t, call(t, c, "MetricChangeAnalysisTool", merge(metrics, object{"topN": 1}), false), "percentileAnalysis")
		if len(data["percentileAnalysis"].([]any)) > 1 {
			t.Error("topN exceeded")
		}
	})
	t.Run("metric_change_analysis/metric_change_results_sorted_by_change_score", func(t *testing.T) {
		data := response(t, call(t, c, "MetricChangeAnalysisTool", metrics, false), "percentileAnalysis")
		checkOrder(t, data["percentileAnalysis"])
	})
	t.Run("metric_change_analysis/metric_change_nonexistent_index", func(t *testing.T) {
		call(t, c, "MetricChangeAnalysisTool", merge(metrics, object{"index": "nonexistent_xyz_404_test"}), true)
	})
	t.Run("metric_change_analysis/metric_change_no_data_in_range", func(t *testing.T) {
		call(t, c, "MetricChangeAnalysisTool", merge(metrics, object{
			"selectionTimeRangeStart": "2020-01-02 00:00:00",
			"selectionTimeRangeEnd":   "2020-01-04 00:00:00",
			"baselineTimeRangeStart":  "2020-01-01 00:00:00",
			"baselineTimeRangeEnd":    "2020-01-02 00:00:00",
		}), true, "No data found")
	})
	t.Run("metric_change_analysis/metric_change_percentile_values_are_numeric", func(t *testing.T) {
		data := response(t, call(t, c, "MetricChangeAnalysisTool", metrics, false), "percentileAnalysis")
		checkPercentiles(t, data["percentileAnalysis"])
	})

	t.Run("msearch/multi_search", func(t *testing.T) {
		call(t, c, "MsearchTool", object{"body": "[{\"index\": \"" + s.index + "\"}, {\"query\": {\"match_all\": {}}}]"}, false, "\"responses\"")
	})
	t.Run("msearch/msearch_nonexistent_index", func(t *testing.T) {
		call(t, c, "MsearchTool", object{"body": "[{\"index\": \"nonexistent_xyz_404_test\"}, {\"query\": {\"match_all\": {}}}]"}, false, "\"responses\"")
	})

	t.Run("ppl_query/basic_source_query", func(t *testing.T) {
		call(t, c, "PPLQueryTool", object{"query": "source=" + s.index}, false, "PPL query results")
	})
	t.Run("ppl_query/query_with_fields", func(t *testing.T) {
		call(t, c, "PPLQueryTool", object{"query": "source=" + s.index + " | fields title, category"}, false, "PPL query results")
	})
	t.Run("ppl_query/query_with_stats", func(t *testing.T) {
		call(t, c, "PPLQueryTool", object{"query": "source=" + s.index + " | stats count() by category"}, false, "PPL query results")
	})
	t.Run("ppl_query/query_with_where", func(t *testing.T) {
		call(t, c, "PPLQueryTool", object{"query": "source=" + s.index + " | where category=\"A\""}, false, "PPL query results")
	})
	t.Run("ppl_query/csv_format", func(t *testing.T) {
		call(t, c, "PPLQueryTool", object{"query": "source=" + s.index + " | fields title", "format": "csv"}, false, "PPL query results")
	})
	t.Run("ppl_query/nonexistent_index_returns_error", func(t *testing.T) {
		call(t, c, "PPLQueryTool", object{"query": "source=nonexistent_xyz_404_test"}, true)
	})
	t.Run("ppl_query/invalid_syntax_returns_error", func(t *testing.T) {
		call(t, c, "PPLQueryTool", object{"query": "INVALID PPL SYNTAX |||"}, true)
	})

	t.Run("search_index/match_all", func(t *testing.T) {
		call(t, c, "SearchIndexTool", object{"index": s.index, "query_dsl": `{"query": {"match_all": {}}}`}, false, "Search results from", "Test document")
	})
	t.Run("search_index/specific_field_query", func(t *testing.T) {
		call(t, c, "SearchIndexTool", object{"index": s.index, "query_dsl": `{"query": {"match": {"category": "A"}}}`}, false, "Search results from", "Test document 1")
	})
	t.Run("search_index/csv_output_format", func(t *testing.T) {
		call(t, c, "SearchIndexTool", object{"index": s.index, "query_dsl": `{"query": {"match_all": {}}}`, "format": "csv"}, false, "CSV format", "Test document")
	})
	t.Run("search_index/size_parameter", func(t *testing.T) {
		data := response(t, call(t, c, "SearchIndexTool", object{"index": s.index, "query_dsl": `{"query": {"match_all": {}}}`, "size": 1}, false))
		if len(data["hits"].(object)["hits"].([]any)) != 1 {
			t.Error("expected a single hit")
		}
	})
	t.Run("search_index/empty_results_is_not_error", func(t *testing.T) {
		data := response(t, call(t, c, "SearchIndexTool", object{"index": s.index, "query_dsl": `{"query": {"match": {"title": "xyznonexistent"}}}`}, false))
		if data["hits"].(object)["total"].(object)["value"] != float64(0) {
			t.Error("expected zero hits")
		}
	})
	t.Run("search_index/nonexistent_index_returns_error", func(t *testing.T) {
		call(t, c, "SearchIndexTool", object{"index": "nonexistent_xyz_404_test", "query_dsl": `{"query": {"match_all": {}}}`}, true, "index_not_found_exception")
	})
	t.Run("search_index/malformed_query_dsl_returns_error", func(t *testing.T) {
		call(t, c, "SearchIndexTool", object{"index": s.index, "query_dsl": `{"bad_field": {"unknown_query": true}}`}, true, "parsing_exception")
	})
}
