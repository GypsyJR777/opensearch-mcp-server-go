// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

//go:embed registry.json
var registryData []byte

type tool struct {
	Key, Description, Operation string
	Name                        string `json:"display_name"`
	Schema                      object `json:"input_schema"`
	Annotations                 *mcp.ToolAnnotations
	Methods                     string `json:"http_methods"`
	Min                         string `json:"min_version"`
	Max                         string `json:"max_version"`
	Bypass                      bool   `json:"bypass_write_filter"`
	MultiOnly                   bool   `json:"multi_only"`
	Memory                      bool   `json:"memory_tool"`
	Connection                  bool
	Limit                       int
	category                    string
	endpoints                   []endpoint
	validation                  *jsonschema.Resolved
	fields                      object
	required                    []string
}

type catalog struct {
	Base            object
	Categories      map[string][]string
	Serverless      []string
	Dynamic, Skills string
	Tools           []*tool
}

type options struct {
	mode, profile, file, transport, host, logFormat string
	port                                            int
	debug                                           bool
	overrides                                       object
}

type app struct {
	options
	catalog
	config                 object
	clusters               map[string]object
	clusterNames           []string
	dynamic, header, write bool
	instructions           string
	enabled                map[string]*tool
	advertised             []*mcp.Tool
	oauth                  *oauthConfig
}

func loadApp(opts options) (*app, error) {
	s := &app{options: opts, config: object{}, clusters: map[string]object{}, clusterNames: []string{}, enabled: map[string]*tool{}, advertised: []*mcp.Tool{}}
	if err := json.Unmarshal(registryData, &s.catalog); err != nil {
		return nil, err
	}
	if opts.file != "" {
		data, err := os.ReadFile(opts.file)
		if err == nil {
			err = yaml.Unmarshal(data, &s.config)
		}
		if err != nil {
			if opts.mode == "multi" {
				return nil, err
			}
			slog.Error("Error loading tool config file", "error", err)
		}
		if opts.mode == "multi" {
			clusters := obj(s.config["clusters"])
			for _, name := range yamlKeys(data, "clusters") {
				c := obj(clusters[name])
				if _, ok := c["opensearch_url"].(string); !ok {
					slog.Warn("Missing opensearch_url for cluster", "cluster", name)
					continue
				}
				s.clusters[name] = c
				s.clusterNames = append(s.clusterNames, name)
			}
		}
	}
	s.header = on("OPENSEARCH_HEADER_AUTH")
	switch strings.ToLower(env("OPENSEARCH_DYNAMIC_CONNECTION")) {
	case "true", "1":
		s.dynamic = true
	case "false", "0":
	default:
		s.dynamic = env("OPENSEARCH_URL") == "" && len(s.clusters) == 0
	}
	allowWrite, provided := os.LookupEnv("OPENSEARCH_SETTINGS_ALLOW_WRITE")
	s.write = !provided || strings.EqualFold(allowWrite, "true")
	if v := get(s.config, "tool_filters", "settings", "allow_write"); v != nil {
		s.write = flagValue(v)
	}
	if !on("MEMORY_TOOLS_ENABLED") {
		s.Tools = slices.DeleteFunc(s.Tools, func(t *tool) bool { return t.Memory })
	}
	return s, nil
}

func yamlKeys(data []byte, section string) []string {
	var n yaml.Node
	if yaml.Unmarshal(data, &n) != nil || len(n.Content) == 0 {
		return nil
	}
	root := n.Content[0]
	var out []string
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == section {
			nodes := root.Content[i+1].Content
			for j := 0; j < len(nodes); j += 2 {
				out = append(out, nodes[j].Value)
			}
		}
	}
	return out
}

var validName = regexp.MustCompile("^[a-zA-Z0-9_-]+$")

func (s *app) customize() error {
	settings := obj(s.config["tools"])
	if len(settings) == 0 {
		settings = s.overrides
	}
	container := cmp.Or(str(get(s.config, "agentic_memory", "memory_container_id")), env("OPENSEARCH_MEMORY_CONTAINER_ID"))
	known := map[string]bool{}
	used := map[string]bool{}
	for _, t := range s.Tools {
		known[t.Key] = true
		p := obj(t.Schema["properties"])
		if t.Connection {
			for k, v := range s.Base {
				if p[k] == nil {
					p[k] = maps.Clone(obj(v))
				}
			}
		}
		if container != "" && p["memory_container_id"] != nil {
			obj(p["memory_container_id"])["default"] = container
			removeRequired(t.Schema, "memory_container_id")
		}
		t.Limit = 100
		for k, v := range obj(settings[t.Key]) {
			switch k {
			case "display_name":
				t.Name = str(v)
			case "description":
				t.Description = str(v)
			case "max_size_limit":
				t.Limit = integer(v)
			case "args":
				for field, d := range obj(v) {
					if p[field] == nil {
						return fmt.Errorf("Argument '%s' does not exist on tool '%s'.", field, t.Key)
					}
					if obj(d) != nil && len(obj(s.config["tools"])) == 0 {
						d = get(d, "description")
						if d == nil {
							continue
						}
					}
					if _, ok := d.(string); !ok {
						return fmt.Errorf("Description for argument '%s' in tool '%s' must be a string.", field, t.Key)
					}
					obj(p[field])["description"] = d
				}
			default:
				return fmt.Errorf("Invalid field '%s' for tool '%s' in config file.", k, t.Key)
			}
		}
		if !validName.MatchString(t.Name) {
			return fmt.Errorf("Display name '%s' for tool '%s' does not follow the required pattern '%s'.", t.Name, t.Key, validName)
		}
		if used[t.Name] {
			return fmt.Errorf("Display name '%s' conflicts with another tool.", t.Name)
		}
		used[t.Name] = true
	}
	for name := range settings {
		if !known[name] {
			return fmt.Errorf("Tool '%s' is not a valid tool name.", name)
		}
	}
	return nil
}

