package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	agentpkg "github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/testutil"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/stretchr/testify/require"
)

// setupTestEnv creates a temp dir, sets CWD and CODEX_HOME for test isolation.
// Cannot be parallel (uses t.Chdir and t.Setenv which are process-global).
func setupTestEnv(t *testing.T) string {
	t.Helper()
	tempDir := t.TempDir()
	// Installing hooks anchors a process-wide os.Root on the worktree root
	// (worktreedir.OpenAt -> osroot.Shared), which is never closed. Windows
	// cannot remove a directory while a handle to it is open, so the registry
	// must be closed before t.TempDir's RemoveAll — t.Cleanup is LIFO, and
	// TempDir registered its removal first, so this runs before it.
	t.Cleanup(osroot.ResetShared)
	t.Chdir(tempDir)
	t.Setenv("CODEX_HOME", filepath.Join(tempDir, ".codex-home"))
	return tempDir
}

func TestInstallHooks_CreatesHooksJSONOnly(t *testing.T) {
	tempDir := setupTestEnv(t)

	ag := &CodexAgent{}
	count, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, len(managedHooks), count)

	hooksFile, _ := readHooksFile(t, tempDir)

	assertHookCommand(t, hooksFile.Hooks.SessionStart, agentpkg.WrapProductionJSONWarningHookCommand("entire hooks codex session-start", agentpkg.WarningFormatSingleLine), "SessionStart")
	assertHookCommand(t, hooksFile.Hooks.SessionEnd, agentpkg.WrapProductionSilentHookCommand("entire hooks codex session-end"), "SessionEnd")
	assertHookCommand(t, hooksFile.Hooks.UserPromptSubmit, agentpkg.WrapProductionSilentHookCommand("entire hooks codex user-prompt-submit"), "UserPromptSubmit")
	assertHookCommand(t, hooksFile.Hooks.Stop, agentpkg.WrapProductionSilentHookCommand("entire hooks codex stop"), "Stop")
	assertHookCommand(t, hooksFile.Hooks.PostToolUse, agentpkg.WrapProductionSilentHookCommand("entire hooks codex post-tool-use"), "PostToolUse")

	// Hooks are enabled by default in Codex, so no .codex/config.toml is
	// written. A TOML file there is actively harmful when the repo lives
	// inside <CODEX_HOME>/agents, where Codex's agent-role scanner rejects
	// it at startup (entireio/cli#842).
	projectConfig := filepath.Join(tempDir, ".codex", "config.toml")
	_, err = os.Stat(projectConfig)
	require.True(t, os.IsNotExist(err), "install must not create .codex/config.toml")
}

func TestInstallHooks_WindowsWrapperProbeSuccessKeepsWrappedCommands(t *testing.T) {
	tempDir := setupTestEnv(t)
	withCodexHookEnvironment(t, "windows", true)

	ag := &CodexAgent{}
	count, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, len(managedHooks), count)

	hooksFile, _ := readHooksFile(t, tempDir)

	assertHookCommand(t, hooksFile.Hooks.SessionStart, agentpkg.WrapProductionJSONWarningHookCommand("entire hooks codex session-start", agentpkg.WarningFormatSingleLine), "SessionStart")
	assertHookCommand(t, hooksFile.Hooks.SessionEnd, agentpkg.WrapProductionSilentHookCommand("entire hooks codex session-end"), "SessionEnd")
	assertHookCommand(t, hooksFile.Hooks.UserPromptSubmit, agentpkg.WrapProductionSilentHookCommand("entire hooks codex user-prompt-submit"), "UserPromptSubmit")
	assertHookCommand(t, hooksFile.Hooks.Stop, agentpkg.WrapProductionSilentHookCommand("entire hooks codex stop"), "Stop")
	assertHookCommand(t, hooksFile.Hooks.PostToolUse, agentpkg.WrapProductionSilentHookCommand("entire hooks codex post-tool-use"), "PostToolUse")
}

