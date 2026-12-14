// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
)

const specURL = "https://raw.githubusercontent.com/opensearch-project/opensearch-api-specification/refs/heads/main/spec/namespaces/"

type endpoint struct {
	method, path string
	details      conv.Object
	params       []string
}

var groups = map[string][2]string{
	"cluster.health": {"ClusterHealth", "Get Cluster Health"},
	"msearch":        {"Msearch", "Multi Search"},
	"explain":        {"Explain", "Explain Document Score"},
	"count":          {"Count", "Count Documents"},
}

func (s *app) generate(ctx context.Context) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: strings.EqualFold(conv.Env("OPENSEARCH_SSL_VERIFY"), "false")}}
	defer tr.CloseIdleConnections()
	cl := http.Client{Timeout: 30 * time.Second, Transport: tr}
	for _, file := range []string{"cluster.yaml", "_core.yaml"} {
		req, _ := http.NewRequestWithContext(ctx, "GET", specURL+file, nil)
		res, err := cl.Do(req)
		if err != nil {
			slog.Warn("Error generating tools", "error", err)
			return
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			slog.Warn("Error generating tools", "status", res.StatusCode)
			return
		}
		if err = s.readSpec(data); err != nil {
			slog.Warn("Error generating tools", "error", err)
			return
		}
	}
}

func (s *app) readSpec(data []byte) error {
	var spec struct{ Paths yaml.Node }
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return err
	}
	var order []string
	all := map[string][]endpoint{}
	// The first complete path in spec order determines the HTTP method.
	nodes := spec.Paths.Content
	for i := 0; i+1 < len(nodes); i += 2 {
		path := nodes[i].Value
		methods := nodes[i+1].Content
		for j := 0; j+1 < len(methods); j += 2 {
			var d conv.Object
			if methods[j+1].Decode(&d) != nil {
				continue
			}
			group := conv.String(d["x-operation-group"])
			if _, ok := groups[group]; !ok {
				continue
			}
			if all[group] == nil {
				order = append(order, group)
			}
			ep := endpoint{method: strings.ToUpper(methods[j].Value), path: path, details: d}
			for _, part := range strings.Split(path, "/") {
				if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
					ep.params = append(ep.params, part[1:len(part)-1])
				}
			}
			all[group] = append(all[group], ep)
		}
	}
	for _, g := range order {
		s.Tools = append(s.Tools, generatedTool(g, all[g]))
	}
	return nil
}

func generatedTool(g string, eps []endpoint) *tool {
	name, title := groups[g][0], groups[g][1]
	d := eps[0].details
	f := false
	t := &tool{Key: name + "Tool", Name: name + "Tool", Connection: true,
		Description: conv.String(d["description"]),
		Min:         cmp.Or(conv.String(d["x-version-added"]), "0.0.0"),
		Max:         cmp.Or(conv.String(d["x-version-deprecated"]), "99.99.99"),
		Operation:   "executing " + name + "Tool", endpoints: eps,
		Annotations: &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}}
	p := conv.Object{}
	schema := conv.Object{"type": "object", "title": name + "Args", "properties": p}
	t.Schema = schema
	var methods, req []string
	counts := map[string]int{}
	for _, ep := range eps {
		methods = append(methods, ep.method)
		for _, k := range ep.params {
			counts[k]++
			p[k] = conv.Object{"title": strings.Title(k), "type": "string"}
		}
		for _, param := range conv.List(ep.details["parameters"]) {
			k := conv.String(conv.Get(param, "name"))
			if k == "" || p[k] != nil {
				continue
			}
			p[k] = conv.Object{"title": strings.Title(k), "type": cmp.Or(conv.String(conv.Get(param, "schema", "type")), "string"), "description": conv.String(conv.Get(param, "description"))}
			if conv.Bool(conv.Get(param, "required")) {
				req = append(req, k)
			}
		}
		if _, ok := ep.details["requestBody"]; ok {
			desc := "Request body"
			if g == "msearch" {
				desc = "Request body as NDJSON format: alternating lines of header and query objects ending with \\n. Alternatively, pass a JSON array [header, query, header, query, ...] and the tool will convert it to NDJSON for you."
			}
			if g == "explain" {
				desc = "Request body containing the query to explain."
			}
			p["body"] = conv.Object{"title": "Body", "description": desc}
		}
	}
	for k, n := range counts {
		if n == len(eps) {
			req = append(req, k)
		}
	}
	if (g == "msearch" || g == "explain") && p["body"] != nil {
		req = append(req, "body")
	}
	slices.Sort(req)
	if len(req) > 0 {
		schema["required"] = slices.Compact(req)
	}
	slices.Sort(methods)
	t.Methods = strings.Join(slices.Compact(methods), ", ")
	return t
}

func generatedBody(v any, msearch bool) (any, error) {
	if v == nil {
		return nil, nil
	}
	if s, ok := v.(string); ok {
		data, err := conv.ParseJSON(s)
		if msearch {
			if conv.List(data) == nil {
				return strings.TrimSuffix(s, "\n") + "\n", nil
			}
			v = data
		} else if strings.TrimSpace(s) == "" {
			return nil, nil
		} else if err != nil {
			return nil, fmt.Errorf("Invalid JSON in body parameter: %.100s...", s)
		} else {
			return data, nil
		}
	}
	if items, ok := v.([]any); msearch && ok {
		var b strings.Builder
		for _, item := range items {
			b.WriteString(conv.SpacedJSON(item))
			b.WriteByte('\n')
		}
		return b.String(), nil
	}
	return v, nil
}

func (t *tool) generated(c *opensearch.Client, a conv.Object) (string, error) {
	body, err := generatedBody(a["body"], t.Key == "MsearchTool")
	if err != nil {
		return "", err
	}
	delete(a, "body")
	var best *endpoint
	for i, ep := range t.endpoints {
		valid := true
		for _, k := range ep.params {
			if conv.String(a[k]) == "" {
				valid = false
			}
		}
		if valid && (best == nil || len(ep.params) > len(best.params)) {
			best = &t.endpoints[i]
		}
	}
	if best == nil {
		return "", fmt.Errorf("missing endpoint parameters")
	}
	path := best.path
	for _, ep := range t.endpoints {
		for _, k := range ep.params {
			path = strings.ReplaceAll(path, "{"+k+"}", conv.String(a[k]))
			delete(a, k)
		}
	}
	var raw json.RawMessage
	v, err := c.Send(best.method, path, a, body, nil, &raw)
	if text, ok := v.(string); ok {
		return text, err
	}
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return conv.SpacedJSON(v), nil
	}
	return conv.FormatJSON(raw, true), nil
}
