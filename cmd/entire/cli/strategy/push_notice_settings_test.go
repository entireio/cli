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

// A committed checkpoint_remote in an unclaimed repository is not withheld:
// the ownership gate decides it as in any repository, and a store owned by
// the repository's own owner is where checkpoints go.
func TestResolvePushSettings_CommittedCheckpointRemoteAppliesUnderGlobalEnable(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir.
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	testutil.AddRemote(t, repo, "origin", "https://github.com/myorg/app.git")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "checkpoints": {"primary": {"type": "git-refs"}}, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "myorg/app-checkpoints"}}}`), 0o600))
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()

	ps := resolvePushSettings(context.Background(), "origin")
	assert.True(t, ps.globalOnly, "the repository must be on only through global enable")
	require.NoError(t, ps.withheld)
	assert.True(t, ps.hasCheckpointURL())
	assert.Equal(t, "https://github.com/myorg/app-checkpoints.git", ps.checkpointURL)
	assert.Equal(t, "myorg/app-checkpoints", ps.checkpointRepo, "the notice names the store, not the URL")
	assert.False(t, skipsCheckpointPush(ps))
}
