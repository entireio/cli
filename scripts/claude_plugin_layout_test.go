package scripts_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The Claude Code validator accepts a marketplace whose plugin source does
// not exist and a hooks.json naming a missing script, so these wiring checks
// live here: a broken path ships a plugin that installs but does nothing.

func repoRoot(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Join(filepath.Dir(filename), "..")
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}

func TestClaudePluginMarketplaceSourcesExist(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	var market struct {
		Plugins []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
		} `json:"plugins"`
	}
	readJSON(t, filepath.Join(root, ".claude-plugin", "marketplace.json"), &market)
	if len(market.Plugins) == 0 {
		t.Fatal("marketplace lists no plugins")
	}
	for _, p := range market.Plugins {
		if !strings.HasPrefix(p.Source, "./") {
			t.Errorf("plugin %q: source %q is not a relative path", p.Name, p.Source)
			continue
		}
		var manifest struct {
			Name string `json:"name"`
		}
		readJSON(t, filepath.Join(root, filepath.FromSlash(p.Source), ".claude-plugin", "plugin.json"), &manifest)
		if manifest.Name != p.Name {
			t.Errorf("marketplace entry %q points at a plugin named %q", p.Name, manifest.Name)
		}
	}
}

func TestClaudePluginHookFilesExist(t *testing.T) {
	t.Parallel()
	pluginRoot := filepath.Join(repoRoot(t), "plugins", "claude-code")
	var hooks struct {
		Modules []string `json:"modules"`
		Hooks   map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	readJSON(t, filepath.Join(pluginRoot, "hooks", "hooks.json"), &hooks)

	if len(hooks.Modules) != 1 {
		t.Fatalf("hooks.json must name exactly one module, got %v", hooks.Modules)
	}
	if _, err := os.Stat(filepath.Join(pluginRoot, "hooks", filepath.FromSlash(hooks.Modules[0]))); err != nil {
		t.Errorf("module %s: %v", hooks.Modules[0], err)
	}

	const rootVar = "${CLAUDE_PLUGIN_ROOT}/"
	var scripts int
	for event, groups := range hooks.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				cmd := strings.Trim(h.Command, `"`)
				rel, ok := strings.CutPrefix(cmd, rootVar)
				if !ok {
					t.Errorf("%s hook %q does not run a file under ${CLAUDE_PLUGIN_ROOT}", event, h.Command)
					continue
				}
				scripts++
				info, err := os.Stat(filepath.Join(pluginRoot, filepath.FromSlash(rel)))
				if err != nil {
					t.Errorf("%s hook script %s: %v", event, rel, err)
					continue
				}
				if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
					t.Errorf("%s hook script %s is not executable", event, rel)
				}
			}
		}
	}
	if scripts == 0 {
		t.Error("hooks.json runs no SessionStart script")
	}
}