func TestInstallHooks_WindowsWrapperProbeFailureUsesWindowsCommands(t *testing.T) {
	tempDir := setupTestEnv(t)
	withCodexHookEnvironment(t, "windows", false)

	ag := &CodexAgent{}
	count, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, len(managedHooks), count)

	hooksFile, data := readHooksFile(t, tempDir)

	assertHookCommand(t, hooksFile.Hooks.SessionStart, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex session-start"), "SessionStart")
	assertHookCommand(t, hooksFile.Hooks.SessionEnd, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex session-end"), "SessionEnd")
	assertHookCommand(t, hooksFile.Hooks.UserPromptSubmit, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex user-prompt-submit"), "UserPromptSubmit")
	assertHookCommand(t, hooksFile.Hooks.Stop, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex stop"), "Stop")
	assertHookCommand(t, hooksFile.Hooks.PostToolUse, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex post-tool-use"), "PostToolUse")
	require.NotContains(t, string(data), "sh -c")
	require.NotContains(t, string(data), "command -v entire")
	require.Contains(t, string(data), "where.exe entire")
}

func TestInstallHooks_WindowsWrapperProbeFailureMigratesToWindowsCommands(t *testing.T) {
	tempDir := setupTestEnv(t)
	wrapperWorks := true
	withCodexHookEnvironmentFunc(t, "windows", func(context.Context, string) bool {
		return wrapperWorks
	})

	ag := &CodexAgent{}
	count, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, len(managedHooks), count)

	wrapperWorks = false
	count, err = ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, len(managedHooks), count)

	hooksFile, data := readHooksFile(t, tempDir)

	assertHookCommand(t, hooksFile.Hooks.SessionStart, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex session-start"), "SessionStart")
	assertHookCommand(t, hooksFile.Hooks.SessionEnd, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex session-end"), "SessionEnd")
	assertHookCommand(t, hooksFile.Hooks.UserPromptSubmit, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex user-prompt-submit"), "UserPromptSubmit")
	assertHookCommand(t, hooksFile.Hooks.Stop, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex stop"), "Stop")
	assertHookCommand(t, hooksFile.Hooks.PostToolUse, agentpkg.WrapWindowsProductionSilentHookCommand("entire hooks codex post-tool-use"), "PostToolUse")
	require.NotContains(t, string(data), "sh -c")
	require.NotContains(t, string(data), "command -v entire")
	require.Contains(t, string(data), "where.exe entire")
}

func TestInstallHooks_Idempotent(t *testing.T) {
	setupTestEnv(t)

	ag := &CodexAgent{}

	count1, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, len(managedHooks), count1)

	count2, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 0, count2)
}

func TestInstallHooks_RejectsOversizedHooksFile(t *testing.T) {
	tempDir := setupTestEnv(t)
	hooksPath := filepath.Join(tempDir, ".codex", HooksFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(hooksPath), 0o750))
	contents := `{"padding":"` + strings.Repeat("x", maxHooksFileBytes) + `"}`
	require.NoError(t, os.WriteFile(hooksPath, []byte(contents), 0o600))

	_, err := (&CodexAgent{}).InstallHooks(context.Background(), false)
	require.ErrorContains(t, err, "exceeds 1048576 bytes")
}

func TestInstallAndUninstallHooks_RejectRedirectedTargets(t *testing.T) {
	if runtime.GOOS == testWindowsOS {
		t.Skip("symlink creation is not generally available on Windows")
	}
	tempDir := setupTestEnv(t)
	outside := t.TempDir()
	outsideHooks := filepath.Join(outside, HooksFileName)
	require.NoError(t, os.WriteFile(outsideHooks, []byte(`{"keep":true}`), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(tempDir, ".codex")))

	_, err := (&CodexAgent{}).InstallHooks(context.Background(), false)
	require.Error(t, err)
	data, readErr := os.ReadFile(outsideHooks)
	require.NoError(t, readErr)
	require.Equal(t, `{"keep":true}`, string(data))

	require.Error(t, (&CodexAgent{}).UninstallHooks(context.Background()))
	data, readErr = os.ReadFile(outsideHooks)
	require.NoError(t, readErr)
	require.Equal(t, `{"keep":true}`, string(data))
}

func TestInstallAndUninstallHooks_RejectRedirectedHooksFile(t *testing.T) {
	if runtime.GOOS == testWindowsOS {
		t.Skip("symlink creation is not generally available on Windows")
	}
	tempDir := setupTestEnv(t)
	outside := t.TempDir()
	outsideHooks := filepath.Join(outside, HooksFileName)
	require.NoError(t, os.WriteFile(outsideHooks, []byte(`{"keep":true}`), 0o600))
	projectDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.Mkdir(projectDir, 0o750))
	require.NoError(t, os.Symlink(outsideHooks, filepath.Join(projectDir, HooksFileName)))

	_, err := (&CodexAgent{}).InstallHooks(context.Background(), false)
	require.Error(t, err)
	require.Error(t, (&CodexAgent{}).UninstallHooks(context.Background()))
	data, readErr := os.ReadFile(outsideHooks)
	require.NoError(t, readErr)
	require.Equal(t, `{"keep":true}`, string(data))
}

func TestInstallHooks_ReplacesLegacyLocalDevHook(t *testing.T) {
	tempDir := setupTestEnv(t)
	ctx := context.Background()
	ag := &CodexAgent{}

	testutil.AssertLegacyHookReplaced(t,
		filepath.Join(tempDir, ".codex", HooksFileName),
		agentpkg.WrapProductionSilentHookCommandForOS("entire hooks codex stop", agentpkg.UseWindowsProductionHooks(ctx)),
		testutil.LegacyLocalDevCommand("hooks codex stop"),
		func() {
			if _, err := ag.InstallHooks(ctx, false); err != nil {
				t.Fatalf("InstallHooks() error = %v", err)
			}
		})
}

func TestInstallHooks_Force(t *testing.T) {
	setupTestEnv(t)

	ag := &CodexAgent{}

	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	count, err := ag.InstallHooks(context.Background(), true)
	require.NoError(t, err)
	require.Equal(t, len(managedHooks), count)
}

// Codex clamps SessionEnd handlers to SESSION_END_MAX_TIMEOUT_SEC = 3 and
// prints "clamping SessionEnd hook timeout" at every startup when a config asks
// for more, so SessionEnd must be installed at exactly the ceiling while the
// between-turn hooks keep the standard timeout.
func TestInstallHooks_SessionEndUsesCodexTimeoutCeiling(t *testing.T) {
	tempDir := setupTestEnv(t)

	ag := &CodexAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	hooksFile, _ := readHooksFile(t, tempDir)

	require.Equal(t, SessionEndTimeoutSec, entireHookTimeout(t, hooksFile.Hooks.SessionEnd, "SessionEnd"))
	require.Equal(t, defaultHookTimeoutSec, entireHookTimeout(t, hooksFile.Hooks.Stop, "Stop"))
}

// A SessionEnd hook left behind by an older Entire carries the 30s default,
// which makes Codex warn on every startup. Reinstalling must rewrite it rather
// than treat the command match alone as up to date.
func TestInstallHooks_RewritesSessionEndWithStaleTimeout(t *testing.T) {
	tempDir := setupTestEnv(t)

	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	staleCommand := agentpkg.WrapProductionSilentHookCommand("entire hooks codex session-end")
	stale := HooksFile{Hooks: HookEvents{
		SessionEnd: []MatcherGroup{{
			Hooks: []HookEntry{{Type: "command", Command: staleCommand, Timeout: 30}},
		}},
	}}
	staleData, err := json.Marshal(stale)
	require.NoError(t, err)
	hooksPath := filepath.Join(codexDir, HooksFileName)
	require.NoError(t, os.WriteFile(hooksPath, staleData, 0o600))

	ag := &CodexAgent{}
	_, err = ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	hooksFile, _ := readHooksFile(t, tempDir)

	require.Equal(t, SessionEndTimeoutSec, entireHookTimeout(t, hooksFile.Hooks.SessionEnd, "SessionEnd"))
}

// readHooksFile reads and parses .codex/hooks.json under repoRoot, returning
// both the parsed form and the raw bytes (some assertions check the literal
// text, e.g. that no POSIX shell wrapper leaked into a Windows config).
func readHooksFile(t *testing.T, repoRoot string) (HooksFile, []byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, ".codex", HooksFileName))
	require.NoError(t, err)
	var hooksFile HooksFile
	require.NoError(t, json.Unmarshal(data, &hooksFile))
	return hooksFile, data
}

