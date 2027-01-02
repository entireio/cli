package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/agent/grok"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// Setup and doctor say when Grok will skip the hooks, and only then.
func TestGrokHookTrustWarning(t *testing.T) {
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	home := filepath.Join(t.TempDir(), "grok")
	t.Setenv("GROK_HOME", home)
	t.Setenv("GROK_FOLDER_TRUST", "")
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	g := &grok.GrokAgent{}

	check := func(when string, want bool) {
		t.Helper()
		var setup, doctor bytes.Buffer
		warnGrokHooksAfterSetup(t.Context(), &setup, g)
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetOut(&doctor)
		checkGrokHookTrust(cmd)
		for name, out := range map[string]string{"setup": setup.String(), "doctor": doctor.String()} {
			if want {
				assert.Contains(t, out, "/hooks-trust", "%s: %s", when, name)
			} else {
				assert.Empty(t, out, "%s: %s", when, name)
			}
		}
	}

	check("no hooks", false)
	_, err := g.InstallHooks(t.Context(), false)
	require.NoError(t, err)
	check("Grok not in use", false)
	require.NoError(t, os.Mkdir(home, 0o755))
	check("not trusted", true)
	_, err = g.EnsureUserHooks(t.Context(), nil)
	require.NoError(t, err)
	check("user-level hooks record instead", false)
	require.NoError(t, os.Mkdir(filepath.Join(home, "agent-host"), 0o755))
	check("Grok 2 skips user-level hooks too", true)
	_, _, err = g.RemoveUserHooks(t.Context())
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	testutil.WriteFile(t, home, "trusted_folders.toml", "[folders.\""+filepath.ToSlash(root)+"\"]\ntrusted = true\n")
	check("trusted", false)
}

// Enable, doctor and status say when Cursor's commands run Grok and nothing
// records it, and only then.
func TestCursorSwitchWarning(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	home, config := filepath.Join(t.TempDir(), "grok"), t.TempDir()
	t.Setenv("GROK_HOME", home)
	t.Setenv("GROK_FOLDER_TRUST", "")
	t.Setenv("CURSOR_CONFIG_DIR", config)
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	c, g := &cursor.CursorAgent{}, &grok.GrokAgent{}

	check := func(when string, want bool) {
		t.Helper()
		var setup, doctor, status, raw bytes.Buffer
		warnCursorSwitchAfterSetup(t.Context(), &setup, c)
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetOut(&doctor)
		checkCursorSwitch(cmd)
		require.NoError(t, runStatus(t.Context(), &status, true, false))
		for name, out := range map[string]string{"setup": setup.String(), "doctor": doctor.String(), "status": status.String()} {
			if want {
				assert.Contains(t, out, "now runs Grok Build", "%s: %s", when, name)
			} else {
				assert.NotContains(t, out, "now runs Grok Build", "%s: %s", when, name)
			}
		}
		if want {
			assert.Contains(t, setup.String(), "entire enable --agent grok", when)
			assert.Contains(t, doctor.String(), "entire enable --agent grok", when)
			assert.Contains(t, status.String(), "entire doctor", when)
		}
		require.NoError(t, runStatusJSON(t.Context(), &raw))
		var parsed map[string]any
		require.NoError(t, json.Unmarshal(raw.Bytes(), &parsed))
		assert.Equal(t, want, parsed["cursor_switched_to_grok"] == true, "%s: json", when)
	}

	_, err := c.InstallHooks(t.Context(), false)
	require.NoError(t, err)
	check("not switched", false)
	testutil.WriteFile(t, config, "grok-switch.json", `{"schema":1,"state":"active"}`)
	check("switched", true)

	var other bytes.Buffer
	warnCursorSwitchAfterSetup(t.Context(), &other, []agent.Agent{g}...)
	assert.Empty(t, other.String(), "enabling another agent")

	testutil.WriteFile(t, ".", ".grok/hooks/entire.json", "{")
	check("unreadable Grok hooks", false)
	require.NoError(t, os.RemoveAll(".grok"))
	require.NoError(t, os.Mkdir(home, 0o755))
	_, err = g.EnsureUserHooks(t.Context(), nil)
	require.NoError(t, err)
	check("user-level Grok hooks", false)
	_, _, err = g.RemoveUserHooks(t.Context())
	require.NoError(t, err)
	check("user-level Grok hooks removed", true)
	_, err = g.InstallHooks(t.Context(), false)
	require.NoError(t, err)
	check("Grok hooks", false)
	require.NoError(t, g.UninstallHooks(t.Context()))
	require.NoError(t, c.UninstallHooks(t.Context()))
	check("no Cursor hooks", false)
}
