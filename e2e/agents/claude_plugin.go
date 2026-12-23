package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// ClaudePluginAgentName is the runner that records Claude Code through the
// Entire plugin instead of the hooks `entire enable` commits.
const ClaudePluginAgentName = "claude-code-plugin"

// ClaudePluginDirEnv overrides the plugin directory the claude-code-plugin
// runner loads, which is otherwise this checkout's plugins/claude-code. A
// relative value is taken from the checkout's root.
const ClaudePluginDirEnv = "E2E_CLAUDE_PLUGIN_DIR"

// ClaudePluginID is the plugin id a project's enabledPlugins names to turn
// the Entire plugin on (marketplace "entire", plugin "entire").
const ClaudePluginID = "entire@entire"

// claudePluginInputEnv are the environment inputs of the plugin's scripts
// (plugins/claude-code/scripts/session-start.sh and capture.sh) and of the
// plugin-scope hooks in the CLI. The plugin runner drops them from the
// runner's environment: each would make the run depend on the developer's
// setup rather than the checkout, by naming another entire binary, installing
// or refreshing one, taking the session for a cloud session or a fresh
// install, adding context, or (ENTIRE_REVIEW_HOOKS_OWN_SESSION) switching
// capture off.
var claudePluginInputEnv = []string{
	"CLAUDE_CODE_REMOTE",
	"CLAUDE_PLUGIN_OPTION_ENTIREBINARY",
	"ENTIRE_PLUGIN_AUTO_INSTALL",
	"ENTIRE_PLUGIN_CLI_VERSION",
	"ENTIRE_PLUGIN_FRESH_INSTALL",
	"ENTIRE_PLUGIN_INSTALL_DIR",
	"ENTIRE_PLUGIN_INSTALLED_BINARY",
	"ENTIRE_PLUGIN_NETCHECK_URL",
	"ENTIRE_PLUGIN_RELEASE_BASES",
	"ENTIRE_PLUGIN_SESSION_CONTEXT_FILE",
	"ENTIRE_PLUGIN_TEST_ORIGINS",
	"ENTIRE_REVIEW_HOOKS_OWN_SESSION",
}

func init() {
	// The plugin's hooks run with Git Bash on Windows, which the E2E setup
	// there does not provide; the leg is Unix only.
	if runtime.GOOS == "windows" {
		return
	}
	if env := os.Getenv("E2E_AGENT"); env != "" && env != ClaudePluginAgentName {
		return
	}
	Register(&Claude{pluginDir: claudePluginDir()})
}

// claudePluginDir is the plugin directory the plugin runner loads:
// $E2E_CLAUDE_PLUGIN_DIR, else plugins/claude-code in the checkout this file
// belongs to. A relative override is taken from that checkout's root, not the
// working directory, which `go test` sets to the test package's. It is not
// checked here, so registering the runner cannot fail; PrepareRepo refuses a
// directory that holds no plugin.
func claudePluginDir() string {
	_, file, _, ok := runtime.Caller(0)
	root := ""
	if ok {
		root = filepath.Join(filepath.Dir(file), "..", "..")
	}
	dir := os.Getenv(ClaudePluginDirEnv)
	switch {
	case dir == "" && root == "":
		return ""
	case dir == "":
		return filepath.Join(root, "plugins", "claude-code")
	case filepath.IsAbs(dir) || root == "":
		return filepath.Clean(dir)
	default:
		return filepath.Join(root, dir)
	}
}

// ClaudePluginDir returns the plugin directory a claude-code-plugin runner
// loads, or "" for any other agent.
func ClaudePluginDir(a Agent) string {
	if c, ok := a.(*Claude); ok {
		return c.pluginDir
	}
	return ""
}

// pluginArgs are the flags that load the plugin, for the plugin runner only.
// Never --bare alongside them: it skips plugin hooks.
func (c *Claude) pluginArgs() []string {
	if c.pluginDir == "" {
		return nil
	}
	return []string{"--plugin-dir", c.pluginDir}
}

// PrepareRepo turns a repository `entire enable --agent claude-code` set up
// over to the plugin, for the plugin runner: it removes the Claude Code hooks
// enable wrote to .claude/settings.json and turns the Entire plugin on there
// instead. Entire stays enabled (.entire and the git hooks are untouched), and
// the CLI counts the project's enabledPlugins entry as opting Claude Code
// capture in. The hooks must go: while a committed Entire hook can run, the
// plugin's copy steps aside, and the leg would test the committed hooks.
func (c *Claude) PrepareRepo(repoDir string) error {
	if c.pluginDir == "" {
		return nil
	}
	manifest := filepath.Join(c.pluginDir, ".claude-plugin", "plugin.json")
	if _, err := os.Stat(manifest); err != nil {
		return fmt.Errorf("claude-code-plugin: no Claude Code plugin at %s (set %s): %w", c.pluginDir, ClaudePluginDirEnv, err)
	}
	return useClaudePluginInProject(filepath.Join(repoDir, ".claude", "settings.json"))
}

// useClaudePluginInProject rewrites the project settings file at path: the
// hooks key goes, enabledPlugins[ClaudePluginID] becomes true, and every other
// key is kept as it was.
func useClaudePluginInProject(path string) error {
	settings := map[string]any{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &settings); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
		}
	default:
		return fmt.Errorf("read %s: %w", path, err)
	}
	delete(settings, "hooks")
	plugins, ok := settings["enabledPlugins"].(map[string]any)
	if !ok {
		plugins = map[string]any{}
	}
	plugins[ClaudePluginID] = true
	settings["enabledPlugins"] = plugins
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// ExtraArtifacts keeps the project settings the plugin runner rewrote, so a
// failed run shows what Claude Code and the CLI were given.
func (c *Claude) ExtraArtifacts(repoDir string) map[string]string {
	if c.pluginDir == "" {
		return nil
	}
	return map[string]string{
		"claude-project-settings.json": filepath.Join(repoDir, ".claude", "settings.json"),
	}
}