func removeRequired(schema object, field string) {
	if schema["required"] == nil {
		return
	}
	r := names(schema["required"])
	schema["required"] = slices.DeleteFunc(r, func(k string) bool { return k == field })
}

func (s *app) filterValues(key string) []string {
	if s.file != "" {
		return names(get(s.config, "tool_filters", key))
	}
	return split(env("OPENSEARCH_" + strings.ToUpper(key)))
}

func (s *app) categories() (map[string][]string, map[string]string) {
	cats := map[string][]string{}
	stamp := map[string]string{}
	// Later categories win when a tool belongs to more than one group.
	order := []string{"core_tools", "memory", "search_relevance", "agentic_memory", "observability", "skills", "analytics"}
	for _, cat := range order {
		for _, t := range s.Tools {
			if slices.Contains(s.Categories[cat], t.Key) {
				cats[cat] = append(cats[cat], t.Name)
			}
		}
	}
	custom := obj(s.config["tool_category"])
	if s.file == "" {
		_ = json.Unmarshal([]byte(env("OPENSEARCH_TOOL_CATEGORIES")), &custom)
	}
	for k, v := range custom {
		cats[k] = names(v)
	}
	for _, k := range append(order, keys(custom)...) {
		for _, dn := range cats[k] {
			stamp[strings.ToLower(dn)] = k
		}
	}
	return cats, stamp
}

func byCategory(cats map[string][]string, selected []string) []string {
	var out []string
	for _, k := range selected {
		out = append(out, cats[k]...)
	}
	return out
}

func containsName(set []string, value string) bool {
	return slices.ContainsFunc(set, func(n string) bool { return strings.EqualFold(n, value) })
}

func (s *app) selection(prefix string, cats map[string][]string) []string {
	selected := s.filterValues(prefix + "_categories")
	if prefix == "enabled" {
		selected = append(selected, "core_tools", "memory")
	}
	out := append(s.filterValues(prefix+"_tools"), byCategory(cats, selected)...)
	for _, pattern := range s.filterValues(prefix + "_tools_regex") {
		re, err := regexp.Compile("(?i)^(?:" + pattern + ")")
		if err != nil {
			slog.Warn("Invalid tool filter", "error", err)
			continue
		}
		for _, t := range s.Tools {
			if re.MatchString(t.Name) {
				out = append(out, t.Name)
			}
		}
	}
	return out
}

func (s *app) register(ctx context.Context) error {
	if err := s.customize(); err != nil {
		return err
	}
	cats, stamp := s.categories()
	include, exclude := s.selection("enabled", cats), s.selection("disabled", cats)
	exempt := split(env("OPENSEARCH_SETTINGS_ALLOW_WRITE_CATEGORIES"))
	if s.file != "" {
		exempt = names(get(s.config, "tool_filters", "settings", "allow_write_categories"))
	}
	allowed := byCategory(cats, exempt)
	var instructions []string
	version := ""
	serverless := s.serverless(nil, nil)
	if s.mode == "single" {
		if s.dynamic && !s.header {
			instructions = append(instructions, s.Dynamic)
		}
		if c, err := s.connect(ctx, nil, nil); err == nil {
			version = c.version()
			slog.Debug("Connected OpenSearch version", "version", version)
			c.close()
		}
	} else {
		serverless = len(s.clusters) > 0
		for _, c := range s.clusters {
			serverless = serverless && flagValue(c["is_serverless"])
		}
	}
	hasSkills := func(c []string) bool { return containsName(c, "skills") || containsName(c, "analytics") }
	if hasSkills(s.filterValues("enabled_categories")) && !hasSkills(s.filterValues("disabled_categories")) {
		instructions = append(instructions, s.Skills)
	}
	s.instructions = strings.Join(instructions, "\n\n")
	for _, t := range s.Tools {
		if t.Memory && s.mode == "multi" || t.MultiOnly && s.mode == "single" || serverless && !slices.Contains(s.Serverless, t.Key) || !t.compatible(version) {
			continue
		}
		if !t.MultiOnly {
			if !s.write && !t.Bypass && !strings.Contains(t.Methods, "GET") && !containsName(allowed, t.Name) {
				continue
			}
			if len(include) > 0 && !containsName(include, t.Name) || containsName(exclude, t.Name) {
				continue
			}
		}
		// Validate against the full schema, including connection fields hidden from the client.
		t.fields = maps.Clone(obj(t.Schema["properties"]))
		t.required = slices.Clone(names(t.Schema["required"]))
		var schema jsonschema.Schema
		if err := asJSON(t.Schema, &schema); err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
		var err error
		if t.validation, err = schema.Resolve(nil); err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
		props := obj(t.Schema["properties"])
		for k := range s.Base {
			if (s.mode == "single" && k == "opensearch_cluster_name") || (k != "opensearch_cluster_name" && (s.mode == "multi" || s.header || !s.dynamic)) {
				delete(props, k)
				removeRequired(t.Schema, k)
			}
		}
		if props["opensearch_url"] != nil && env("OPENSEARCH_URL") == "" {
			t.Schema["required"] = append(names(t.Schema["required"]), "opensearch_url")
		}
		t.category = stamp[strings.ToLower(t.Name)]
		m := &mcp.Tool{Name: t.Name, Description: t.Description, Annotations: t.Annotations, InputSchema: t.Schema}
		if t.category != "" {
			m.Meta = mcp.Meta{"category": t.category}
		}
		s.enabled[t.Name] = t
		s.advertised = append(s.advertised, m)
	}
	slog.Info("Enabled tools", "tools", slices.Sorted(maps.Keys(s.enabled)))
	return nil
}

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

