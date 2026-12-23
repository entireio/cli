package agents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestClaudeRunnerNames(t *testing.T) {
	t.Parallel()
	hooks, plugin := &Claude{}, &Claude{pluginDir: "/plugin"}
	if got := hooks.Name(); got != "claude-code" {
		t.Errorf("hooks runner Name() = %q, want claude-code", got)
	}
	if got := plugin.Name(); got != ClaudePluginAgentName {
		t.Errorf("plugin runner Name() = %q, want %s", got, ClaudePluginAgentName)
	}
	for _, c := range []*Claude{hooks, plugin} {
		if got := c.EntireAgent(); got != "claude-code" {
			t.Errorf("%s EntireAgent() = %q, want claude-code", c.Name(), got)
		}
	}
}

func TestClaudePluginArgsAndEnvOnlyForThePluginRunner(t *testing.T) {
	t.Parallel()
	hooks, plugin := &Claude{}, &Claude{pluginDir: "/plugin"}
	if args := hooks.pluginArgs(); len(args) != 0 {
		t.Errorf("hooks runner pluginArgs() = %q, want none", args)
	}
	if args := plugin.pluginArgs(); !slices.Equal(args, []string{"--plugin-dir", "/plugin"}) {
		t.Errorf("plugin runner pluginArgs() = %q", args)
	}
	for _, c := range []*Claude{hooks, plugin} {
		for _, name := range claudeUnsetEnv {
			if !slices.Contains(c.unsetEnv(), name) {
				t.Errorf("%s does not drop %s", c.Name(), name)
			}
		}
	}
	for _, name := range claudePluginInputEnv {
		if slices.Contains(hooks.unsetEnv(), name) {
			t.Errorf("hooks runner drops the plugin input %s", name)
		}
		if !slices.Contains(plugin.unsetEnv(), name) {
			t.Errorf("plugin runner does not drop the plugin input %s", name)
		}
	}
}

// TestClaudePluginDirHoldsThePlugin fails when the plugin runner's default
// directory no longer holds the plugin, as after a move of plugins/claude-code,
// or when a relative override is not taken from the checkout's root.
// Not parallel: it sets the override for the process.
func TestClaudePluginDirHoldsThePlugin(t *testing.T) {
	t.Setenv(ClaudePluginDirEnv, "")
	dir := claudePluginDir()
	if _, err := os.Stat(filepath.Join(dir, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("claudePluginDir() = %s holds no plugin: %v", dir, err)
	}

	t.Setenv(ClaudePluginDirEnv, filepath.Join("plugins", "claude-code"))
	if got := claudePluginDir(); got != dir {
		t.Errorf("relative override: claudePluginDir() = %s, want the checkout's %s", got, dir)
	}
	abs := t.TempDir()
	t.Setenv(ClaudePluginDirEnv, abs)
	if got := claudePluginDir(); got != abs {
		t.Errorf("absolute override: claudePluginDir() = %s, want %s", got, abs)
	}
}

func TestClaudePluginPrepareRepo(t *testing.T) {
	t.Parallel()

	t.Run("hooks runner leaves the settings alone", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		path := writeProjectSettings(t, repo, `{"hooks":{"Stop":[]}}`)
		if err := (&Claude{}).PrepareRepo(repo); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != `{"hooks":{"Stop":[]}}` {
			t.Errorf("settings changed: %s", data)
		}
	})

	t.Run("plugin runner swaps the hooks for the plugin", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		path := writeProjectSettings(t, repo,
			`{"hooks":{"Stop":[]},"permissions":{"allow":["Bash"]},"enabledPlugins":{"other@market":false}}`)
		if err := (&Claude{pluginDir: fakePluginDir(t)}).PrepareRepo(repo); err != nil {
			t.Fatal(err)
		}
		got := readProjectSettings(t, path)
		if _, ok := got["hooks"]; ok {
			t.Errorf("hooks kept: %v", got)
		}
		if _, ok := got["permissions"]; !ok {
			t.Errorf("permissions dropped: %v", got)
		}
		plugins, ok := got["enabledPlugins"].(map[string]any)
		if !ok {
			t.Fatalf("enabledPlugins is %T, want an object", got["enabledPlugins"])
		}
		if plugins[ClaudePluginID] != true {
			t.Errorf("enabledPlugins[%s] = %v, want true", ClaudePluginID, plugins[ClaudePluginID])
		}
		if plugins["other@market"] != false {
			t.Errorf("enabledPlugins[other@market] = %v, want it kept as false", plugins["other@market"])
		}
	})

	t.Run("plugin runner writes settings when there are none", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		if err := (&Claude{pluginDir: fakePluginDir(t)}).PrepareRepo(repo); err != nil {
			t.Fatal(err)
		}
		got := readProjectSettings(t, filepath.Join(repo, ".claude", "settings.json"))
		plugins, ok := got["enabledPlugins"].(map[string]any)
		if !ok || plugins[ClaudePluginID] != true {
			t.Errorf("settings = %v, want enabledPlugins[%s] true", got, ClaudePluginID)
		}
	})

	t.Run("plugin runner refuses a directory without the plugin", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		path := writeProjectSettings(t, repo, `{"hooks":{"Stop":[]}}`)
		if err := (&Claude{pluginDir: t.TempDir()}).PrepareRepo(repo); err == nil {
			t.Fatal("PrepareRepo accepted a directory with no .claude-plugin/plugin.json")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != `{"hooks":{"Stop":[]}}` {
			t.Errorf("settings changed after the refusal: %s", data)
		}
	})
}

