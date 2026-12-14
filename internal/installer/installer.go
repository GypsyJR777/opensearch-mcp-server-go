// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package installer

import (
	"bufio"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
)

const searchPrompt = "Before responding, search memory for relevant context about the topics in the current message using SearchMemoryTool. This ensures continuity across sessions."
const savePrompt = "Before finishing, review the conversation for important facts, decisions, user preferences, or insights that should persist. Save each as a separate memory using SaveMemoryTool with appropriate tags."

func readSettings(path string) (conv.Object, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return conv.Object{}, nil
	}
	if err != nil {
		return nil, err
	}
	var v conv.Object
	if err = json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	if v == nil {
		return nil, errors.New("invalid settings file")
	}
	return v, nil
}

func writeSettings(path string, v conv.Object) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0600)
}

func InstallHooks(args []string) error {
	f := flag.NewFlagSet("install-hooks", flag.ContinueOnError)
	client := f.String("client", "", "kiro, claude-code or cursor")
	scope := f.String("scope", "workspace", "workspace or user")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *scope != "workspace" && *scope != "user" {
		return errors.New("invalid scope, choose workspace or user")
	}
	if *client != "kiro" && *client != "claude-code" && *client != "cursor" {
		return errors.New("--client must be kiro, claude-code or cursor")
	}
	root := "."
	if *scope == "user" && *client != "kiro" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		root = home
	}
	fmt.Printf("Installing memory hooks for %s (scope: %s)...\n", *client, *scope)
	if err := writeHooks(*client, root); err != nil {
		return err
	}
	fmt.Println("Restart your IDE to activate the hooks.")
	return nil
}

func hasHooks(hooks conv.Object) bool {
	content := conv.JSON(hooks)
	for _, m := range regexp.MustCompile(`b64decode\('([A-Za-z0-9+/=]+)'\)`).FindAllStringSubmatch(content, -1) {
		b, _ := base64.StdEncoding.DecodeString(m[1])
		content += string(b)
	}
	return strings.Contains(content, "SearchMemoryTool") || strings.Contains(content, "SaveMemoryTool")
}

func writeHooks(client, root string) error {
	if client == "kiro" {
		created := 0
		for _, h := range [][5]string{
			{"memory-search-on-prompt.json", "Memory: Search on prompt", "Searches memory for relevant context before every response.", "promptSubmit", searchPrompt},
			{"memory-save-on-stop.json", "Memory: Save on stop", "Saves important facts and decisions to memory after every conversation.", "agentStop", savePrompt},
		} {
			path := filepath.Join(root, ".kiro", "hooks", h[0])
			if _, err := os.Stat(path); err == nil {
				continue
			}
			v := conv.Object{"name": h[1], "version": "1.0.0", "description": h[2] + " Installed by opensearch-mcp-server-go.", "when": conv.Object{"type": h[3]}, "then": conv.Object{"type": "askAgent", "prompt": h[4]}}
			if err := writeSettings(path, v); err != nil {
				return err
			}
			created++
			fmt.Println("Created", path)
		}
		if created == 0 {
			fmt.Println("All hooks already installed.")
		}
		return nil
	}
	path := filepath.Join(root, ".cursor", "hooks.json")
	if client == "claude-code" {
		path = filepath.Join(root, ".claude", "settings.json")
	}
	cfg, err := readSettings(path)
	if err != nil {
		return err
	}
	hooks := conv.Map(cfg["hooks"])
	if hooks == nil {
		hooks = conv.Object{}
		cfg["hooks"] = hooks
	}
	if hasHooks(hooks) {
		fmt.Println("All hooks already installed.")
		return nil
	}
	add := func(k string, v conv.Object) { hooks[k] = append(conv.List(hooks[k]), v) }
	if client == "cursor" {
		cfg["version"] = 1
		add("sessionStart", conv.Object{"command": "echo '" + conv.JSON(conv.Object{"additional_context": searchPrompt}) + "'"})
		add("stop", conv.Object{"command": "echo '" + conv.JSON(conv.Object{"followup_message": savePrompt}) + "'", "loop_limit": 1})
	} else {
		cmd := func(s string) []conv.Object { return []conv.Object{{"type": "command", "command": s}} }
		add("UserPromptSubmit", conv.Object{"matcher": "", "hooks": cmd("echo '" + searchPrompt + "'")})
		stop := `if ! grep -Eq '"stop_hook_active"[[:space:]]*:[[:space:]]*true'; then printf '%s' '` + conv.JSON(conv.Object{"decision": "block", "reason": savePrompt}) + "'; fi"
		add("Stop", conv.Object{"hooks": cmd(stop)})
	}
	if err := writeSettings(path, cfg); err != nil {
		return err
	}
	fmt.Println("Updated", path)
	return nil
}

