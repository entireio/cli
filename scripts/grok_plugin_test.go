package scripts_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const grokPluginDir = "../plugins/grok"

func readGrokPluginFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The marketplace entry and the manifest name the same plugin. The name is not
// "entire": Grok loads only one plugin of a name, and entireio/skills has it.
func TestGrokPlugin_MarketplaceMatchesManifest(t *testing.T) {
	t.Parallel()
	type plugin struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Source      struct {
			Path string `json:"path"`
		} `json:"source"`
	}
	var market struct {
		Plugins []plugin `json:"plugins"`
	}
	var manifest plugin
	if err := json.Unmarshal([]byte(readGrokPluginFile(t, "../.grok-plugin/marketplace.json")), &market); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(readGrokPluginFile(t, filepath.Join(grokPluginDir, "plugin.json"))), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(market.Plugins) != 1 {
		t.Fatalf("marketplace lists %d plugins, want 1", len(market.Plugins))
	}
	entry := market.Plugins[0]
	if manifest.Name != "entire-cli" || entry.Name != manifest.Name || entry.Description != manifest.Description {
		t.Errorf("marketplace entry %+v does not match manifest %+v", entry, manifest)
	}
	if entry.Source.Path != "./plugins/grok" {
		t.Errorf("source path = %q", entry.Source.Path)
	}
}

// The grok.com marketplace, which serves Grok Bot, reads its own manifests.
// They describe the same plugin, with the hooks its cloud coding agents run.
func TestGrokPlugin_WebManifestsMatch(t *testing.T) {
	t.Parallel()
	read := func(path string) map[string]any {
		var out map[string]any
		if err := json.Unmarshal([]byte(readGrokPluginFile(t, path)), &out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return out
	}
	want := read(filepath.Join(grokPluginDir, "plugin.json"))
	got := read(filepath.Join(grokPluginDir, ".cursor-plugin", "plugin.json"))
	want["mcpServers"] = "./.mcp.json"
	want["hooks"] = "./hooks/cursor.json"
	if !reflect.DeepEqual(got, want) {
		t.Errorf("web manifest = %v, want %v", got, want)
	}
	plugins, ok := read("../.cursor-plugin/marketplace.json")["plugins"].([]any)
	entry := map[string]any{"name": want["name"], "source": "plugins/grok", "description": want["description"]}
	if !ok || !reflect.DeepEqual(plugins, []any{entry}) {
		t.Errorf("web marketplace plugins = %v, want %v", plugins, entry)
	}
	servers := map[string]any{"entire": map[string]any{"type": "http", "url": "https://mcp.entire.com/mcp"}}
	if mcp := read(filepath.Join(grokPluginDir, ".mcp.json")); !reflect.DeepEqual(mcp["mcpServers"], servers) {
		t.Errorf("MCP servers = %v, want %v", mcp["mcpServers"], servers)
	}
}

// xAI's marketplace reviews what a plugin can run. This one runs only its
// two scripts, and never pipes a download into a shell.
func TestGrokPlugin_Files(t *testing.T) {
	t.Parallel()
	want := []string{
		".cursor-plugin/plugin.json", ".mcp.json", "README.md", "commands/entire.md", "hooks/cursor.json", "hooks/hooks.json", "plugin.json",
		"scripts/record.mjs", "scripts/record.test.mjs", "scripts/stream.mjs", "scripts/stream.test.mjs", "skills/entire-cli/SKILL.md",
	}
	pipedDownload := regexp.MustCompile(`(curl|wget|irm)\b[^\n]*\|`)
	var got []string
	err := filepath.WalkDir(grokPluginDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(grokPluginDir, path)
		if err != nil {
			return err
		}
		got = append(got, filepath.ToSlash(rel))
		if match := pipedDownload.FindString(readGrokPluginFile(t, path)); match != "" {
			t.Errorf("%s pipes a download: %s", rel, match)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("plugin files = %v, want %v", got, want)
	}
}

// The scripts' own tests, where Node.js and ps are installed.
func TestGrokPlugin_Scripts(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("ps is not installed")
	}
	out, err := exec.CommandContext(t.Context(), node, "--test",
		filepath.Join(grokPluginDir, "scripts", "record.test.mjs"), filepath.Join(grokPluginDir, "scripts", "stream.test.mjs")).CombinedOutput()
	if err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// The command sends Grok to sections of the skill by name.
func TestGrokPlugin_CommandSectionsExist(t *testing.T) {
	t.Parallel()
	command := readGrokPluginFile(t, filepath.Join(grokPluginDir, "commands", "entire.md"))
	skill := readGrokPluginFile(t, filepath.Join(grokPluginDir, "skills", "entire-cli", "SKILL.md"))
	refs := regexp.MustCompile(`follow "([^"]+)" in the skill`).FindAllStringSubmatch(command, -1)
	if len(refs) == 0 {
		t.Fatal("no section references found")
	}
	for _, ref := range refs {
		if !strings.Contains(skill, "\n## "+ref[1]+"\n") {
			t.Errorf("skill has no section %q", ref[1])
		}
	}
}