func versionParts(v string) []int {
	v, _, _ = strings.Cut(v, "+")
	parts := strings.Split(strings.Split(v, "-")[0], ".")
	nums := make([]int, 3)
	for i, p := range parts[:min(3, len(parts))] {
		nums[i], _ = strconv.Atoi(p)
	}
	return nums
}

func (t *tool) compatible(v string) bool {
	if !versionPattern.MatchString(v) {
		return true
	}
	parts := versionParts(v)
	lower := slices.Compare(parts, versionParts(t.Min))
	if lower == 0 && strings.Contains(strings.Split(v, "+")[0], "-") && !strings.Contains(t.Min, "-") {
		return false
	}
	return lower >= 0 && slices.Compare(parts, versionParts(cmp.Or(t.Max, "99.99.99"))) <= 0
}

func (s *app) arguments(t *tool, raw []byte) (object, error) {
	a := object{}
	if len(raw) > 0 {
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		if err := decoder.Decode(&a); err != nil {
			return nil, err
		}
	}
	if a == nil {
		a = object{}
	}
	if fallback := get(t.fields, "memory_container_id", "default"); fallback != nil && str(a["memory_container_id"]) == "" {
		a["memory_container_id"] = fallback
	}
	if t.fields["type"] != nil && a["type"] == nil && a["memory_type"] != nil {
		a["type"] = a["memory_type"]
	}
	if s.mode == "single" && t.Connection && a["opensearch_cluster_name"] == nil {
		a["opensearch_cluster_name"] = ""
	}
	var missing []string
	for _, k := range t.required {
		if _, ok := a[k]; !ok {
			missing = append(missing, "'"+k+"'")
		}
	}
	if len(missing) > 0 {
		if s.mode == "single" {
			delete(a, "opensearch_cluster_name")
		}
		suffix := ""
		if len(missing) > 1 {
			suffix = "s"
		}
		return nil, fmt.Errorf("Missing required field%s: %s\n\nProvided: %s", suffix, strings.Join(missing, ", "), repr(a))
	}
	for k, v := range a {
		f := obj(t.fields[k])
		if f == nil {
			delete(a, k)
			continue
		}
		if union := list(f["anyOf"]); len(union) > 0 {
			f = obj(union[0])
		}
		switch f["type"] {
		case "integer", "number":
			if n, err := strconv.ParseFloat(strings.TrimSpace(str(v)), 64); err == nil {
				a[k] = n
			} else if _, ok := v.(string); ok && f["type"] == "integer" {
				// Keep the validation message exposed by the original MCP server.
				return nil, fmt.Errorf("1 validation error for %s\n%s\n  Input should be a valid integer, unable to parse string as an integer [type=int_parsing, input_value=%s, input_type=str]\n    For further information visit https://errors.pydantic.dev/2.14/v/int_parsing", t.Schema["title"], k, repr(v))
			}
		case "boolean":
			switch strings.ToLower(str(v)) {
			case "on", "true", "yes", "y", "1", "t":
				a[k] = true
			case "off", "false", "no", "n", "0", "f":
				a[k] = false
			}
		}
	}
	if err := t.validation.Validate(a); err != nil {
		return nil, err
	}
	if err := validateMemory(t.Key, a); err != nil {
		return nil, err
	}
	for k, f := range t.fields {
		if _, ok := a[k]; !ok && get(f, "default") != nil {
			a[k] = get(f, "default")
		}
	}
	return a, nil
}