// entireHookTimeout returns the timeout of the single Entire-managed hook in
// groups, failing if there is not exactly one.
func entireHookTimeout(t *testing.T, groups []MatcherGroup, label string) int {
	t.Helper()
	var timeouts []int
	for _, group := range groups {
		for _, hook := range group.Hooks {
			if isEntireHook(hook.Command) {
				timeouts = append(timeouts, hook.Timeout)
			}
		}
	}
	require.Len(t, timeouts, 1, "%s should have exactly one Entire hook", label)
	return timeouts[0]
}

func TestUninstallHooks(t *testing.T) {
	setupTestEnv(t)

	ag := &CodexAgent{}

	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	err = ag.UninstallHooks(context.Background())
	require.NoError(t, err)

	installed, hooksErr := ag.AreHooksInstalled(context.Background())
	require.NoError(t, hooksErr)
	require.False(t, installed)
}

// TestUninstallHooks_UnreadableHooksFileErrors pins the absent-vs-unreadable
// split: an absent hooks.json means nothing to uninstall, but a read error
// must surface instead of reporting success with hooks still on disk. The
// hooks path is created as a directory so os.ReadFile fails with a
// non-ErrNotExist error on every platform.
func TestUninstallHooks_UnreadableHooksFileErrors(t *testing.T) {
	tempDir := setupTestEnv(t)

	require.NoError(t, os.MkdirAll(filepath.Join(tempDir, ".codex", HooksFileName), 0o755))

	require.Error(t, (&CodexAgent{}).UninstallHooks(context.Background()),
		"UninstallHooks() must error for an unreadable hooks file")
}

func TestUninstallHooks_PreservesUserHookContainingEntireSubstring(t *testing.T) {
	tempDir := setupTestEnv(t)

	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	existingConfig := `{
		"hooks": {
			"Stop": [
				{
					"matcher": null,
					"hooks": [
						{"type": "command", "command": "echo \"the entire workflow finished\""}
					]
				}
			]
		}
	}`
	hooksPath := filepath.Join(codexDir, HooksFileName)
	require.NoError(t, os.WriteFile(hooksPath, []byte(existingConfig), 0o600))

	ag := &CodexAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	err = ag.UninstallHooks(context.Background())
	require.NoError(t, err)

	data, readErr := os.ReadFile(hooksPath)
	require.NoError(t, readErr)
	require.Contains(t, string(data), `echo \"the entire workflow finished\"`)
	require.NotContains(t, string(data), "entire hooks codex stop")
}

func TestAreHooksInstalled_NoFile(t *testing.T) {
	setupTestEnv(t)

	ag := &CodexAgent{}
	installed, hooksErr := ag.AreHooksInstalled(context.Background())
	require.NoError(t, hooksErr)
	require.False(t, installed)
}

func TestAreHooksInstalled_WithHooks(t *testing.T) {
	setupTestEnv(t)

	ag := &CodexAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	installed, hooksErr := ag.AreHooksInstalled(context.Background())
	require.NoError(t, hooksErr)
	require.True(t, installed)
}

func TestAreHooksInstalled_PartialHooks(t *testing.T) {
	tempDir := setupTestEnv(t)

	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, HooksFileName), []byte(`{
		"hooks": {
			"Stop": [
				{
					"matcher": null,
					"hooks": [
						{"type": "command", "command": "entire hooks codex stop", "timeout": 30}
					]
				}
			]
		}
	}`), 0o600))

	ag := &CodexAgent{}
	installed, hooksErr := ag.AreHooksInstalled(context.Background())
	require.NoError(t, hooksErr)
	require.False(t, installed)
}

