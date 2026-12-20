package strategy

import (
	"context"
	"os"
	"path/filepath"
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
