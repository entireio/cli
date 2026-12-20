package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func TestHookScopeIsPlugin(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]bool{
		"user/plugin-v1": true,
		"user/plugin-v9": true,
		"user/v2":        false,
		"user":           false,
		"plugin/v1":      false,
		"":               false,
	} {
		assert.Equal(t, want, hookScopeIsPlugin(value), value)
	}
	// Still user scope, so every user-scope behaviour applies.
	assert.True(t, strings.HasPrefix(claudecode.PluginScopePrefix, "user"))
}

// pluginScopedHookCmd is scopedHookCmd with a payload on the verb's stdin.
func pluginScopedHookCmd(t *testing.T, payload string) *cobra.Command {
	t.Helper()
	root := &cobra.Command{Use: "hooks"}
	root.PersistentFlags().String(hooksScopeFlag, "", "")
	verb := &cobra.Command{Use: "stop", RunE: func(*cobra.Command, []string) error { return nil }}
	root.AddCommand(verb)
	root.SetArgs([]string{"stop", "--" + hooksScopeFlag + "=" + claudecode.PluginScopePrefix + "v1"})
	root.SetContext(context.Background())
	require.NoError(t, root.Execute())
	verb.SetIn(strings.NewReader(payload))
	return verb
}

// The payload is read once and stays readable for the event parser.
func TestPluginScopePayload_RefeedsStdin(t *testing.T) {
	t.Parallel()
	payload := `{"session_id":"s1","tool_name":"Agent"}`
	cmd := pluginScopedHookCmd(t, payload)
	assert.JSONEq(t, payload, string(pluginScopePayload(cmd)))
	assert.JSONEq(t, payload, string(pluginScopePayload(cmd)), "cached")
	var buf bytes.Buffer
	_, err := buf.ReadFrom(cmd.InOrStdin())
	require.NoError(t, err)
	assert.JSONEq(t, payload, buf.String(), "stdin still carries the payload")
}

// A Claude Code plugin-scope hook asks the plugin rule: with global enable
// and no other copy it runs; once the project carries Entire's hook for the
// event and `entire` is on PATH it steps aside. Another agent's plugin scope
// answers as user scope.
func TestUserScopeStepsAside_PluginScope(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("PATH fixture is a sh script")
	}
	t.Cleanup(osroot.ResetShared)
	entireDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", entireDir)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(claudecode.ReviewHooksOwnSessionEnvVar, "")
	isolateAgentUserHomes(t)
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "entire"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	payload := `{"session_id":"s1"}`
	assert.False(t, userScopeStepsAside(pluginScopedHookCmd(t, payload), agent.AgentNameClaudeCode, claudecode.HookNameStop), "no other copy: the plugin captures")

	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".claude"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".claude", "settings.json"), []byte(
		`{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}]}}`), 0o600))
	assert.True(t, userScopeStepsAside(pluginScopedHookCmd(t, payload), agent.AgentNameClaudeCode, claudecode.HookNameStop), "project copy acts")
	assert.False(t, userScopeStepsAside(pluginScopedHookCmd(t, payload), agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit), "uncovered event: the plugin captures")
	assert.False(t, userScopeStepsAside(pluginScopedHookCmd(t, payload), agent.AgentNameCodex, "session-start"), "codex has no plugin rule: user scope, no project install")
}

// A plugin-scope hook records that the plugin ran even where Entire is not
// enabled, and outside any repository; the record carries the plugin's
// version from its manifest.
func TestPluginScopeHook_RecordsPresenceEverywhere(t *testing.T) {
	for name, inRepo := range map[string]bool{"never-enabled repository": true, "outside a repository": false} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(osroot.ResetShared)
			entireDir := t.TempDir()
			t.Setenv("ENTIRE_CONFIG_DIR", entireDir)
			claudeDir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
			isolateAgentUserHomes(t)
			pluginRoot := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(pluginRoot, ".claude-plugin"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(pluginRoot, ".claude-plugin", "plugin.json"), []byte(`{"version":"0.2.0"}`), 0o600))
			t.Setenv("CLAUDE_PLUGIN_ROOT", pluginRoot)
			dir := t.TempDir()
			if inRepo {
				testutil.InitRepo(t, dir)
			}
			t.Chdir(dir)

			root := NewRootCmd()
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			root.SetIn(strings.NewReader(`{"session_id":"s1"}`))
			root.SetArgs([]string{"hooks", "claude-code", "--scope=" + claudecode.PluginScopePrefix + "v1", "stop"})
			require.NoError(t, root.Execute(), out.String())
			assert.Empty(t, out.String())

			profile, err := claudecode.ReadPluginProfile()
			require.NoError(t, err)
			assert.Equal(t, "0.2.0", profile.PluginVersion)
			assert.False(t, profile.LastSeen.IsZero())
			assert.False(t, profile.CapturesThroughPlugin())
		})
	}
}