// TestAreHooksInstalled_PreSessionEndInstall — a user who enabled Codex before
// SessionEnd and the subagent hooks joined the install set still counts as
// installed, so Codex keeps
// appearing in `entire status` and the agent pickers instead of vanishing until
// they re-run enable. The gap is drift, and missingEntireHooks reports it.
func TestAreHooksInstalled_PreSessionEndInstall(t *testing.T) {
	tempDir := setupTestEnv(t)

	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, HooksFileName), []byte(`{
		"hooks": {
			"SessionStart": [{"matcher": null, "hooks": [{"type": "command", "command": "entire hooks codex session-start", "timeout": 30}]}],
			"UserPromptSubmit": [{"matcher": null, "hooks": [{"type": "command", "command": "entire hooks codex user-prompt-submit", "timeout": 30}]}],
			"Stop": [{"matcher": null, "hooks": [{"type": "command", "command": "entire hooks codex stop", "timeout": 30}]}],
			"PostToolUse": [{"matcher": null, "hooks": [{"type": "command", "command": "entire hooks codex post-tool-use", "timeout": 30}]}]
		}
	}`), 0o600))

	ag := &CodexAgent{}
	installed, hooksErr := ag.AreHooksInstalled(context.Background())
	require.NoError(t, hooksErr)
	require.True(t, installed)
	require.Equal(t, []string{"session_end", "subagent_start", "subagent_stop"}, missingEntireHooks(tempDir))
}

