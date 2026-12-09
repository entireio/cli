package strategy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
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

// A committed checkpoint_remote withheld in an unclaimed repository keeps
// checkpoints local: falling back to the push remote would send transcripts
// to the code repository instead of the private checkpoint one.
func TestResolvePushSettings_WithheldCommittedCheckpointRemoteStaysLocal(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir.
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	testutil.AddRemote(t, repo, "origin", "https://github.com/myorg/app.git")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "myorg/app-checkpoints"}}}`), 0o600))
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()

	ps := resolvePushSettings(context.Background(), "origin")
	require.ErrorIs(t, ps.withheld, remote.ErrCheckpointRemoteUnroutable)
	assert.False(t, ps.hasCheckpointURL())

	stderr := captureHintStderr(t)
	assert.True(t, skipsCheckpointPush(ps), "no checkpoints may go to the push remote")
	assert.Contains(t, stderr.String(), "entire enable")
}