// In a checkout whose .entire is not a directory, a plugin-scope hook that
// would not capture there (Claude Code capture not opted in) exits 0
// quietly, while one that would capture (global enable, no other copy)
// still fails with the remedy, as a user-level hook does.
func TestPluginScopeHook_BrokenEntireDir(t *testing.T) {
	for name, tc := range map[string]struct {
		globalEnable bool
		wantErr      bool
	}{
		"not opted in: quiet":           {},
		"plugin would capture: refuses": {globalEnable: true, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(osroot.ResetShared)
			entireDir := t.TempDir()
			t.Setenv("ENTIRE_CONFIG_DIR", entireDir)
			if tc.globalEnable {
				require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
			}
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Setenv(claudecode.ReviewHooksOwnSessionEnvVar, "")
			isolateAgentUserHomes(t)
			repo := t.TempDir()
			testutil.InitRepo(t, repo)
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire"), []byte("x"), 0o600))
			t.Chdir(repo)
			t.Setenv("CLAUDE_PROJECT_DIR", repo)

			root := NewRootCmd()
			var out, errOut bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&errOut)
			root.SetIn(strings.NewReader(`{"session_id":"s1"}`))
			root.SetArgs([]string{"hooks", "claude-code", "--scope=" + claudecode.PluginScopePrefix + "v1", "stop"})
			err := root.Execute()
			if tc.wantErr {
				require.Error(t, err)
				assert.NotEmpty(t, errOut.String(), "the remedy is printed")
				return
			}
			require.NoError(t, err, errOut.String())
			assert.Empty(t, out.String())
			assert.Empty(t, errOut.String())
			assert.FileExists(t, filepath.Join(entireDir, claudecode.PluginPresenceFile), "presence is still recorded")
		})
	}
}

// A user-level hook (user/v<N>) writes no presence record.
func TestUserScopeHook_RecordsNoPresence(t *testing.T) {
	t.Cleanup(osroot.ResetShared)
	entireDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	isolateAgentUserHomes(t)
	t.Chdir(t.TempDir())
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetIn(strings.NewReader(`{"session_id":"s1"}`))
	root.SetArgs([]string{"hooks", "claude-code", "--scope=" + claudecode.UserScopePrefix + "2", "stop"})
	require.NoError(t, root.Execute())
	_, err := os.Stat(filepath.Join(entireDir, claudecode.PluginPresenceFile))
	assert.True(t, os.IsNotExist(err), "presence record written for a user-level hook")
}

// errReader fails every read, so a command that reads stdin fails visibly.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("stdin must not be read") }

// The capability probe prints exactly one line from anywhere: outside a
// repository, and in repositories whose settings are corrupt or whose .entire
// is not a directory. It never reads stdin.
func TestClaudePluginCapabilities_RunsAnywhere(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string){
		"outside a repository": func(*testing.T, string) {},
		"corrupt settings": func(t *testing.T, dir string) {
			t.Helper()
			testutil.InitRepo(t, dir)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".entire"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.json"), []byte(`{"enabled": tru`), 0o600))
		},
		".entire is a file": func(t *testing.T, dir string) {
			t.Helper()
			testutil.InitRepo(t, dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire"), []byte("x"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(osroot.ResetShared)
			entireDir := t.TempDir()
			t.Setenv("ENTIRE_CONFIG_DIR", entireDir)
			require.NoError(t, os.WriteFile(filepath.Join(entireDir, "config.json"), []byte(`{not json`), 0o600))
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			isolateAgentUserHomes(t)
			dir := t.TempDir()
			setup(t, dir)
			t.Chdir(dir)

			root := NewRootCmd()
			var out, errOut bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&errOut)
			root.SetIn(errReader{})
			root.SetArgs([]string{"hooks", "claude-code", "plugin-capabilities"})
			require.NoError(t, root.Execute(), errOut.String())
			assert.Equal(t, claudecode.PluginCapabilitiesLine()+"\n", out.String())
			assert.Empty(t, errOut.String())
		})
	}
}

// sessionStartWriterAgent records which session-start response it wrote.
type sessionStartWriterAgent struct {
	agent.Agent

	plain, withContext []string
}

func (a *sessionStartWriterAgent) WriteHookResponse(message string) error {
	a.plain = append(a.plain, message)
	return nil
}

func (a *sessionStartWriterAgent) WriteSessionStartResponse(message, additionalContext string) error { //nolint:unparam // implements agent.SessionStartContextWriter
	a.withContext = append(a.withContext, message+"|"+additionalContext)
	return nil
}

// Only a plugin-scope session-start with a context file carries the plugin's
// context in its response.
func TestWriteSessionStartResponse_PluginContext(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ctx.txt")
	require.NoError(t, os.WriteFile(file, []byte("plugin says hi\n"), 0o600))
	t.Setenv(claudecode.PluginSessionContextFileEnvVar, file)

	ag := &sessionStartWriterAgent{}
	require.NoError(t, writeSessionStartResponse(withPluginScopeHook(context.Background(), true), ag, ag, "banner"))
	require.NoError(t, writeSessionStartResponse(withPluginScopeHook(context.Background(), false), ag, ag, "banner"))
	t.Setenv(claudecode.PluginSessionContextFileEnvVar, "")
	require.NoError(t, writeSessionStartResponse(withPluginScopeHook(context.Background(), true), ag, ag, "banner"))

	assert.Equal(t, []string{"banner|plugin says hi"}, ag.withContext)
	assert.Equal(t, []string{"banner", "banner"}, ag.plain)
}
