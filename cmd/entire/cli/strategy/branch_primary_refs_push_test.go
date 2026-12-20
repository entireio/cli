package strategy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// branchPrimaryQueuedULIDRepo is a git-branch clone with an origin on disk and
// one queued checkpoint ref for a ULID, the shape a git-branch clone is left in
// after attach joins a teammate's git-refs checkpoint (issue 3271): the write
// lands at the checkpoint's own ref and queues it. It returns the clone, the
// bare origin, the ref and its local tip.
func branchPrimaryQueuedULIDRepo(t *testing.T) (dir, bare string, ref plumbing.ReferenceName, tip plumbing.Hash) {
	t.Helper()
	dir = t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	bare = filepath.Join(t.TempDir(), "origin.git")
	testutil.RunGit(t, t.TempDir(), "init", "--bare", bare)
	testutil.RunGit(t, dir, "remote", "add", "origin", bare)

	entireDir := filepath.Join(dir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "checkpoints": {"primary": {"type": "git-branch"}}}`), 0o644))
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")

	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	t.Cleanup(func() { repo.Close() })
	head, err := repo.Head()
	require.NoError(t, err)
	ref = mustRefName(t, id.MustCheckpointID("01M2DCHJCHTR9T9MZTSB7WV76B"))
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(ref, head.Hash())))
	enqueueRefs(t, repo, []plumbing.ReferenceName{ref})
	return dir, bare, ref, head.Hash()
}

// TestPrePush_BranchPrimaryPushesQueuedCheckpointRef: v1 does not carry a
// checkpoint that keeps its own ref under the git-branch primary, so git push
// must flush the queue too, or the ref never leaves the clone.
//
// Not parallel: t.Chdir, t.Setenv.
func TestPrePush_BranchPrimaryPushesQueuedCheckpointRef(t *testing.T) {
	dir, bare, ref, tip := branchPrimaryQueuedULIDRepo(t)

	require.NoError(t, NewManualCommitStrategy().PrePushFromGitHook(context.Background(), "origin"))

	assert.Equal(t, tip.String(), remoteRefHash(t, bare, ref), "the queued ref must reach the remote at its local tip")
	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	defer repo.Close()
	queue, err := checkpoint.PushQueueForRepo(context.Background(), repo)
	require.NoError(t, err)
	remaining, err := queue.Peek()
	require.NoError(t, err)
	assert.Empty(t, remaining, "a delivered ref leaves the queue")
}

// TestPrePush_BranchPrimaryIgnoresStoredManualPolicy: the checkpoint push
// policy does not apply to the git-branch backend, so attach treats nothing as
// held there (CheckpointsHeldForManualPush). A manual policy left over from an
// earlier git-refs primary must not strand the ref either.
//
// Not parallel: t.Chdir, t.Setenv.
func TestPrePush_BranchPrimaryIgnoresStoredManualPolicy(t *testing.T) {
	_, bare, ref, tip := branchPrimaryQueuedULIDRepo(t)
	require.NoError(t, settings.SaveCheckpointPushPolicy(t.Context(), settings.CheckpointPushPolicyManual))

	held, err := CheckpointsHeldForManualPush(context.Background())
	require.NoError(t, err)
	require.False(t, held, "precondition: the git-branch backend holds nothing for manual push")

	require.NoError(t, NewManualCommitStrategy().PrePush(context.Background(), "origin"))

	assert.Equal(t, tip.String(), remoteRefHash(t, bare, ref))
}

// TestPrePush_BranchPrimaryRefsDeliveryCapturesSyncRemote: a push that
// delivers only queued refs still carried checkpoints to the remote the
// branch declares, so it elects that remote as the git-refs path does.
// Without the capture the refs land on fork while reads keep consulting
// origin. v1 delivering in the same push must not capture or announce twice.
//
// Not parallel: t.Chdir, t.Setenv.
func TestPrePush_BranchPrimaryRefsDeliveryCapturesSyncRemote(t *testing.T) {
	const announcement = `Checkpoints now sync to "fork"`

	forkClone := func(t *testing.T) (dir, fork string, ref plumbing.ReferenceName, tip plumbing.Hash) {
		t.Helper()
		testutil.IsolateGitConfigEnv(t)
		dir, _, ref, tip = branchPrimaryQueuedULIDRepo(t)
		fork = filepath.Join(t.TempDir(), "fork.git")
		testutil.RunGit(t, t.TempDir(), "init", "--bare", fork)
		testutil.RunGit(t, dir, "remote", "add", "fork", fork)
		setGitConfig(t, dir, "branch."+currentBranchName(t, dir)+".remote", "fork")
		return dir, fork, ref, tip
	}

	t.Run("refs only, at the empty-remote deferral", func(t *testing.T) {
		_, fork, ref, tip := forkClone(t)
		buf := captureStderrWriter(t)

		require.NoError(t, NewManualCommitStrategy().PrePushFromGitHook(context.Background(), "fork"))

		assert.Equal(t, tip.String(), remoteRefHash(t, fork, ref), "precondition: the queued ref reached fork")
		assert.Equal(t, []string{"fork"}, loadCapturedSyncRemotes(context.Background()),
			"the refs reached fork, so fork is now where checkpoints sync")
		assert.Equal(t, 1, strings.Count(buf.String(), announcement), buf.String())
	})

	t.Run("refs and v1 in one push", func(t *testing.T) {
		dir, fork, ref, tip := forkClone(t)
		testutil.RunGit(t, dir, "push", "fork", "HEAD:refs/heads/"+currentBranchName(t, dir))
		testutil.RunGit(t, dir, "branch", paths.MetadataBranchName, "HEAD")
		buf := captureStderrWriter(t)

		require.NoError(t, NewManualCommitStrategy().PrePushFromGitHook(context.Background(), "fork"))

		assert.Equal(t, tip.String(), remoteRefHash(t, fork, ref))
		assert.Equal(t, tip.String(), remoteRefHash(t, fork, plumbing.NewBranchReferenceName(paths.MetadataBranchName)),
			"precondition: v1 reached fork too")
		assert.Equal(t, []string{"fork"}, loadCapturedSyncRemotes(context.Background()))
		assert.Equal(t, 1, strings.Count(buf.String(), announcement), buf.String())
	})
}