func memoryConfig(endpoint, region, profile, local, git string) conv.Object {
	vars := conv.Object{"OPENSEARCH_URL": endpoint, "AWS_REGION": region, "AWS_OPENSEARCH_SERVERLESS": "true", "MEMORY_TOOLS_ENABLED": "true", "OPENSEARCH_DISABLED_CATEGORIES": "core_tools,skills"}
	if profile != "" {
		vars["AWS_PROFILE"] = profile
	}
	command, args := "opensearch-mcp-server-go", []string{}
	if local != "" {
		command = "go"
		args = []string{"-C", local, "run", "-buildvcs=false", "."}
	} else if git != "" {
		repo, ref, _ := strings.Cut(strings.TrimPrefix(git, "git+"), "@")
		command = "sh"
		args = []string{"-c", `set -e
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
git clone -q -- "$1" "$dir"
if [ -n "$2" ]; then git -C "$dir" checkout -q "$2"; fi
go -C "$dir" run .`, "opensearch-mcp-server-go", repo, ref}
	}
	return conv.Object{"command": command, "args": args, "env": vars}
}

func InstallMemory(args []string) error {
	var git, local string
	for i := 0; i < len(args); i++ {
		k, v, ok := strings.Cut(args[i], "=")
		if !ok && i+1 < len(args) {
			i++
			v = args[i]
		}
		switch k {
		case "--from-local":
			var err error
			local, err = filepath.Abs(v)
			if err != nil {
				return err
			}
		case "--from-git":
			git = v
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	in := bufio.NewScanner(os.Stdin)
	prompt := func(message, def string) string {
		fmt.Print(message)
		if def != "" {
			fmt.Printf(" [%s]", def)
		}
		fmt.Print(": ")
		if !in.Scan() {
			return ""
		}
		return cmp.Or(strings.TrimSpace(in.Text()), def)
	}
	fmt.Println("OpenSearch MCP Server — Memory Setup\n\nStep 1: OpenSearch Connection")
	endpoint := prompt("OpenSearch Serverless endpoint URL", "")
	if endpoint == "" {
		fmt.Println("Error: OpenSearch URL is required.")
		return nil
	}
	region := "us-east-1"
	if before, _, ok := strings.Cut(endpoint, ".aoss.amazonaws.com"); ok {
		region = before[strings.LastIndex(before, ".")+1:]
	}
	region = prompt("AWS region", region)
	profile := prompt("AWS profile (leave empty for default credentials)", "")
	cfg := memoryConfig(endpoint, region, profile, local, git)
	fmt.Println("Step 2: IDE Detection")
	type ide struct{ name, dir, path string }
	var detected []ide
	var names []string
	for _, d := range []ide{{"Kiro", ".kiro", ".kiro/settings/mcp.json"}, {"Claude Code", ".claude", ".claude.json"}, {"Cursor", ".cursor", ".cursor/mcp.json"}} {
		if _, err := os.Stat(filepath.Join(home, d.dir)); err == nil {
			detected = append(detected, d)
			names = append(names, d.name)
		}
	}
	if len(detected) == 0 {
		fmt.Println("No supported IDEs detected (Kiro, Claude Code, Cursor).")
		return nil
	}
	fmt.Println("Detected:", strings.Join(names, ", "))
	fmt.Println("Step 3: Configuration")
	for _, d := range detected {
		ans := strings.ToLower(prompt("Configure "+d.name+"? [Y/n]", "y"))
		if ans != "yes" && ans != "y" {
			continue
		}
		path := filepath.Join(home, d.path)
		settings, err := readSettings(path)
		if err != nil {
			if d.name == "Claude Code" {
				fmt.Println("Skipped", path)
				continue
			}
			return err
		}
		servers := conv.Map(settings["mcpServers"])
		if servers == nil {
			servers = conv.Object{}
			settings["mcpServers"] = servers
		}
		if _, ok := servers["opensearch-memory"]; !ok {
			block := maps.Clone(cfg)
			if d.name == "Kiro" {
				block["autoApprove"] = []string{"SearchMemoryTool"}
			}
			servers["opensearch-memory"] = block
			if err := writeSettings(path, settings); err != nil {
				return err
			}
			fmt.Println("Configured MCP server in", path)
		}
		switch d.name {
		case "Cursor":
			err = writeHooks("cursor", home)
		case "Kiro", "Claude Code":
			path := filepath.Join(home, ".claude", "CLAUDE.md")
			content := "## OpenSearch Agent Memory\n\n- " + searchPrompt + "\n- " + savePrompt + "\n"
			if d.name == "Kiro" {
				path = filepath.Join(home, ".kiro", "steering", "opensearch-memory.md")
				content = "---\ninclusion: always\n---\n\n# OpenSearch Agent Memory\n\n" + searchPrompt + "\n\nDuring conversation, save important facts, decisions, user preferences and insights immediately as they arise using SaveMemoryTool with appropriate tags.\n\n" + savePrompt + "\n"
			}
			old, e := os.ReadFile(path)
			if e == nil && (d.name == "Kiro" || strings.Contains(string(old), "OpenSearch Agent Memory")) {
				continue
			}
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				return e
			}
			if len(old) > 0 {
				content = string(old) + "\n" + content
			}
			if err = os.MkdirAll(filepath.Dir(path), 0755); err == nil {
				err = os.WriteFile(path, []byte(content), 0600)
			}
		}
		if err != nil {
			return err
		}
	}
	fmt.Println("Done!\nRestart your IDE(s) to activate agent memory.")
	return nil
}
