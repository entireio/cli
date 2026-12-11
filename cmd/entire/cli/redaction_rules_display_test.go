package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// Doctor must not describe repository settings that failed to load as
// built-in rules only. Not parallel: sets the user config env and chdirs.
func TestCheckUserRedaction_ReportsRepoSettingsLoadFailure(t *testing.T) {
	setUserSettings(t, `{"user_redaction":{"all":{"custom_redactions":{"MINE":"minetok_[0-9]{6}"}}}}`)
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"),
		[]byte(`{"redaction":{"custom_redactions":{"REPO":"repotok_[0-9]{6}"}},`), 0o600))
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	settings.ClearOriginKeyCache()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	checkUserRedaction(cmd)

	assert.Contains(t, out.String(), "repo: not listed, repository settings failed to load")
	assert.NotContains(t, out.String(), "built-in rules only")
}

// A symlinked user settings file is skipped like every other user setting;
// status (text and JSON) and doctor must say its user_redaction is not
// applied, without the refusal notice. Not parallel: sets the user config env
// and chdirs.
func TestUserRedaction_SymlinkedUserFileWarns(t *testing.T) {
	setUserSettings(t, `{}`)
	link := filepath.Join(os.Getenv("ENTIRE_CONFIG_DIR"), "settings.json")
	target := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(t, os.WriteFile(target, []byte(`{"user_redaction":{"all":{"custom_redactions":{"MINE":"minetok_[0-9]{6}"}}}}`), 0o600))
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(target, link))
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	settings.ClearOriginKeyCache()

	user := settings.LoadUserRedactionHere(context.Background())
	require.NoError(t, user.Unloaded)

	var text bytes.Buffer
	writeEffectiveRedaction(&text, &settings.EntireSettings{}, user, "  ")
	assert.Contains(t, text.String(), "ignoring user redaction: user_redaction: not checked")
	assert.Contains(t, text.String(), "symbolic link")
	assert.NotContains(t, text.String(), "refuse to run")

	status := effectiveRedaction(&settings.EntireSettings{}, user)
	require.NotNil(t, status)
	assert.Empty(t, status.Unloaded)
	require.Len(t, status.Rejections, 1)
	assert.Contains(t, status.Rejections[0], "symbolic link")

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var doctor bytes.Buffer
	cmd.SetOut(&doctor)
	checkUserRedaction(cmd)
	assert.Contains(t, doctor.String(), "User redaction rules: NOT APPLIED (user settings file is a symlink)")
	assert.Contains(t, doctor.String(), "symbolic link")
}
