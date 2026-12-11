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