func TestInstallHooks_PreservesExistingHooksJSON(t *testing.T) {
	tempDir := setupTestEnv(t)

	ag := &CodexAgent{}

	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	existingConfig := `{
		"hooks": {
			"PreToolUse": [
				{
					"matcher": "^Bash$",
					"hooks": [
						{"type": "command", "command": "my-custom-hook"}
					]
				}
			]
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, HooksFileName), []byte(existingConfig), 0o600))

	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(codexDir, HooksFileName))
	require.NoError(t, err)
	require.Contains(t, string(data), "my-custom-hook")
	require.Contains(t, string(data), "entire hooks codex stop")
}

func TestInstallHooks_ErrorsOnMalformedManagedHook(t *testing.T) {
	tempDir := setupTestEnv(t)

	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	existingConfig := `{
		"hooks": {
			"SessionStart": {"not": "an array"},
			"PreToolUse": [
				{
					"matcher": "^Bash$",
					"hooks": [
						{"type": "command", "command": "my-custom-hook"}
					]
				}
			]
		}
	}`
	hooksPath := filepath.Join(codexDir, HooksFileName)
	require.NoError(t, os.WriteFile(hooksPath, []byte(existingConfig), 0o600))

	ag := &CodexAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to parse SessionStart hooks")

	data, readErr := os.ReadFile(hooksPath)
	require.NoError(t, readErr)
	require.JSONEq(t, existingConfig, string(data))
}

func TestUninstallHooks_ErrorsOnMalformedManagedHook(t *testing.T) {
	tempDir := setupTestEnv(t)

	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	existingConfig := `{
		"hooks": {
			"Stop": {"not": "an array"}
		}
	}`
	hooksPath := filepath.Join(codexDir, HooksFileName)
	require.NoError(t, os.WriteFile(hooksPath, []byte(existingConfig), 0o600))

	ag := &CodexAgent{}
	err := ag.UninstallHooks(context.Background())
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to parse Stop hooks")

	data, readErr := os.ReadFile(hooksPath)
	require.NoError(t, readErr)
	require.JSONEq(t, existingConfig, string(data))
}

func TestInstallHooks_DoesNotModifyUserConfig(t *testing.T) {
	setupTestEnv(t)
	codexHome := os.Getenv("CODEX_HOME")

	require.NoError(t, os.MkdirAll(codexHome, 0o750))
	existingConfig := "model = \"gpt-4.1\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(existingConfig), 0o600))

	ag := &CodexAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	configData, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	require.NoError(t, err)
	require.Contains(t, string(configData), "model = \"gpt-4.1\"")
	require.NotContains(t, string(configData), `trust_level = "trusted"`)
}

// TestInstallHooks_LeavesExistingLocalConfigUntouched pins that install
// never reads, rewrites, or deletes a project-local .codex/config.toml —
// whether it's a user's own file or a feature-flag leftover from an older
// entire version. The CLI no longer manages that file at all; leftovers
// under <CODEX_HOME>/agents must be removed manually (entireio/cli#842).
func TestInstallHooks_LeavesExistingLocalConfigUntouched(t *testing.T) {
	contents := map[string]string{
		"old entire leftover": "[features]\nhooks = true\n",
		"user file":           "model = \"gpt-4.1\"\n",
	}
	for name, content := range contents {
		t.Run(name, func(t *testing.T) {
			tempDir := setupTestEnv(t)

			codexDir := filepath.Join(tempDir, ".codex")
			require.NoError(t, os.MkdirAll(codexDir, 0o750))
			configPath := filepath.Join(codexDir, "config.toml")
			require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))

			ag := &CodexAgent{}
			_, err := ag.InstallHooks(context.Background(), false)
			require.NoError(t, err)

			data, err := os.ReadFile(configPath)
			require.NoError(t, err)
			require.Equal(t, content, string(data), "install must not touch an existing .codex/config.toml")
		})
	}
}

// assertHookCommand verifies that one of the hook entries in groups contains the expected command.
func assertHookCommand(t *testing.T, groups []MatcherGroup, expectedCmd, label string) {
	t.Helper()
	for _, g := range groups {
		for _, h := range g.Hooks {
			if h.Command == expectedCmd {
				return
			}
		}
	}
	t.Errorf("%s: expected hook command not found: %s", label, expectedCmd)
}

func withCodexHookEnvironment(t *testing.T, goos string, wrapperWorks bool) {
	t.Helper()
	withCodexHookEnvironmentFunc(t, goos, func(context.Context, string) bool {
		return wrapperWorks
	})
}

func withCodexHookEnvironmentFunc(t *testing.T, goos string, wrapperWorks func(context.Context, string) bool) {
	t.Helper()
	t.Cleanup(agentpkg.SetWindowsHookProbeForTesting(goos, wrapperWorks))
}

// TestInstallHooks_DropsLegacyHookAlongsideCurrent is the regression test for
// syncHookCommand returning early when the current command was already present,
// which left a legacy local-dev hook beside it so both fired.
func TestInstallHooks_DropsLegacyHookAlongsideCurrent(t *testing.T) {
	tempDir := setupTestEnv(t)
	ctx := context.Background()
	ag := &CodexAgent{}

	hooksPath := filepath.Join(tempDir, ".codex", HooksFileName)
	current := agentpkg.WrapProductionSilentHookCommandForOS("entire hooks codex stop", agentpkg.UseWindowsProductionHooks(ctx))
	legacy := testutil.LegacyLocalDevCommand("hooks codex stop")

	testutil.AssertStaleHookDroppedAlongsideCurrent(t, hooksPath, current, legacy,
		func() {
			// Install, then append the legacy hook into the same Stop group.
			if _, err := ag.InstallHooks(ctx, false); err != nil {
				t.Fatalf("seed InstallHooks() error = %v", err)
			}
			raw, err := os.ReadFile(hooksPath)
			require.NoError(t, err)
			var topLevel map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &topLevel))
			var rawHooks map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(topLevel["hooks"], &rawHooks))
			var stop []MatcherGroup
			require.NoError(t, parseHookType(rawHooks, "Stop", &stop))
			require.NotEmpty(t, stop)
			stop[0].Hooks = append(stop[0].Hooks, HookEntry{Type: "command", Command: legacy, Timeout: 30})
			marshalHookType(rawHooks, "Stop", stop)
			// Same marshaller InstallHooks uses: the production command contains
			// `>`, which encoding/json would escape to >.
			hooksJSON, err := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
			require.NoError(t, err)
			topLevel["hooks"] = hooksJSON
			out, err := jsonutil.MarshalIndentWithNewline(topLevel, "", "  ")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(hooksPath, out, 0o600))
		},
		func() {
			if _, err := ag.InstallHooks(ctx, false); err != nil {
				t.Fatalf("InstallHooks() error = %v", err)
			}
		})
}

// TestCommittedDogfoodHooksIsCurrent guards this repo's own committed agent config against drifting from what
// InstallHooks writes. A stale committed config is how the pi extension ended up
// invoking a launcher script that had been deleted.
func TestCommittedDogfoodHooksIsCurrent(t *testing.T) {
	testutil.AssertCommittedDogfoodConfigStable(t, ".codex/hooks.json", func(t *testing.T, dir string) (int, error) {
		t.Helper()
		t.Chdir(dir)
		return (&CodexAgent{}).InstallHooks(context.Background(), false)
	})
}

// readHooksFileForMutation is the read behind InstallHooks, UninstallHooks and
// AreHooksInstalled. .codex/hooks.json is committed to the repository, so its
// size, its type and what it points at all arrive through a pull request.
//
// The symlink case guards this function's own OpenNoFollow: swapping it for a
// plain root.Open makes that subtest fail. It does not distinguish this
// function from the cfg.Read() it replaced, which refused links too.
func TestReadHooksFileForMutation(t *testing.T) {
	newConfig := func(t *testing.T, tempDir string) *agentpkg.HookConfigFile {
		t.Helper()
		cfg, err := agentpkg.OpenHookConfig(tempDir, ".codex/"+HooksFileName)
		require.NoError(t, err)
		return cfg
	}

	t.Run("an absent file is reported absent, not as an error", func(t *testing.T) {
		tempDir := setupTestEnv(t)
		data, exists, err := readHooksFileForMutation(newConfig(t, tempDir))
		require.NoError(t, err)
		require.False(t, exists)
		require.Nil(t, data)
	})

	// The refusal is what this pins, not its ordering. The bound now comes off
	// the stat size before any of the file is read, and the outcome of that is
	// indistinguishable from the post-read length check it replaced, so no
	// assertion here can tell them apart. What would need a huge sparse file to
	// observe is the memory the old shape spent getting to the same answer.
	t.Run("a file over the bound is refused", func(t *testing.T) {
		tempDir := setupTestEnv(t)
		hooksPath := filepath.Join(tempDir, ".codex", HooksFileName)
		require.NoError(t, os.MkdirAll(filepath.Dir(hooksPath), 0o750))
		require.NoError(t, os.WriteFile(hooksPath, []byte(strings.Repeat("x", maxHooksFileBytes+1)), 0o600))

		_, _, err := readHooksFileForMutation(newConfig(t, tempDir))
		require.ErrorContains(t, err, "exceeds 1048576 bytes")
	})

	t.Run("a non-regular file at the hooks path is refused", func(t *testing.T) {
		tempDir := setupTestEnv(t)
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, ".codex", HooksFileName), 0o750))

		_, _, err := readHooksFileForMutation(newConfig(t, tempDir))
		require.Error(t, err)
	})

	t.Run("a symlink that stays inside the worktree is refused", func(t *testing.T) {
		if runtime.GOOS == testWindowsOS {
			t.Skip("symlink creation is not generally available on Windows")
		}
		tempDir := setupTestEnv(t)
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, ".codex"), 0o750))
		victim := filepath.Join(tempDir, "victim.json")
		require.NoError(t, os.WriteFile(victim, []byte(`{"keep":true}`), 0o600))
		// Relative and in-repo, so os.Root confinement permits it. Refusing it
		// is this function's own doing.
		require.NoError(t, os.Symlink(filepath.Join("..", "victim.json"),
			filepath.Join(tempDir, ".codex", HooksFileName)))

		_, _, err := readHooksFileForMutation(newConfig(t, tempDir))
		require.ErrorIs(t, err, osroot.ErrSymlinkedPath)

		data, readErr := os.ReadFile(victim)
		require.NoError(t, readErr)
		require.Equal(t, `{"keep":true}`, string(data), "the link target must not be read as ours")
	})
}

// missingEntireHooks reports the managed Codex events that are not present in
// a repository-local hooks file.
func missingEntireHooks(repoRoot string) []string {
	document, err := readHooksDocument(filepath.Join(repoRoot, ".codex", HooksFileName))
	if err != nil || !document.exists {
		return nil
	}
	var missing []string
	for _, hook := range managedHooks {
		var groups []MatcherGroup
		if err := parseHookType(document.rawHooks, hook.event, &groups); err != nil {
			return nil
		}
		if !hasEntireHook(groups) {
			missing = append(missing, hook.label)
		}
	}
	return missing
}

// A Windows host where the sh probe fails cannot run the sh wrapper at all, so
// the entry also carries Codex's native Windows form: Codex prefers that field
// on Windows, and a host with no sh has nothing else it can run.
func TestInstallHooks_WindowsWithoutSHWritesCommandWindows(t *testing.T) {
	restore := agentpkg.SetWindowsHookProbeForTesting(testWindowsOS, func(context.Context, string) bool {
		return false
	})
	t.Cleanup(restore)
	tempDir := setupTestEnv(t)

	if _, err := (&CodexAgent{}).InstallHooks(context.Background(), false); err != nil {
		t.Fatalf("InstallHooks() error = %v", err)
	}

	hooksFile, _ := readHooksFile(t, tempDir)
	want := agentpkg.WrapProductionSilentHookCommandForOS("entire hooks codex stop", true)
	for _, group := range hooksFile.Hooks.Stop {
		for _, hook := range group.Hooks {
			require.Equal(t, want, hook.Command)
			require.Equal(t, want, hook.CommandWindows)
		}
	}
}

// A second install on that host writes nothing: the entry already has both
// fields, so `entire enable` does not rewrite the file and Codex does not ask
// for approval again.
func TestInstallHooks_WindowsWithoutSHIsIdempotent(t *testing.T) {
	restore := agentpkg.SetWindowsHookProbeForTesting(testWindowsOS, func(context.Context, string) bool {
		return false
	})
	t.Cleanup(restore)
	setupTestEnv(t)

	ag := &CodexAgent{}
	if _, err := ag.InstallHooks(context.Background(), false); err != nil {
		t.Fatalf("InstallHooks() error = %v", err)
	}
	count, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 0, count)
}

// A host that runs the sh wrapper writes one form, and an entry that carries a
// Windows form from another host is rewritten back to it — main's "one form per
// host" still holds wherever the wrapper runs.
func TestInstallHooks_ShHostWritesNoCommandWindows(t *testing.T) {
	restore := agentpkg.SetWindowsHookProbeForTesting(testWindowsOS, func(context.Context, string) bool {
		return true
	})
	t.Cleanup(restore)
	tempDir := setupTestEnv(t)

	if _, err := (&CodexAgent{}).InstallHooks(context.Background(), false); err != nil {
		t.Fatalf("InstallHooks() error = %v", err)
	}
	hooksFile, _ := readHooksFile(t, tempDir)
	for _, group := range hooksFile.Hooks.Stop {
		for _, hook := range group.Hooks {
			require.Empty(t, hook.CommandWindows)
		}
	}
}

// The inspection treats an entry whose Windows field does not match the form
// this host writes as not current, so `entire doctor` offers the fix.
func TestManagedHookIsCurrent_RequiresMatchingCommandWindows(t *testing.T) {
	t.Parallel()
	forms := hookForms{command: "entire hooks codex stop", commandWindows: "entire hooks codex stop"}
	groups := []MatcherGroup{{
		Hooks: []HookEntry{{Type: codexCommandHandlerType, Command: forms.command, Timeout: defaultHookTimeoutSec}},
	}}
	require.False(t, managedHookIsCurrent(groups, forms, defaultHookTimeoutSec))

	groups[0].Hooks[0].CommandWindows = forms.commandWindows
	require.True(t, managedHookIsCurrent(groups, forms, defaultHookTimeoutSec))
}

// An install from before Entire wrote commandWindows gets the field on a
// Windows host with no sh, and the user's own handler after it stays as it
// was, in the same slot: Entire models only the fields it writes, so
// re-encoding the handler would drop async, statusMessage and a "timeout": 0,
// and Codex keys each handler's approval on its slot. A second copy of the
// older handler is dropped rather than upgraded beside the first.
func TestInstallHooks_WindowsWithoutSHUpgradeKeepsUserHandlers(t *testing.T) {
	withCodexHookEnvironmentFunc(t, testWindowsOS, func(context.Context, string) bool {
		return false
	})
	tempDir := setupTestEnv(t)
	stop := agentpkg.WrapProductionSilentHookCommandForOS("entire hooks codex stop", true)
	oldEntire, err := json.Marshal(HookEntry{Type: codexCommandHandlerType, Command: stop, Timeout: defaultHookTimeoutSec})
	require.NoError(t, err)
	// The user added a status message to Entire's own handler.
	oldEntireWithStatus := strings.TrimSuffix(string(oldEntire), "}") + `,"statusMessage":"Saving"}`
	userHook := `{"command": "my-hook", "type": "command", "async": true, "statusMessage": "Checking", "timeout": 0}`
	existing := `{"hooks": {"Stop": [{"matcher": null, "hooks": [` + oldEntireWithStatus + `, ` + userHook + `, ` + string(oldEntire) + `]}]}}`
	codexDir := filepath.Join(tempDir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, HooksFileName), []byte(existing), 0o600))

	_, err = (&CodexAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)

	_, data := readHooksFile(t, tempDir)
	var document struct {
		Hooks map[string][]codexRawMatcherGroup `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &document))
	require.Len(t, document.Hooks["Stop"], 1)
	handlers := document.Hooks["Stop"][0].Hooks
	require.Len(t, handlers, 2)
	var entire map[string]any
	require.NoError(t, json.Unmarshal(handlers[0], &entire))
	require.Equal(t, map[string]any{
		"type": codexCommandHandlerType, "command": stop, "commandWindows": stop,
		"timeout": float64(defaultHookTimeoutSec), "statusMessage": "Saving",
	}, entire)
	require.JSONEq(t, userHook, string(handlers[1]))
}

