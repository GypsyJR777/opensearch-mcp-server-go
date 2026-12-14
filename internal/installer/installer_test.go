// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package installer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opensearch-mcp-server-go/internal/conv"
)

func TestHooks(t *testing.T) {
	for client, file := range map[string]string{"kiro": ".kiro/hooks/memory-search-on-prompt.json", "claude-code": ".claude/settings.json", "cursor": ".cursor/hooks.json"} {
		t.Run(client, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, file)
			if client != "kiro" {
				if err := writeSettings(path, conv.Object{"preserve": true}); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeHooks(client, dir); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(before), "SearchMemoryTool") {
				t.Fatal(string(before))
			}
			if client != "kiro" && (!strings.Contains(string(before), "preserve") || !strings.Contains(string(before), "SaveMemoryTool")) {
				t.Fatal(string(before))
			}
			if err := writeHooks(client, dir); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) {
				t.Fatal("not idempotent", err)
			}
		})
	}
}

func TestMemoryInstaller(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, dir := range []string{".kiro", ".claude", ".cursor"} {
		if err := os.Mkdir(filepath.Join(home, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	original := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = original }()
	_, _ = out.WriteString("https://collection.us-east-2.aoss.amazonaws.com\n\nprofile\ny\ny\ny\n")
	out.Close()
	if err := InstallMemory([]string{"--from-local", "."}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".kiro/settings/mcp.json", ".claude.json", ".cursor/mcp.json"} {
		cfg, err := readSettings(filepath.Join(home, path))
		if err != nil {
			t.Fatal(err)
		}
		block := conv.Get(cfg, "mcpServers", "opensearch-memory")
		if conv.Get(block, "command") != "go" || conv.Get(block, "env", "AWS_REGION") != "us-east-2" || conv.Get(block, "env", "AWS_PROFILE") != "profile" {
			t.Error(block)
		}
		if (conv.Get(block, "autoApprove") != nil) != strings.HasPrefix(path, ".kiro") {
			t.Fatal(path)
		}
	}
}
