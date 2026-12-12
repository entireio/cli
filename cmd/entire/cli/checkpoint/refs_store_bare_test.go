package checkpoint

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// A bare repository (the personal checkpoint store) is its own root and
// common directory, and the git-refs store writes, queues and reads in it.
func TestOpenRefsStoreAt_BareRepository(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir = filepath.Join(dir, "checkpoints.git")
	out, err := exec.CommandContext(t.Context(), "git", "init", "--bare", "--quiet", dir).CombinedOutput()
	require.NoError(t, err, string(out))
	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.Close() })
	// Release the push queue's cached root: an open handle blocks TempDir's
	// cleanup on Windows.
	t.Cleanup(func() { osroot.Forget(dir) })

	root, commonDir, err := repositoryDirs(repo)
	require.NoError(t, err)
	assert.True(t, paths.SameDir(root, dir), "root = %s, want %s", root, dir)
	assert.True(t, paths.SameDir(commonDir, dir), "common dir = %s, want %s", commonDir, dir)

	ctx := context.Background()
	store, ok := OpenRefsStoreAt(repo).(*gitRefsStore)
	require.True(t, ok)
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	refsWrite(t, store, cid, "sess-1", "first")
	// A second write to the same checkpoint goes through the CAS update.
	refsWrite(t, store, cid, "sess-1", "second")

	content, err := store.ReadSessionContent(ctx, cid, 0)
	require.NoError(t, err)
	assert.Equal(t, "second", string(content.Transcript))

	queued, err := NewPushQueue(dir).Peek()
	require.NoError(t, err)
	require.Len(t, queued, 1)
	got, ok := ParseRef(queued[0])
	assert.True(t, ok)
	assert.Equal(t, cid, got)

	_, err = NormalizeShardSpelling(ctx, repo)
	require.NoError(t, err)
}
