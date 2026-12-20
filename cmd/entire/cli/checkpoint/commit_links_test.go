package checkpoint

import (
	"context"
	"testing"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/redact"
)

type commitLinksStore interface {
	Write(ctx context.Context, req WriteRequest) error
	Read(ctx context.Context, checkpointID id.CheckpointID) (*CheckpointSummary, error)
	ReadSessionContent(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*SessionContent, error)
}

// CommitLinks adds links to an existing checkpoint's summary, keeping the ones
// it has and its sessions, writes nothing when it already holds them all, and
// never creates a checkpoint. Checked against each git backend.
func TestWrite_CommitLinks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		newStore func(repo *git.Repository) commitLinksStore
		tip      func(t *testing.T, repo *git.Repository, cpID id.CheckpointID) plumbing.Hash
	}{
		{
			name:     "git-branch store",
			newStore: func(repo *git.Repository) commitLinksStore { return NewGitStore(repo, DefaultV1Refs()) },
			tip: func(t *testing.T, repo *git.Repository, _ id.CheckpointID) plumbing.Hash {
				t.Helper()
				ref, err := repo.Reference(DefaultV1Refs().Primary, true)
				require.NoError(t, err)
				return ref.Hash()
			},
		},
		{
			name:     "git-refs store",
			newStore: func(repo *git.Repository) commitLinksStore { return newGitRefsStore(repo) },
			tip: func(t *testing.T, repo *git.Repository, cpID id.CheckpointID) plumbing.Hash {
				t.Helper()
				name, err := RefName(cpID)
				require.NoError(t, err)
				ref, err := repo.Reference(name, true)
				require.NoError(t, err)
				return ref.Hash()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo, _ := setupBranchTestRepo(t)
			store := tt.newStore(repo)
			ctx := context.Background()
			cpID := id.MustCheckpointID("d1d2d3d4d5d6")
			attached := LinkedCommit{SHA: "1111111111111111111111111111111111111111", Repo: "gh/o/r"}
			overlapping := LinkedCommit{SHA: "2222222222222222222222222222222222222222"}

			require.NoError(t, store.Write(ctx, Session{
				CheckpointID:  cpID,
				SessionID:     "session-links",
				Strategy:      "manual-commit",
				Transcript:    redact.AlreadyRedacted([]byte("transcript line\n")),
				LinkedCommits: []LinkedCommit{attached},
				AuthorName:    "Test",
				AuthorEmail:   "test@test.com",
			}))

			require.NoError(t, store.Write(ctx, CommitLinks{CheckpointID: cpID, LinkedCommits: []LinkedCommit{overlapping, attached}}))
			summary, err := store.Read(ctx, cpID)
			require.NoError(t, err)
			require.NotNil(t, summary)
			require.Equal(t, []LinkedCommit{attached, overlapping}, summary.LinkedCommits)
			require.Len(t, summary.Sessions, 1)
			content, err := store.ReadSessionContent(ctx, cpID, 0)
			require.NoError(t, err)
			require.Equal(t, "transcript line\n", string(content.Transcript))

			before := tt.tip(t, repo, cpID)
			require.NoError(t, store.Write(ctx, CommitLinks{CheckpointID: cpID, LinkedCommits: []LinkedCommit{overlapping}}))
			require.Equal(t, before, tt.tip(t, repo, cpID), "a link the checkpoint already holds writes nothing")

			absent := id.MustCheckpointID("e1e2e3e4e5e6")
			require.ErrorIs(t, store.Write(ctx, CommitLinks{CheckpointID: absent, LinkedCommits: []LinkedCommit{overlapping}}), ErrCheckpointNotFound)
			summary, err = store.Read(ctx, absent)
			require.NoError(t, err)
			require.Nil(t, summary, "a commit link never creates a checkpoint")
		})
	}
}