// Codex also reads commandWindows as command_windows, and rejects a handler
// that has both. An Entire handler that carries its Windows form under the
// alias is current when the alias holds the wanted form, so it is left as it
// was; one whose alias holds another form is rewritten with the canonical
// field alone.
func TestInstallHooks_WindowsWithoutSHReadsTheCommandWindowsAlias(t *testing.T) {
	stop := agentpkg.WrapProductionSilentHookCommandForOS("entire hooks codex stop", true)
	for _, tc := range []struct {
		name  string
		alias string
		want  map[string]any
	}{
		{
			name:  "alias holds the wanted form",
			alias: stop,
			want: map[string]any{
				"type": codexCommandHandlerType, "command": stop, commandWindowsAlias: stop,
				"timeout": float64(defaultHookTimeoutSec),
			},
		},
		{
			name:  "alias holds another form",
			alias: "old-wrapper.cmd",
			want: map[string]any{
				"type": codexCommandHandlerType, "command": stop, "commandWindows": stop,
				"timeout": float64(defaultHookTimeoutSec),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withCodexHookEnvironmentFunc(t, testWindowsOS, func(context.Context, string) bool {
				return false
			})
			tempDir := setupTestEnv(t)
			handler, err := json.Marshal(map[string]any{
				"type": codexCommandHandlerType, "command": stop, commandWindowsAlias: tc.alias,
				"timeout": defaultHookTimeoutSec,
			})
			require.NoError(t, err)
			existing := `{"hooks": {"Stop": [{"matcher": null, "hooks": [` + string(handler) + `]}]}}`
			codexDir := filepath.Join(tempDir, ".codex")
			require.NoError(t, os.MkdirAll(codexDir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(codexDir, HooksFileName), []byte(existing), 0o600))

			_, err = (&CodexAgent{}).InstallHooks(context.Background(), false)
			require.NoError(t, err)

			_, data := readHooksFile(t, tempDir)
			var document struct {
				Hooks map[string][]codexRawMatcherGroup `json:"hooks"`
			}
			require.NoError(t, json.Unmarshal(data, &document))
			require.Len(t, document.Hooks["Stop"], 1)
			handlers := document.Hooks["Stop"][0].Hooks
			require.Len(t, handlers, 1)
			var got map[string]any
			require.NoError(t, json.Unmarshal(handlers[0], &got))
			require.Equal(t, tc.want, got)
		})
	}
}

