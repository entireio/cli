package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// newClaudeCloudRefsRepo is a repository whose committed settings pin
// git-refs, in a process that looks like a Claude Code cloud session. It sets
// process env and changes directory, so its tests do not run in parallel.
func newClaudeCloudRefsRepo(t *testing.T) context.Context {
	t.Helper()
	repo := newGlobalOnlyRepo(t, false)
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "checkpoints": {"primary": {"type": "git-refs"}}}`), 0o600))
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	settings.ClearCheckpointBackendCache()
	t.Cleanup(settings.ClearCheckpointBackendCache)
	t.Setenv(cloudsession.EnvRemote, "true")
	return context.Background()
}

func TestCheckpointBackendInEffect_ClaudeCloud(t *testing.T) {
	ctx := newClaudeCloudRefsRepo(t)

	backend, source, ok := checkpointBackendInEffect(ctx)
	require.True(t, ok)
	assert.Equal(t, "git-branch", backend)
	assert.Equal(t, settings.CheckpointsSourceClaudeCloud, source)
	assert.Contains(t, checkpointBackendSourceText(source), "Claude Code cloud session")

	t.Setenv(cloudsession.EnvRemote, "")
	backend, source, ok = checkpointBackendInEffect(ctx)
	require.True(t, ok)
	assert.Equal(t, "git-refs", backend)
	assert.Equal(t, settings.CheckpointsSourceProject, source)
}

// The manual push policy needs git-refs, which a Claude Code cloud session
// does not use for this repository.
func TestCheckCheckpointPushPolicy_ManualRefusedInClaudeCloud(t *testing.T) {
	ctx := newClaudeCloudRefsRepo(t)

	_, err := checkCheckpointPushPolicy(ctx, string(settings.CheckpointPushPolicyManual), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "needs the git-refs checkpoint backend")
}

// A repository with settings of its own writes nothing on enable, in the
// cloud as anywhere else.
func TestEnableCheckpointBackend_ClaudeCloudWritesNothing(t *testing.T) {
	ctx := newClaudeCloudRefsRepo(t)
	assert.Empty(t, enableCheckpointBackend(ctx, "", false))
}

// Under global enable, a repository with no settings file of its own keeps
// the backend already in effect: cloud detection only replaces a settings
// file's block, so it changes nothing here.
func TestEnableCheckpointBackend_GlobalEnableClaudeCloud(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	t.Setenv(cloudsession.EnvRemote, "true")
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	settings.ClearCheckpointBackendCache()
	t.Cleanup(settings.ClearCheckpointBackendCache)

	assert.Equal(t, "git-refs", enableCheckpointBackend(context.Background(), "", false))
}

// The cloud session's git-branch reading is for its own writes only: the
// repository has switched to git-refs, so migrate-checkpoints takes the
// post-switch path and never re-imports v1 over the authoritative refs.
func TestDoctorMigrateCheckpoints_ClaudeCloudTreatsRepoAsSwitched(t *testing.T) {
	ctx := newClaudeCloudRefsRepo(t)
	assert.True(t, repoCheckpointsOnRefs(ctx))

	cmd := newDoctorMigrateCheckpointsCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(ctx)
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "already the primary")
}
