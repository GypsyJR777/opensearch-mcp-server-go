// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/memory"
	"opensearch-mcp-server-go/internal/opensearch"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
)

//go:embed registry.json
var registryData []byte

type tool struct {
	Key, Description, Operation string
	Name                        string      `json:"display_name"`
	Schema                      conv.Object `json:"input_schema"`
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
	fields                      conv.Object
	required                    []string
}

type catalog struct {
	Base            conv.Object
	Categories      map[string][]string
	Serverless      []string
	Dynamic, Skills string
	Tools           []*tool
}

type options struct {
	mode, profile, file, transport, host, logFormat string
	port                                            int
	debug                                           bool
	overrides                                       conv.Object
}

type app struct {
	options
	catalog
	config       conv.Object
	backend      opensearch.Config
	clusterNames []string
	write        bool
	instructions string
	enabled      map[string]*tool
	advertised   []*mcp.Tool
}

func loadApp(opts options) (*app, error) {
	s := &app{
		options:      opts,
		config:       conv.Object{},
		clusterNames: []string{},
		enabled:      map[string]*tool{},
		advertised:   []*mcp.Tool{},
	}
	if err := json.Unmarshal(registryData, &s.catalog); err != nil {
		return nil, err
	}
	s.backend = opensearch.Config{
		Mode: opts.mode, Profile: opts.profile,
		Base: s.Base, Clusters: map[string]conv.Object{},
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
			clusters := conv.Map(s.config["clusters"])
			for _, name := range yamlKeys(data, "clusters") {
				c := conv.Map(clusters[name])
				if _, ok := c["opensearch_url"].(string); !ok {
					slog.Warn("Missing opensearch_url for cluster", "cluster", name)
					continue
				}
				s.backend.Clusters[name] = c
				s.clusterNames = append(s.clusterNames, name)
			}
		}
	}
	s.backend.HeaderAuth = conv.EnvEnabled("OPENSEARCH_HEADER_AUTH")
	switch strings.ToLower(conv.Env("OPENSEARCH_DYNAMIC_CONNECTION")) {
	case "true", "1":
		s.backend.Dynamic = true
	case "false", "0":
	default:
		s.backend.Dynamic = conv.Env("OPENSEARCH_URL") == "" && len(s.backend.Clusters) == 0
	}
	allowWrite, provided := os.LookupEnv("OPENSEARCH_SETTINGS_ALLOW_WRITE")
	s.write = !provided || strings.EqualFold(allowWrite, "true")
	if v := conv.Get(s.config, "tool_filters", "settings", "allow_write"); v != nil {
		s.write = conv.Bool(v)
	}
	if !conv.EnvEnabled("MEMORY_TOOLS_ENABLED") {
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
	settings := conv.Map(s.config["tools"])
	if len(settings) == 0 {
		settings = s.overrides
	}
	container := cmp.Or(conv.String(conv.Get(s.config, "agentic_memory", "memory_container_id")), conv.Env("OPENSEARCH_MEMORY_CONTAINER_ID"))
	known := map[string]bool{}
	used := map[string]bool{}
	for _, t := range s.Tools {
		known[t.Key] = true
		p := conv.Map(t.Schema["properties"])
		if t.Connection {
			for k, v := range s.Base {
				if p[k] == nil {
					p[k] = maps.Clone(conv.Map(v))
				}
			}
		}
		if container != "" && p["memory_container_id"] != nil {
			conv.Map(p["memory_container_id"])["default"] = container
			removeRequired(t.Schema, "memory_container_id")
		}
		t.Limit = 100
		for k, v := range conv.Map(settings[t.Key]) {
			switch k {
			case "display_name":
				t.Name = conv.String(v)
			case "description":
				t.Description = conv.String(v)
			case "max_size_limit":
				t.Limit = conv.Int(v)
			case "args":
				for field, d := range conv.Map(v) {
					if p[field] == nil {
						return fmt.Errorf("Argument '%s' does not exist on tool '%s'.", field, t.Key)
					}
					if conv.Map(d) != nil && len(conv.Map(s.config["tools"])) == 0 {
						d = conv.Get(d, "description")
						if d == nil {
							continue
						}
					}
					if _, ok := d.(string); !ok {
						return fmt.Errorf("Description for argument '%s' in tool '%s' must be a string.", field, t.Key)
					}
					conv.Map(p[field])["description"] = d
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

func removeRequired(schema conv.Object, field string) {
	if schema["required"] == nil {
		return
	}
	r := conv.Names(schema["required"])
	schema["required"] = slices.DeleteFunc(r, func(k string) bool { return k == field })
}

func (s *app) filterValues(key string) []string {
	if s.file != "" {
		return conv.Names(conv.Get(s.config, "tool_filters", key))
	}
	return conv.Split(conv.Env("OPENSEARCH_" + strings.ToUpper(key)))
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
	custom := conv.Map(s.config["tool_category"])
	if s.file == "" {
		_ = json.Unmarshal([]byte(conv.Env("OPENSEARCH_TOOL_CATEGORIES")), &custom)
	}
	for k, v := range custom {
		cats[k] = conv.Names(v)
	}
	for _, k := range append(order, conv.Keys(custom)...) {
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
	exempt := conv.Split(conv.Env("OPENSEARCH_SETTINGS_ALLOW_WRITE_CATEGORIES"))
	if s.file != "" {
		exempt = conv.Names(conv.Get(s.config, "tool_filters", "settings", "allow_write_categories"))
	}
	allowed := byCategory(cats, exempt)
	var instructions []string
	version := ""
	serverless := s.backend.Serverless(nil, nil)
	if s.mode == "single" {
		if s.backend.Dynamic && !s.backend.HeaderAuth {
			instructions = append(instructions, s.Dynamic)
		}
		if c, err := s.backend.Connect(ctx, nil, nil); err == nil {
			version = c.Version()
			slog.Debug("Connected OpenSearch version", "version", version)
			c.Close()
		}
	} else {
		serverless = len(s.backend.Clusters) > 0
		for _, c := range s.backend.Clusters {
			serverless = serverless && conv.Bool(c["is_serverless"])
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
		t.fields = maps.Clone(conv.Map(t.Schema["properties"]))
		t.required = slices.Clone(conv.Names(t.Schema["required"]))
		var schema jsonschema.Schema
		if err := conv.Convert(t.Schema, &schema); err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
		var err error
		if t.validation, err = schema.Resolve(nil); err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
		props := conv.Map(t.Schema["properties"])
		for k := range s.Base {
			if (s.mode == "single" && k == "opensearch_cluster_name") || (k != "opensearch_cluster_name" && (s.mode == "multi" || s.backend.HeaderAuth || !s.backend.Dynamic)) {
				delete(props, k)
				removeRequired(t.Schema, k)
			}
		}
		if props["opensearch_url"] != nil && conv.Env("OPENSEARCH_URL") == "" {
			t.Schema["required"] = append(conv.Names(t.Schema["required"]), "opensearch_url")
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

func (s *app) arguments(t *tool, raw []byte) (conv.Object, error) {
	a := conv.Object{}
	if len(raw) > 0 {
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		if err := decoder.Decode(&a); err != nil {
			return nil, err
		}
	}
	if a == nil {
		a = conv.Object{}
	}
	if fallback := conv.Get(t.fields, "memory_container_id", "default"); fallback != nil && conv.String(a["memory_container_id"]) == "" {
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
		return nil, fmt.Errorf("Missing required field%s: %s\n\nProvided: %s", suffix, strings.Join(missing, ", "), conv.Repr(a))
	}
	for k, v := range a {
		f := conv.Map(t.fields[k])
		if f == nil {
			delete(a, k)
			continue
		}
		if union := conv.List(f["anyOf"]); len(union) > 0 {
			f = conv.Map(union[0])
		}
		switch f["type"] {
		case "integer", "number":
			if n, err := strconv.ParseFloat(strings.TrimSpace(conv.String(v)), 64); err == nil {
				a[k] = n
			} else if _, ok := v.(string); ok && f["type"] == "integer" {
				// Keep the validation message exposed by the original MCP server.
				return nil, fmt.Errorf("1 validation error for %s\n%s\n  Input should be a valid integer, unable to parse string as an integer [type=int_parsing, input_value=%s, input_type=str]\n    For further information visit https://errors.pydantic.dev/2.14/v/int_parsing", t.Schema["title"], k, conv.Repr(v))
			}
		case "boolean":
			switch strings.ToLower(conv.String(v)) {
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
	if err := memory.Validate(t.Key, a); err != nil {
		return nil, err
	}
	for k, f := range t.fields {
		if _, ok := a[k]; !ok && conv.Get(f, "default") != nil {
			a[k] = conv.Get(f, "default")
		}
	}
	return a, nil
}
