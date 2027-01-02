package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// claudeProjectSettingsFiles are the project settings files Claude Code loads
// hooks from, relative to the repository root.
var claudeProjectSettingsFiles = []string{
	filepath.Join(".claude", "settings.json"),
	filepath.Join(".claude", "settings.local.json"),
}

// ProjectClaudeHooks returns the Entire Claude Code hooks in repoDir's project
// settings files (.claude/settings.json and .claude/settings.local.json), each
// as "<file>: <command>". A hook is Entire's when its command runs
// `entire hooks claude-code`, however it is wrapped. A missing file has none;
// one that is not JSON is an error.
func ProjectClaudeHooks(repoDir string) ([]string, error) {
	var found []string
	for _, rel := range claudeProjectSettingsFiles {
		data, err := os.ReadFile(filepath.Join(repoDir, rel))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		var settings map[string]any
		if err := json.Unmarshal(data, &settings); err != nil {
			return nil, fmt.Errorf("parse %s: %w", rel, err)
		}
		for _, command := range hookCommands(settings["hooks"]) {
			if strings.Contains(command, "hooks claude-code") {
				found = append(found, rel+": "+command)
			}
		}
	}
	return found, nil
}

// hookCommands returns every "command" string under v, a settings file's
// hooks value, whatever its nesting.
func hookCommands(v any) []string {
	var out []string
	switch v := v.(type) {
	case map[string]any:
		for key, value := range v {
			if command, ok := value.(string); ok && key == "command" {
				out = append(out, command)
				continue
			}
			out = append(out, hookCommands(value)...)
		}
	case []any:
		for _, value := range v {
			out = append(out, hookCommands(value)...)
		}
	}
	return out
}

// VerifyRepo fails a plugin-runner test whose repository ends with Entire
// Claude Code hooks in its project settings, or whose run's shared Entire
// config ($ENTIRE_CONFIG_DIR, set by TestMain) ends with global enable's
// state. While a project hook can run, the plugin's copy steps aside, so the
// test would have passed on the committed hooks rather than the plugin; and
// global enable in the shared config would give every test user-level hooks
// and a pinned binary it never asked for. Only TestClaudePluginGlobalCapture
// enables globally, and it does so in a config directory of its own.
func (c *Claude) VerifyRepo(repoDir string) error {
	return c.verifyRepo(repoDir, os.Getenv("ENTIRE_CONFIG_DIR"))
}

// verifyRepo is VerifyRepo with the run's Entire config directory given, ""
// for none.
func (c *Claude) verifyRepo(repoDir, configDir string) error {
	if c.pluginDir == "" {
		return nil
	}
	hooks, err := ProjectClaudeHooks(repoDir)
	if err != nil {
		return fmt.Errorf("check the project's Claude Code settings: %w", err)
	}
	if len(hooks) > 0 {
		return fmt.Errorf("the repository ended with Entire Claude Code hooks in its project settings, so the plugin's capture stepped aside:\n  %s", strings.Join(hooks, "\n  "))
	}
	if configDir != "" {
		leftovers, err := GlobalEnableState(configDir)
		if err != nil {
			return fmt.Errorf("check the run's Entire config: %w", err)
		}
		if len(leftovers) > 0 {
			return fmt.Errorf("the run's shared Entire config %s has global enable's state, which no test may write there:\n  %s", configDir, strings.Join(leftovers, "\n  "))
		}
	}
	return nil
}

// GlobalEnableState returns what of `entire enable --global` the Entire config
// directory configDir holds: a user settings file that records repositories
// (global_enable, or a repos rule that enables one), the user-level hook records and the pinned
// hook binary, and a Claude profile's claude_capture choice. Missing files
// hold nothing; a file that is not JSON is an error.
func GlobalEnableState(configDir string) ([]string, error) {
	var found []string
	for _, name := range []string{"user-hooks.json", "user-hooks-binary.json", "user-hooks-binary.path"} {
		if _, err := os.Lstat(filepath.Join(configDir, name)); err == nil {
			found = append(found, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("stat %s: %w", name, err)
		}
	}
	settings, err := readJSONFile(filepath.Join(configDir, "settings.json"))
	if err != nil {
		return nil, err
	}
	if settings["global_enable"] == true {
		found = append(found, "settings.json: global_enable")
	}
	repos, _ := settings["repos"].(map[string]any)
	for key, value := range repos {
		if rule, ok := value.(map[string]any); ok && rule["enabled"] == true {
			found = append(found, "settings.json: repos rule enabling "+key)
		}
	}
	record, err := readJSONFile(filepath.Join(configDir, "claude-plugin.json"))
	if err != nil {
		return nil, err
	}
	profiles, _ := record["profiles"].(map[string]any)
	for key, value := range profiles {
		if profile, ok := value.(map[string]any); ok && profile["claude_capture"] != nil {
			found = append(found, fmt.Sprintf("claude-plugin.json: claude_capture %v for %s", profile["claude_capture"], key))
		}
	}
	return found, nil
}

// readJSONFile decodes the JSON object at path; a missing file is an empty
// object.
func readJSONFile(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	obj := map[string]any{}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return obj, nil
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
