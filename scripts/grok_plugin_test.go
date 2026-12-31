package scripts_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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

// xAI's marketplace reviews what a plugin can run. This one runs only its
// streaming script, and never pipes a download into a shell.
func TestGrokPlugin_Files(t *testing.T) {
	t.Parallel()
	want := []string{
		"README.md", "commands/entire.md", "hooks/hooks.json", "plugin.json",
		"scripts/stream.mjs", "scripts/stream.test.mjs", "skills/entire-cli/SKILL.md",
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

// The streaming script's own tests, where Node.js and ps are installed.
func TestGrokPlugin_StreamScript(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("ps is not installed")
	}
	out, err := exec.CommandContext(t.Context(), node, "--test", filepath.Join(grokPluginDir, "scripts", "stream.test.mjs")).CombinedOutput()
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
