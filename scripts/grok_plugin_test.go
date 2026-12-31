package scripts_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent/cursor"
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
// They describe the same plugin, without Grok Build's hooks.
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
	want["hooks"] = map[string]any{"hooks": map[string]any{}}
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
// two scripts, and never pipes a download into a shell. One download does run:
// entire-record.mjs saves and runs Entire's installer on a cloud agent's machine.
func TestGrokPlugin_Files(t *testing.T) {
	t.Parallel()
	want := []string{
		".cursor-plugin/plugin.json", ".mcp.json", "README.md", "commands/entire.md", "hooks/hooks.json", "plugin.json",
		"scripts/entire-record.mjs", "scripts/entire-record.test.mjs", "scripts/stream.mjs", "scripts/stream.test.mjs", "skills/entire-cli/SKILL.md",
		"templates/cursor-hooks.json",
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

// entire-record.mjs writes a transcript where, and as, the Cursor integration reads one.
func TestGrokPlugin_RecordedTranscript(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs node; cloud agents run Linux")
	}
	home, repo := t.TempDir(), filepath.Join(t.TempDir(), "my.repo")
	bin := filepath.Join(home, ".local", "bin")
	for _, dir := range []string{bin, filepath.Join(repo, ".entire")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "entire"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".entire", "settings.json"), []byte(`{"enabled": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "bc-2f1d5baa-ecf5-5af5-8363-fec9d14920d5"
	edited := filepath.Join(repo, "a.js")
	payload, err := json.Marshal(map[string]any{
		"conversation_id": id, "hook_event_name": "preToolUse", "workspace_roots": []string{repo},
		"tool_name": "Write", "tool_input": map[string]string{"file_path": edited, "content": "x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, filepath.Join(grokPluginDir, "scripts", "entire-record.mjs"))
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.Stdin = strings.NewReader(string(payload))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	path := filepath.Join(home, ".cursor", "projects", cursor.SanitizePathForCursor(repo), "agent-transcripts", id+".jsonl")
	files, _, err := (&cursor.CursorAgent{}).ExtractModifiedFilesFromOffset(t.Context(), path, 0)
	if err != nil || !slices.Equal(files, []string{edited}) {
		t.Errorf("modified files = %v, %v, want %s", files, err, edited)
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
		filepath.Join(grokPluginDir, "scripts", "entire-record.test.mjs"), filepath.Join(grokPluginDir, "scripts", "stream.test.mjs")).CombinedOutput()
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
