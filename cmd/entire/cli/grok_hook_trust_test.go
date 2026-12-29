package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	_, _, err = g.RemoveUserHooks(t.Context())
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	testutil.WriteFile(t, home, "trusted_folders.toml", "[folders.\""+filepath.ToSlash(root)+"\"]\ntrusted = true\n")
	check("trusted", false)
}
