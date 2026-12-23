package checkpoint

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// A Claude Code cloud session writes to the branch in a repository whose
// settings pin git-refs. Its hex reads keep the git-refs order, so a hex
// checkpoint migrated into refs stays readable; backfills keep the branch,
// the only backend that session can push.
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

		router := newHexRefsFirstRouter(branch, refs)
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

		router := newHexRefsFirstRouter(branch, refs)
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

		router := newHexRefsFirstRouter(branch, refs)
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

func newHexRefsFirstRouter(branch, refs PersistentStore) PersistentStore {
	return wrapKindRoutingStore(&kindRoutingStore{
		writer: branch, branch: branch, refs: refs, primaryType: BackendTypeGitBranch, hexReadsRefsFirst: true,
	}, nil)
}

// Open turns hexReadsRefsFirst on only for the Claude Code cloud source.
// Not parallel: sets process env and uses t.Chdir so settings resolve to the
// test repo.
func TestOpen_ClaudeCloudReadsHexFromRefsFirst(t *testing.T) {
	dir, repo, _ := newTestRepo(t)
	t.Chdir(dir)
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	writeRawSettings(t, dir, `{"enabled": true, "checkpoints": {"primary": {"type": "`+BackendTypeGitRefs+`"}}}`)
	migrated := id.MustCheckpointID("ffffffffeeee")
	writeRoutingCheckpoint(t, newGitRefsStore(repo), migrated, "hex-migrated-to-refs")
	ctx := context.Background()

	t.Setenv(cloudsession.EnvRemote, "true")
	stores, err := Open(ctx, repo, OpenOptions{})
	require.NoError(t, err)
	assert.False(t, stores.PrimaryIsRefs(), "the cloud session writes to the v1 branch")
	got, err := stores.Persistent.Read(ctx, migrated)
	require.NoError(t, err)
	require.NotNil(t, got, "a hex checkpoint in refs stays readable")

	// A repository whose settings pin git-branch is not the cloud source:
	// hex reads stay on the branch.
	writeRawSettings(t, dir, `{"enabled": true, "checkpoints": {"primary": {"type": "`+BackendTypeGitBranch+`"}}}`)
	stores, err = Open(ctx, repo, OpenOptions{})
	require.NoError(t, err)
	got, err = stores.Persistent.Read(ctx, migrated)
	require.NoError(t, err)
	assert.Nil(t, got)
}