func writeProjectSettings(t *testing.T, repo, content string) string {
	t.Helper()
	path := filepath.Join(repo, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readProjectSettings(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("parse %s: %v\n%s", path, err, data)
	}
	return settings
}

func fakePluginDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	manifest := filepath.Join(dir, ".claude-plugin", "plugin.json")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(`{"name":"entire"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestClaudePluginVerifyRepo(t *testing.T) {
	t.Parallel()
	const entireHook = `{"hooks":{"Stop":[{"matcher":"","hooks":[{"type":"command","command":"sh -c 'exec entire hooks claude-code stop'"}]}]}}`
	const otherHook = `{"hooks":{"Stop":[{"matcher":"","hooks":[{"type":"command","command":"echo done"}]}]},"enabledPlugins":{"entire@entire":true}}`
	plugin := &Claude{pluginDir: "/plugin"}

	t.Run("no project settings", func(t *testing.T) {
		t.Parallel()
		if err := plugin.verifyRepo(t.TempDir(), ""); err != nil {
			t.Errorf("VerifyRepo: %v", err)
		}
	})
	t.Run("only other hooks", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeProjectSettings(t, repo, otherHook)
		if err := plugin.verifyRepo(repo, ""); err != nil {
			t.Errorf("VerifyRepo: %v", err)
		}
	})
	for _, file := range []string{"settings.json", "settings.local.json"} {
		t.Run("entire hook in "+file, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			path := filepath.Join(repo, ".claude", file)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(entireHook), 0o644); err != nil {
				t.Fatal(err)
			}
			hooks, err := ProjectClaudeHooks(repo)
			if err != nil {
				t.Fatal(err)
			}
			if len(hooks) != 1 {
				t.Errorf("ProjectClaudeHooks = %q, want the one Entire hook", hooks)
			}
			if err := plugin.verifyRepo(repo, ""); err == nil {
				t.Error("VerifyRepo accepted a project with an Entire Claude Code hook")
			}
			if err := (&Claude{}).verifyRepo(repo, ""); err != nil {
				t.Errorf("hooks runner VerifyRepo: %v", err)
			}
		})
	}
	t.Run("malformed settings", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeProjectSettings(t, repo, `{"hooks":`)
		if err := plugin.verifyRepo(repo, ""); err == nil {
			t.Error("VerifyRepo accepted settings it cannot parse")
		}
	})
}

func TestGlobalEnableState(t *testing.T) {
	t.Parallel()
	write := func(t *testing.T, dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a run's own config holds none", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		write(t, dir, "claude-plugin.json", `{"profiles":{"/tmp/c":{"plugin_version":"0.2.0","last_seen":"2026-12-23T00:00:00Z"}}}`)
		write(t, dir, "settings.json", `{"preferences":{"telemetry":false},"repos":{"/r":{"overlap_check":true}}}`)
		got, err := GlobalEnableState(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("GlobalEnableState = %q, want none", got)
		}
	})

	t.Run("global enable's state is all reported", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		write(t, dir, "settings.json", `{"global_enable":true,"repos":{"/r":{"enabled":true}}}`)
		write(t, dir, "user-hooks.json", `{}`)
		write(t, dir, "user-hooks-binary.json", `{"path":"/bin/entire"}`)
		write(t, dir, "user-hooks-binary.path", "/bin/entire\n")
		write(t, dir, "claude-plugin.json", `{"profiles":{"/tmp/c":{"claude_capture":"plugin"}}}`)
		got, err := GlobalEnableState(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 6 {
			t.Errorf("GlobalEnableState = %q, want 6 entries", got)
		}
		if err := (&Claude{pluginDir: "/plugin"}).verifyRepo(t.TempDir(), dir); err == nil {
			t.Error("verifyRepo accepted a run config with global enable's state")
		}
		if err := (&Claude{}).verifyRepo(t.TempDir(), dir); err != nil {
			t.Errorf("hooks runner verifyRepo: %v", err)
		}
	})

	t.Run("malformed settings", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		write(t, dir, "settings.json", `{`)
		if _, err := GlobalEnableState(dir); err == nil {
			t.Error("GlobalEnableState accepted settings it cannot parse")
		}
	})
}