// A rewrite that would take hooks.json past the size every reader accepts is
// refused, leaving the file as it was rather than replacing a file Entire can
// read with one it cannot.
func TestInstallHooks_RefusesToWriteAnOversizedHooksFile(t *testing.T) {
	withCodexHookEnvironmentFunc(t, testWindowsOS, func(context.Context, string) bool {
		return false
	})
	tempDir := setupTestEnv(t)
	hooksPath := filepath.Join(tempDir, ".codex", HooksFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(hooksPath), 0o750))
	contents := `{"padding":"` + strings.Repeat("x", maxHooksFileBytes-100) + `"}`
	require.NoError(t, os.WriteFile(hooksPath, []byte(contents), 0o600))

	_, err := (&CodexAgent{}).InstallHooks(context.Background(), false)
	require.ErrorContains(t, err, "would exceed 1048576 bytes")
	data, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	require.Equal(t, contents, string(data))
}

// A handler read from hooks.json is written back as read while its modeled
// fields are unchanged. Once Entire changes one of them, the fields it does
// not model are still written beside the modeled ones.
func TestHookEntryMarshalJSON_KeepsUnmodeledFieldsOfAReadHandler(t *testing.T) {
	t.Parallel()
	const handler = `{"type": "command", "command": "my-hook", "async": true, "statusMessage": "Checking", "timeout": 0}`
	var entry HookEntry
	require.NoError(t, json.Unmarshal([]byte(handler), &entry))

	kept, err := json.Marshal(entry)
	require.NoError(t, err)
	require.JSONEq(t, handler, string(kept))

	entry.Timeout = 5
	changed, err := json.Marshal(entry)
	require.NoError(t, err)
	require.JSONEq(t, `{"type": "command", "command": "my-hook", "async": true, "statusMessage": "Checking", "timeout": 5}`, string(changed))

	var timed HookEntry
	require.NoError(t, json.Unmarshal([]byte(`{"type": "command", "command": "my-hook", "statusMessage": "Checking", "timeout": 30}`), &timed))
	timed.Timeout = 0
	cleared, err := json.Marshal(timed)
	require.NoError(t, err)
	require.JSONEq(t, `{"type": "command", "command": "my-hook", "statusMessage": "Checking"}`, string(cleared))
}

