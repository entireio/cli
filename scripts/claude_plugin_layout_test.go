package scripts_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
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

// pluginHooksFile is plugins/claude-code/hooks/hooks.json.
type pluginHooksFile struct {
	Modules []string `json:"modules"`
	Hooks   map[string][]struct {
		Hooks []struct {
			Shell   string `json:"shell"`
			Command string `json:"command"`
		} `json:"hooks"`
	} `json:"hooks"`
}

func readPluginHooks(t *testing.T) (pluginRoot string, hooks pluginHooksFile) {
	t.Helper()
	pluginRoot = filepath.Join(repoRoot(t), "plugins", "claude-code")
	readJSON(t, filepath.Join(pluginRoot, "hooks", "hooks.json"), &hooks)
	return pluginRoot, hooks
}

// splitPluginHookCommand splits a hooks.json command of the form
// `"${CLAUDE_PLUGIN_ROOT}/<script>" [args...]` into the script's path below
// the plugin root and its arguments.
func splitPluginHookCommand(command string) (script string, args []string, ok bool) {
	const rootVar = `"${CLAUDE_PLUGIN_ROOT}/`
	rest, ok := strings.CutPrefix(command, rootVar)
	if !ok {
		return "", nil, false
	}
	script, rest, ok = strings.Cut(rest, `"`)
	if !ok || script == "" || strings.ContainsAny(script, `"' \$`) {
		return "", nil, false
	}
	return script, strings.Fields(rest), true
}

func TestClaudePluginHookFilesExist(t *testing.T) {
	t.Parallel()
	pluginRoot, hooks := readPluginHooks(t)

	if len(hooks.Modules) != 1 {
		t.Fatalf("hooks.json must name exactly one module, got %v", hooks.Modules)
	}
	if _, err := os.Stat(filepath.Join(pluginRoot, "hooks", filepath.FromSlash(hooks.Modules[0]))); err != nil {
		t.Errorf("module %s: %v", hooks.Modules[0], err)
	}

	var scripts int
	for event, groups := range hooks.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				rel, _, ok := splitPluginHookCommand(h.Command)
				if !ok {
					t.Errorf("%s hook %q does not run a quoted file under ${CLAUDE_PLUGIN_ROOT}", event, h.Command)
					continue
				}
				scripts++
				// The scripts are POSIX shell. Without "shell": "bash",
				// Claude Code on Windows without Git Bash hands them to
				// PowerShell; with it, the hook fails to spawn with a
				// message that names Git Bash.
				if h.Shell != "bash" {
					t.Errorf("%s hook %q has shell %q, want bash", event, h.Command, h.Shell)
				}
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
		t.Error("hooks.json runs no script")
	}
}

// TestClaudePluginScriptsKeepLF checks that every file under the plugin's
// scripts directory is checked out with LF line endings, whatever
// core.autocrlf says (.gitattributes sets eol=lf), and holds no CR: a CRLF
// shebang line makes the script fail to start.
func TestClaudePluginScriptsKeepLF(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	scriptsDir := filepath.Join(root, "plugins", "claude-code", "scripts")
	entries, err := os.ReadDir(scriptsDir)
	if err != nil {
		t.Fatalf("read %s: %v", scriptsDir, err)
	}
	var checked int
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		checked++
		rel := "plugins/claude-code/scripts/" + e.Name()
		cmd := execx.NonInteractive(t.Context(), "git", "check-attr", "eol", "--", rel)
		cmd.Dir = root
		cmd.Env = gitrepo.EnvWithoutRepoOverrides()
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git check-attr eol %s: %v", rel, err)
		}
		if got := strings.TrimSpace(string(out)); got != rel+": eol: lf" {
			t.Errorf("%s: .gitattributes gives %q, want eol lf", rel, got)
		}
		data, err := os.ReadFile(filepath.Join(scriptsDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if strings.Contains(string(data), "\r") {
			t.Errorf("%s contains a carriage return", rel)
		}
	}
	if checked == 0 {
		t.Fatal("no files under plugins/claude-code/scripts")
	}
}

// entireioSkillsNames are the skill names entireio/skills ships in its plugin
// named "entire". A copy of the upstream part of entireSkillNames in
// cmd/entire/cli/telemetry/skill_official.go (unexported there); keep the two
// in step. Claude Code qualifies a plugin skill by plugin name only, so this
// plugin (also "entire") shipping one of these names would give a user with
// both installed two different "entire:<name>" skills.
var entireioSkillsNames = []string{
	"address-findings", "explain", "recall", "replay", "review", "search",
	"session-crosslink", "session-handoff", "session-to-skill", "teach",
	"using-entire", "what-happened",
}

// pluginSkillNames returns the name field of every skill the plugin ships,
// checking that each matches its directory.
func pluginSkillNames(t *testing.T) []string {
	t.Helper()
	skillsDir := filepath.Join(repoRoot(t), "plugins", "claude-code", "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		t.Fatalf("read %s: %v", skillsDir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(skillsDir, e.Name(), "SKILL.md"))
		if err != nil {
			t.Fatalf("skill %s: %v", e.Name(), err)
		}
		m := regexp.MustCompile(`(?m)\A---\n(?:.*\n)*?name: *(\S+) *\n`).FindSubmatch(data)
		if m == nil {
			t.Fatalf("skill %s: SKILL.md has no name in its front matter", e.Name())
		}
		if name := string(m[1]); name != e.Name() {
			t.Errorf("skill directory %s holds a skill named %q", e.Name(), name)
		}
		names = append(names, string(m[1]))
	}
	if len(names) == 0 {
		t.Fatal("the plugin ships no skills")
	}
	return names
}

func TestClaudePluginSkillNamesDoNotClashWithEntireSkills(t *testing.T) {
	t.Parallel()
	for _, name := range pluginSkillNames(t) {
		if slices.Contains(entireioSkillsNames, name) {
			t.Errorf("skill %q is also an entireio/skills skill; both would be entire:%s", name, name)
		}
	}
}

// TestClaudePluginSkillReferencesExist checks that the session-start context
// and the README name a skill the plugin ships.
func TestClaudePluginSkillReferencesExist(t *testing.T) {
	t.Parallel()
	shipped := pluginSkillNames(t)
	root := filepath.Join(repoRoot(t), "plugins", "claude-code")
	ref := regexp.MustCompile("entire:([a-z0-9-]+)(?: skill|`\\))")
	for _, rel := range []string{"scripts/session-start.sh", "README.md"} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		matches := ref.FindAllSubmatch(data, -1)
		if len(matches) == 0 {
			t.Errorf("%s names no entire:<skill>", rel)
		}
		for _, m := range matches {
			if !slices.Contains(shipped, string(m[1])) {
				t.Errorf("%s names entire:%s, which the plugin does not ship", rel, m[1])
			}
		}
	}
}
