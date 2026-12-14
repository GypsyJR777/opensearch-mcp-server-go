// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package relevance

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"
)

func arrayArg(v any, message string) ([]any, error) {
	parsed, err := conv.ParseJSON(v)
	if err != nil {
		return nil, err
	}
	items, ok := parsed.([]any)
	if !ok {
		return nil, errors.New(message)
	}
	return items, nil
}

func Execute(c *opensearch.Client, key string, a conv.Object) (string, error) {
	var entity, id, label string
	switch {
	case strings.Contains(key, "QuerySet"):
		entity, id, label = "query_sets", conv.String(a["query_set_id"]), "Query set"
	case strings.Contains(key, "Experiment"):
		entity, id, label = "experiments", conv.String(a["experiment_id"]), "Experiment"
	case strings.Contains(key, "SearchConfiguration"):
		entity, id, label = "search_configurations", conv.String(a["search_configuration_id"]), "Search configuration"
	default:
		entity, id, label = "judgments", conv.String(a["judgment_id"]), "Judgment"
	}
	path := "/_plugins/_search_relevance/" + entity
	method, msg := "PUT", label+" created"
	name := conv.String(a["name"])
	var body any
	var err error
	switch {
	case strings.HasPrefix(key, "Get"):
		method = "GET"
		path += opensearch.Segment(id)
		msg = label + " " + id
		if entity == "judgments" {
			msg = "Judgment list: " + id
		}
	case strings.HasPrefix(key, "Delete"):
		method = "DELETE"
		path += opensearch.Segment(id)
		msg = label + " " + id + " deleted"
		if entity == "judgments" {
			msg = "Judgment list " + id + " deleted"
		}
	case strings.HasPrefix(key, "Search"):
		method = "POST"
		path += "/_search"
		msg = label + " search results"
		body = conv.Object{"query": conv.Object{"match_all": conv.Object{}}}
		if a["query_body"] != nil {
			body, err = conv.ParseJSON(a["query_body"])
		}
	case key == "CreateSearchConfigurationTool":
		_, err = conv.ParseJSON(a["query"])
		body = conv.Pick(a, "name", "index", "query")
	case key == "CreateQuerySetTool":
		queries, e := arrayArg(a["queries"], `queries must be a JSON array of strings or objects with queryText, e.g. ["q1", "q2"]`)
		if e != nil {
			return "", e
		}
		for i, q := range queries {
			if _, ok := conv.Map(q)["queryText"]; !ok {
				queries[i] = conv.Object{"queryText": conv.Plain(q)}
			}
		}
		body = conv.Object{"name": name, "sampling": "manual", "description": cmp.Or(conv.String(a["description"]), "Query set: "+name), "querySetQueries": queries}
	case key == "SampleQuerySetTool":
		method = "POST"
		msg = "Query set sampled"
		desc := fmt.Sprintf("Query set: %s (%s, size=%v)", name, a["sampling"], a["query_set_size"])
		body = conv.Object{"name": name, "description": cmp.Or(conv.String(a["description"]), desc), "sampling": a["sampling"], "querySetSize": a["query_set_size"]}
	case key == "CreateExperimentTool":
		body, err = experiment(a)
	case key == "CreateJudgmentListTool":
		ratings, e := arrayArg(a["judgment_ratings"], `judgment_ratings must be a JSON array of query-ratings objects, e.g. [{"query": "laptop", "ratings": [{"docId": "doc1", "rating": 3}]}]`)
		if e != nil {
			return "", e
		}
		b := conv.Object{"name": name, "type": "IMPORT_JUDGMENT", "judgmentRatings": ratings}
		if conv.String(a["description"]) != "" {
			b["description"] = a["description"]
		}
		body = b
	case key == "CreateUBIJudgmentListTool":
		msg = "UBI judgment created"
		b := conv.Object{"name": name, "type": "UBI_JUDGMENT", "clickModel": a["click_model"], "maxRank": a["max_rank"]}
		if conv.String(a["start_date"]) != "" {
			b["startDate"] = a["start_date"]
		}
		if conv.String(a["end_date"]) != "" {
			b["endDate"] = a["end_date"]
		}
		body = b
	case key == "CreateLLMJudgmentListTool":
		msg = "LLM judgment list created"
		fields, e := arrayArg(a["context_fields"], `context_fields must be a JSON array of field name strings, e.g. ["title", "description"]`)
		if e != nil {
			return "", e
		}
		body = conv.Object{"name": name, "type": "LLM_JUDGMENT", "querySetId": a["query_set_id"], "searchConfigurationList": []any{a["search_configuration_id"]}, "modelId": a["model_id"], "size": a["size"], "contextFields": fields}
	}
	if err != nil {
		return "", err
	}
	result, err := c.Request(method, path, nil, body)
	return msg + ":\n" + conv.JSON(result), err
}

func experiment(a conv.Object) (conv.Object, error) {
	ids, err := arrayArg(a["search_configuration_ids"], "search_configuration_ids must be a JSON array of configuration ID strings")
	if err != nil {
		return nil, err
	}
	kind := conv.String(a["experiment_type"])
	b := conv.Object{"querySetId": a["query_set_id"], "searchConfigurationList": ids, "size": a["size"], "type": kind}
	switch kind {
	case "PAIRWISE_COMPARISON":
		if len(ids) != 2 {
			return nil, errors.New("PAIRWISE_COMPARISON requires exactly 2 search configuration IDs")
		}
	case "POINTWISE_EVALUATION", "HYBRID_OPTIMIZER":
		if len(ids) != 1 {
			return nil, fmt.Errorf("%s requires exactly 1 search configuration ID", kind)
		}
		if conv.String(a["judgment_list_ids"]) == "" {
			return nil, fmt.Errorf(`%s requires judgment_list_ids. Provide one or more judgment list IDs as a JSON array, e.g. ["judgment-id-1"] or ["judgment-id-1", "judgment-id-2"]`, kind)
		}
		judgments, err := arrayArg(a["judgment_list_ids"], "judgment_list_ids must be a non-empty JSON array of judgment list ID strings")
		if err != nil || len(judgments) == 0 {
			return nil, errors.New("judgment_list_ids must be a non-empty JSON array of judgment list ID strings")
		}
		b["judgmentList"] = judgments
	}
	return b, nil
}