// encoding/json reads keys without regard to case, so a key that folds to a
// modeled one is replaced by the modeled field, not written beside it.
func TestHookEntryMarshalJSON_ReplacesAModeledKeyInAnotherCase(t *testing.T) {
	t.Parallel()
	var entry HookEntry
	require.NoError(t, json.Unmarshal([]byte(`{"type": "command", "Command": "my-hook", "statusMessage": "Checking"}`), &entry))
	entry.CommandWindows = "my-hook.cmd"

	changed, err := json.Marshal(entry)
	require.NoError(t, err)
	require.JSONEq(t, `{"type": "command", "command": "my-hook", "commandWindows": "my-hook.cmd", "statusMessage": "Checking"}`, string(changed))
}

// A handler that sets commandWindows only through Codex's command_windows alias
// reads as having that field. Written back unchanged it keeps the alias; once
// Entire changes the field, the canonical key replaces the alias rather than
// joining it, since Codex rejects a handler with both.
func TestHookEntryMarshalJSON_ReplacesTheCommandWindowsAlias(t *testing.T) {
	t.Parallel()
	const handler = `{"type": "command", "command": "my-hook", "command_windows": "my-hook.cmd", "statusMessage": "Checking"}`
	var entry HookEntry
	require.NoError(t, json.Unmarshal([]byte(handler), &entry))
	require.Equal(t, "my-hook.cmd", entry.CommandWindows)

	kept, err := json.Marshal(entry)
	require.NoError(t, err)
	require.JSONEq(t, handler, string(kept))

	entry.CommandWindows = "new-hook.cmd"
	changed, err := json.Marshal(entry)
	require.NoError(t, err)
	require.JSONEq(t, `{"type": "command", "command": "my-hook", "commandWindows": "new-hook.cmd", "statusMessage": "Checking"}`, string(changed))
}

// compactHooksFileNearLimit returns tempDir's installed hooks.json as compact
// JSON with a padding array whose short elements leave the file under
// maxHooksFileBytes by about headroom bytes. Indented, each element takes a line
// of its own, which takes the file well past the limit.
func compactHooksFileNearLimit(t *testing.T, tempDir string, headroom int) string {
	t.Helper()
	installed, err := os.ReadFile(filepath.Join(tempDir, ".codex", HooksFileName))
	require.NoError(t, err)
	var compact bytes.Buffer
	require.NoError(t, json.Compact(&compact, installed))
	padding := strings.TrimSuffix(strings.Repeat(`"x",`, (maxHooksFileBytes-compact.Len()-headroom)/4), ",")
	contents := strings.TrimSuffix(compact.String(), "}") + `,"padding":[` + padding + `]}`
	require.LessOrEqual(t, len(contents), maxHooksFileBytes)
	return contents
}

// Removing Entire's hooks from a compact file just under the limit would take
// it past the limit if indented, so it is written compact instead: the hooks
// are removed and the file stays readable.
func TestUninstallHooks_WritesCompactJSONWhenIndentingWouldPassTheLimit(t *testing.T) {
	tempDir := setupTestEnv(t)
	ag := &CodexAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	hooksPath := filepath.Join(tempDir, ".codex", HooksFileName)
	require.NoError(t, os.WriteFile(hooksPath, []byte(compactHooksFileNearLimit(t, tempDir, 40)), 0o600))

	require.NoError(t, ag.UninstallHooks(context.Background()))

	data, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), maxHooksFileBytes)
	var document struct {
		Padding []string `json:"padding"`
	}
	require.NoError(t, json.Unmarshal(data, &document))
	require.NotEmpty(t, document.Padding)
	installed, err := ag.AreHooksInstalled(context.Background())
	require.NoError(t, err)
	require.False(t, installed)
}

// Installing into a compact file that indenting would take past the limit
// writes it compact too, when Entire's hooks fit that way.
func TestInstallHooks_WritesCompactJSONWhenIndentingWouldPassTheLimit(t *testing.T) {
	tempDir := setupTestEnv(t)
	hooksPath := filepath.Join(tempDir, ".codex", HooksFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(hooksPath), 0o750))
	padding := strings.TrimSuffix(strings.Repeat(`"x",`, (maxHooksFileBytes-64<<10)/4), ",")
	require.NoError(t, os.WriteFile(hooksPath, []byte(`{"padding":[`+padding+`]}`), 0o600))

	ag := &CodexAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	data, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), maxHooksFileBytes)
	installed, err := ag.AreHooksInstalled(context.Background())
	require.NoError(t, err)
	require.True(t, installed)
}
