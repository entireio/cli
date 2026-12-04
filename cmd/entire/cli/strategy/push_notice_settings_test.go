package strategy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// The push notice is a disclosure to the developer: a committed
// `enabled: true`, which anyone who can push may write, must not silence it
// in a repository the developer never claimed.
func TestResolvePushSettings_CommittedEnabledKeepsGlobalNotice(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir.
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"), []byte(`{"enabled": true}`), 0o600))
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()

	assert.True(t, resolvePushSettings(context.Background(), "origin").globalOnly)
}
