package strategy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const copyStoreSlug = "org/checkpoints"

// useCheckpointRemote gives repository b a dedicated checkpoint_remote the
// developer chose (settings.local.json), served from a new local bare that
// git reaches through insteadOf, and returns that bare. origin becomes a
// file:// URL so the store's URL is derived from the provider.
func useCheckpointRemote(t *testing.T, b, origin, entry string) string {
	t.Helper()
	testutil.RunGit(t, b, "remote", "set-url", "origin", "file://"+origin)
	store := filepath.Join(t.TempDir(), "store.git")
	out, err := exec.CommandContext(t.Context(), "git", "init", "--bare", "--quiet", store).CombinedOutput()
	require.NoError(t, err, string(out))
	for _, derived := range []string{"https://github.com/" + copyStoreSlug + ".git", "git@github.com:" + copyStoreSlug + ".git"} {
		testutil.RunGit(t, b, "config", "--add", "url.file://"+store+".insteadOf", derived)
	}
	require.NoError(t, os.WriteFile(filepath.Join(b, ".entire", "settings.local.json"),
		[]byte(`{"strategy_options":{"checkpoint_remote":`+entry+`}}`), 0o600))
	return store
}

// A repository whose checkpoints go to a dedicated checkpoint_remote gets
// its copy there, exactly like its checkpoints, and never on the push
// remote.
func TestSessionCopy_GoesToTheCheckpointRemote(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	store := useCheckpointRemote(t, b, remoteDir, `{"provider":"github","repo":"`+copyStoreSlug+`"}`)
	ctx := context.Background()
	linkAt(t, b, copyT0)
	tg := readTargets(t).Targets[0]
	require.Equal(t, copyActive, tg.State)
	assert.Equal(t, "cr:gh/"+copyStoreSlug, tg.Dest)

	logID := writePersonal(t, numberedLines(0, 2), copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	require.NoError(t, settings.SaveSessionCopies(ctx, true, copyT0))
	res, err := DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	require.Empty(t, res.Held)
	assert.Equal(t, 1, res.Pushed)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)
	assert.NotEmpty(t, remoteRef(t, store, ref), "the copy is on the checkpoint remote")
	assert.Empty(t, remoteRef(t, remoteDir, ref), "and not on the push remote")
}

// A checkpoint_remote that cannot be used holds checkpoints locally; the
// repository gets the marker only.
func TestSessionCopy_WithheldCheckpointRemoteIsMarkerOnly(t *testing.T) {
	b, remoteDir, spawned := copyEnv(t, "")
	useCheckpointRemote(t, b, remoteDir, `{"provider":"github","repo":"no-slash"}`)
	linkAt(t, b, copyT0)
	assert.Empty(t, *spawned)
	assert.Equal(t, copySkippedCheckpointRemote, readTargets(t).Targets[0].State)
}

// A checkpoint_remote changed after the link is a new destination: nothing
// is pushed until the session commits there again.
func TestSessionCopy_CheckpointRemoteChangeStopsThePush(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	ctx := context.Background()
	linkAt(t, b, copyT0)
	logID := writePersonal(t, numberedLines(0, 1), copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	store := useCheckpointRemote(t, b, remoteDir, `{"provider":"github","repo":"`+copyStoreSlug+`"}`)
	require.NoError(t, settings.SaveSessionCopies(ctx, true, copyT0))
	res, err := DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	assert.Zero(t, res.Pushed)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)
	assert.Empty(t, remoteRef(t, store, ref))
	assert.Empty(t, remoteRef(t, remoteDir, ref))
	assert.Equal(t, copyDestChanged, readTargets(t).Targets[0].State)
}

// A checkpoint_remote inherited from another owner's project is not used for
// checkpoints, so not for copies either: they follow the push remote.
func TestSessionCopy_InheritedCheckpointRemoteFollowsThePushRemote(t *testing.T) {
	_, _, _ = copyEnv(t, "")
	b := newCopyRepo(t, `, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}}`,
		"git@github.com:someone/widgets.git")
	t.Chdir(b)
	paths.ClearWorktreeRootCache()
	linkAt(t, b, copyT0)
	tg := readTargets(t).Targets[0]
	assert.Equal(t, copyActive, tg.State)
	assert.Equal(t, "repo:gh/someone/widgets", tg.Dest)
}
