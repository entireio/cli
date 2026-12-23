package strategy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	linkCopy(t, b)
	tg := readTargets(t).Targets[0]
	require.Equal(t, copyActive, tg.State)
	assert.Equal(t, "cr:gh/"+copyStoreSlug, tg.Dest)

	logID := writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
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
	linkCopy(t, b)
	assert.Empty(t, *spawned)
	assert.Equal(t, copySkippedCheckpointRemote, readTargets(t).Targets[0].State)
}

// A checkpoint_remote changed after the link is a new destination: nothing
// is pushed until the session commits there again.
func TestSessionCopy_CheckpointRemoteChangeStopsThePush(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	ctx := context.Background()
	linkCopy(t, b)
	logID := writePersonal(t, numberedLines(1), copyT0.Add(time.Minute))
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
	linkCopy(t, b)
	tg := readTargets(t).Targets[0]
	assert.Equal(t, copyActive, tg.State)
	assert.Equal(t, "repo:gh/someone/widgets", tg.Dest)
}

// A push through a remote whose checkpoints go elsewhere than the sync
// remote's holds the copies for a push there, and leaves the target active.
// Here the sync remote is upstream, whose owner refuses acme's
// checkpoint_remote, while a push through origin uses it.
func TestSessionCopy_PushToAnotherCheckpointDestinationHolds(t *testing.T) {
	_, _, _ = copyEnv(t, "")
	b := newCopyRepo(t, `, "strategy_options": {"checkpoint_push_remote": "upstream", "checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}}`,
		"git@github.com:acme/widgets.git")
	t.Chdir(b)
	paths.ClearWorktreeRootCache()
	testutil.RunGit(t, b, "remote", "add", "upstream", "git@github.com:someone/widgets.git")
	ctx := context.Background()
	linkCopy(t, b)
	require.Equal(t, "repo:gh/someone/widgets", readTargets(t).Targets[0].Dest)
	writePersonal(t, numberedLines(1), copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	require.NoError(t, settings.SaveSessionCopies(ctx, true, copyT0))
	res, err := DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	assert.Contains(t, res.Held, "copies wait for a push to upstream")
	assert.Zero(t, res.Pushed)
	assert.Equal(t, copyActive, readTargets(t).Targets[0].State)
}

// With a checkpoint_remote, copies go with a push through any remote, like
// checkpoints; without one, only through the sync remote.
func TestSessionCopyPushHeld_CheckpointRemoteSkipsTheSyncGate(t *testing.T) {
	_, _, _ = copyEnv(t, "")
	b := newCopyRepo(t, `, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}}`,
		"git@github.com:acme/widgets.git")
	t.Chdir(b)
	paths.ClearWorktreeRootCache()
	testutil.RunGit(t, b, "remote", "add", "mirror", "git@github.com:acme/mirror.git")
	ctx := context.Background()
	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()
	assert.Empty(t, sessionCopyPushHeld(ctx, repo, resolvePushSettings(ctx, "mirror")))
	assert.Equal(t, "checkpoints do not sync to this remote",
		sessionCopyPushHeld(ctx, repo, pushSettings{remote: "mirror", primaryIsRefs: true}))
}

// The push target is the remote's first push URL, read in the worktree; a
// remote with no URL is an error, not its name.
func TestSessionCopyPushTarget(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	testutil.RunGit(t, b, "config", "remote.origin.pushurl", "file:///elsewhere/push.git")
	ctx := context.Background()
	got, err := sessionCopyPushTarget(ctx, b, pushSettings{remote: "origin"})
	require.NoError(t, err)
	assert.Equal(t, "file:///elsewhere/push.git", got)
	got, err = sessionCopyPushTarget(ctx, b, pushSettings{remote: "origin", checkpointURL: "https://github.com/org/checkpoints.git"})
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/org/checkpoints.git", got)
	_, err = sessionCopyPushTarget(ctx, b, pushSettings{remote: "missing"})
	require.Error(t, err)

	// Two push URLs, the first neither a URL nor user@host: the checkpoint
	// push already chose it, so it is used as given, never looked up as a
	// remote name.
	first := filepath.Join(t.TempDir(), "first.git")
	testutil.RunGit(t, b, "config", "--unset-all", "remote.origin.pushurl")
	testutil.RunGit(t, b, "config", "--add", "remote.origin.pushurl", first)
	testutil.RunGit(t, b, "config", "--add", "remote.origin.pushurl", "file:///elsewhere/second.git")
	got, err = sessionCopyPushTarget(ctx, b, pushSettings{remote: "origin"})
	require.NoError(t, err)
	assert.Equal(t, first, got)
}

// A checkpoint_remote with no forge repository keys by repository and
// store, never shared with another clone.
func TestSessionCopyDestKey_NonForgeCheckpointRemote(t *testing.T) {
	t.Parallel()
	ps := pushSettings{remote: "origin", checkpointURL: "https://user:secret@git.example.internal/team/store.git"}
	got := sessionCopyDestKey(context.Background(), t.TempDir(), ps, "origin", "/repo/.git")
	assert.True(t, strings.HasPrefix(got, "cr:/repo/.git:"), got)
	assert.NotContains(t, got, "secret")
}

// The skipped-checkpoint_remote warning points to the command that names
// why the store cannot be used.
func TestSkippedSessionCopyMessage_CheckpointRemotePointsToStatus(t *testing.T) {
	t.Parallel()
	msg := skippedSessionCopyMessage(copySkippedCheckpointRemote)
	assert.Contains(t, msg, "entire status")
	assert.NotContains(t, msg, "entire doctor")
}

// A repository whose checkpoint_remote is the forge repository another
// repository pushes to as its sync remote shares that destination: one
// writer, whichever key kind each uses.
func TestLinkSessionCopy_CheckpointRemoteAndSyncRemoteShareADestination(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	useCheckpointRemote(t, b, remoteDir, `{"provider":"github","repo":"`+copyStoreSlug+`"}`)
	linkCopy(t, b)
	other := newCopyRepo(t, "", "git@github.com:"+copyStoreSlug+".git")
	t.Chdir(other)
	paths.ClearWorktreeRootCache()
	linkCopy(t, other)
	f := readTargets(t)
	require.Len(t, f.Targets, 2)
	assert.Equal(t, "cr:gh/"+copyStoreSlug, f.Targets[0].Dest)
	assert.Equal(t, copyActive, f.Targets[0].State)
	assert.Equal(t, "repo:gh/"+copyStoreSlug, f.Targets[1].Dest)
	assert.Equal(t, copySharedDestination, f.Targets[1].State)
}

// The same in the other order: the sync remote linked first, the
// checkpoint_remote second.
func TestLinkSessionCopy_SyncRemoteThenCheckpointRemoteShareADestination(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	other := newCopyRepo(t, "", "git@github.com:"+copyStoreSlug+".git")
	t.Chdir(other)
	paths.ClearWorktreeRootCache()
	linkCopy(t, other)
	t.Chdir(b)
	paths.ClearWorktreeRootCache()
	useCheckpointRemote(t, b, remoteDir, `{"provider":"github","repo":"`+copyStoreSlug+`"}`)
	linkCopy(t, b)
	f := readTargets(t)
	require.Len(t, f.Targets, 2)
	assert.Equal(t, copyActive, f.Targets[0].State)
	assert.Equal(t, "cr:gh/"+copyStoreSlug, f.Targets[1].Dest)
	assert.Equal(t, copySharedDestination, f.Targets[1].State)
}

// A target linked with no remote does not move to a forge repository that
// another repository already writes through its checkpoint_remote.
func TestSessionCopyDestStill_NoMoveOntoACheckpointRemoteWriter(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	ctx := context.Background()
	useCheckpointRemote(t, b, remoteDir, `{"provider":"github","repo":"`+copyStoreSlug+`"}`)
	linkCopy(t, b)
	bare := newCopyRepo(t, "", remoteDir)
	testutil.RunGit(t, bare, "remote", "remove", "origin")
	t.Chdir(bare)
	paths.ClearWorktreeRootCache()
	linkCopy(t, bare)
	f := readTargets(t)
	require.Len(t, f.Targets, 2)
	commonDir := f.Targets[1].CommonDir
	require.Equal(t, "dir:"+commonDir, f.Targets[1].Dest)
	same, err := sessionCopyDestStill(ctx, copyKeySHA(), commonDir, f.Targets[1].Dest, "repo:gh/"+copyStoreSlug)
	require.NoError(t, err)
	assert.False(t, same, "another repository already writes there")
	assert.Equal(t, "dir:"+commonDir, readTargets(t).Targets[1].Dest)
}
