package checkpoint

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
)

// A Claude Code cloud session writes to the branch in a repository whose
// settings pin git-refs. Its hex reads keep the git-refs order, so a hex
// checkpoint migrated into refs stays readable; backfills keep the branch.
func TestKindRoutingStore_HexReadsRefsFirstUnderBranchPrimary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("a hex checkpoint only in refs resolves", func(t *testing.T) {
		t.Parallel()
		_, repo, _ := newTestRepo(t)
		branch := NewGitStore(repo, DefaultV1Refs())
		refs := newGitRefsStore(repo)
		migrated := id.MustCheckpointID("ffffffffeeee")
		writeRoutingCheckpoint(t, refs, migrated, "hex-migrated-to-refs")

		plain := newKindRoutingStore(branch, branch, refs, BackendTypeGitBranch, nil)
		got, err := plain.Read(ctx, migrated)
		require.NoError(t, err)
		require.Nil(t, got, "without the flag a git-branch primary reads hex from the branch only")

		router := newKindRoutingStore(branch, branch, refs, BackendTypeGitBranch, nil)
		markHexReadsRefsFirst(router)
		got, err = router.Read(ctx, migrated)
		require.NoError(t, err)
		require.NotNil(t, got)
	})

	t.Run("a hex checkpoint only on the branch resolves", func(t *testing.T) {
		t.Parallel()
		_, repo, _ := newTestRepo(t)
		branch := NewGitStore(repo, DefaultV1Refs())
		refs := newGitRefsStore(repo)
		hexID := id.MustCheckpointID("a1b2c3d4e5f6")
		writeRoutingCheckpoint(t, branch, hexID, "hex-on-branch")

		router := newKindRoutingStore(branch, branch, refs, BackendTypeGitBranch, nil)
		markHexReadsRefsFirst(router)
		got, err := router.Read(ctx, hexID)
		require.NoError(t, err)
		require.NotNil(t, got)
	})

	t.Run("a backfill still lands on the branch", func(t *testing.T) {
		t.Parallel()
		_, repo, _ := newTestRepo(t)
		branch := NewGitStore(repo, DefaultV1Refs())
		refs := newGitRefsStore(repo)
		hexID := id.MustCheckpointID("a1b2c3d4e5f6")
		writeRoutingCheckpoint(t, branch, hexID, "hex-on-branch")
		writeRoutingCheckpoint(t, refs, hexID, "hex-migrated-to-refs")

		router := newKindRoutingStore(branch, branch, refs, BackendTypeGitBranch, nil)
		markHexReadsRefsFirst(router)
		require.NoError(t, router.Write(ctx, SessionSummary{
			CheckpointID: hexID,
			Summary:      &Summary{Intent: "lands on the branch"},
		}))

		branchMeta, err := branch.ReadSessionMetadata(ctx, hexID, 0)
		require.NoError(t, err)
		require.NotNil(t, branchMeta.Summary, "only the branch is pushed from this process")
		refsMeta, err := refs.ReadSessionMetadata(ctx, hexID, 0)
		require.NoError(t, err)
		assert.Nil(t, refsMeta.Summary)
	})
}
