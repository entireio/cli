package zcode_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	agenttestutil "github.com/entireio/cli/cmd/entire/cli/agent/testutil"
	"github.com/entireio/cli/cmd/entire/cli/agent/zcode"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

func TestInstallAndUninstallHooks_PreservesExistingConfig(t *testing.T) {
	// Not parallel: uses t.Chdir and SetWindowsHookProbeForTesting.
	restore := agent.SetWindowsHookProbeForTesting("darwin", nil)
	defer restore()

	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)

	cfgDir := filepath.Join(dir, ".zcode")
	require.NoError(t, os.MkdirAll(cfgDir, 0o750))
	cfgPath := filepath.Join(cfgDir, "config.json")

	seed := `{
  "model": "glm-5.4",
  "mcp": {"enabled": true},
  "hooks": {
    "timeoutMs": 45000,
    "events": {
      "PermissionRequest": [
        {"hooks": [{"type": "process", "command": "node", "args": ["guard.mjs"]}]}
      ],
      "Stop": [
        {"hooks": [
          {"type": "command", "command": "echo custom-stop"},
          {"type": "command", "command": ` + strconv.Quote(agenttestutil.LegacyLocalDevCommand("hooks zcode stop")) + `}
        ]}
      ]
    }
  }
}`
	require.NoError(t, os.WriteFile(cfgPath, []byte(seed), 0o600))

	ag := &zcode.ZCodeAgent{}
	count, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 5, count)

	installed, err := ag.AreHooksInstalled(context.Background())
	require.NoError(t, err)
	require.True(t, installed)
	require.Equal(t, agent.HooksCurrent, ag.CheckHookConfig(context.Background()))

	// Idempotent second install returns 0.
	countAgain, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 0, countAgain)

	// Verify foreign top-level keys, foreign event keys, and foreign Stop hook survived,
	// while the legacy local-dev Entire hook was pruned.
	rawBytes, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.NotContains(t, string(rawBytes), "scripts/entire-dev")
	require.Contains(t, string(rawBytes), "echo custom-stop")
	require.Contains(t, string(rawBytes), "PermissionRequest")
	require.Contains(t, string(rawBytes), `"model": "glm-5.4"`)
	require.Contains(t, string(rawBytes), `"timeoutMs": 45000`)

	// Switch simulated host to Windows -> CheckHookConfig must detect HooksForOtherHost.
	restoreWin := agent.SetWindowsHookProbeForTesting("windows", nil)
	require.Equal(t, agent.HooksForOtherHost, ag.CheckHookConfig(context.Background()))
	restoreWin()

	// UninstallHooks removes only Entire's hooks, leaves no empty HookMatcher, and keeps foreign hooks.
	require.NoError(t, ag.UninstallHooks(context.Background()))

	installedAfter, err := ag.AreHooksInstalled(context.Background())
	require.NoError(t, err)
	require.False(t, installedAfter)
	require.Equal(t, agent.HooksAbsent, ag.CheckHookConfig(context.Background()))

	afterBytes, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(afterBytes, &parsed))
	require.Equal(t, "glm-5.4", parsed["model"])
	require.Contains(t, string(afterBytes), "echo custom-stop")
	require.Contains(t, string(afterBytes), "PermissionRequest")
	require.NotContains(t, string(afterBytes), "entire hooks zcode")
}

func TestInstallHooks_RespectsExplicitDisableUnlessForced(t *testing.T) {
	restore := agent.SetWindowsHookProbeForTesting("linux", nil)
	defer restore()

	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)

	ag := &zcode.ZCodeAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	cfgPath := filepath.Join(dir, ".zcode", "config.json")
	data, err := os.ReadFile(cfgPath)
	require.NoError(t, err)

	var root map[string]map[string]any
	require.NoError(t, json.Unmarshal(data, &root))
	root["hooks"]["enabled"] = false
	updated, err := json.MarshalIndent(root, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, updated, 0o600))

	disabled, err := ag.HooksDisabled(context.Background())
	require.NoError(t, err)
	require.True(t, disabled)

	// Plain install leaves user opt-out untouched.
	n, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 0, n)
	disabled, err = ag.HooksDisabled(context.Background())
	require.NoError(t, err)
	require.True(t, disabled)

	// --force re-enables hooks.
	n, err = ag.InstallHooks(context.Background(), true)
	require.NoError(t, err)
	require.Equal(t, 5, n)
	disabled, err = ag.HooksDisabled(context.Background())
	require.NoError(t, err)
	require.False(t, disabled)
}

func TestInstallHooks_RefusesSymlinkedConfigDir(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)

	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, ".zcode")))

	ag := &zcode.ZCodeAgent{}
	_, err := ag.InstallHooks(context.Background(), false)
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(outside, "config.json"))
	require.True(t, os.IsNotExist(statErr), "must not write through symlinked .zcode directory")
}
