package checkpoint

import (
	"context"
	"testing"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/redact"
)

func remoteSessionWrite(cid id.CheckpointID, rs *RemoteSession) Session {
	return Session{
		CheckpointID:  cid,
		SessionID:     "cloud-session",
		Strategy:      "manual-commit",
		Agent:         agent.AgentTypeClaudeCode,
		Transcript:    redact.AlreadyRedacted([]byte("transcript")),
		AuthorName:    "Claude",
		AuthorEmail:   "noreply@anthropic.com",
		RemoteSession: rs,
	}
}

func rawSessionMetadata(t *testing.T, repo *git.Repository, cid id.CheckpointID) string {
	t.Helper()
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err)
	commit, err := repo.CommitObject(ref.Hash())
	require.NoError(t, err)
	tree, err := commit.Tree()
	require.NoError(t, err)
	file, err := tree.File(cid.Path() + "/0/" + paths.MetadataFileName)
	require.NoError(t, err)
	content, err := file.Contents()
	require.NoError(t, err)
	return content
}

func TestWrite_RemoteSessionRoundTrips(t *testing.T) {
	t.Parallel()
	rs := &RemoteSession{Provider: "claude-code-cloud", SessionID: "cse_01ABCdef234567", OwnerKind: "account"}

	t.Run("git branch", func(t *testing.T) {
		t.Parallel()
		repo := initRepoForCheckpointTest(t)
		cid := id.MustCheckpointID("a1a2a3a4a5a6")
		require.NoError(t, NewGitStore(repo, DefaultV1Refs()).Write(context.Background(), remoteSessionWrite(cid, rs)))

		raw := rawSessionMetadata(t, repo, cid)
		assert.Contains(t, raw, `"remote_session": {`)
		assert.Contains(t, raw, `"provider": "claude-code-cloud"`)
		assert.Contains(t, raw, `"session_id": "cse_01ABCdef234567"`)
		assert.Contains(t, raw, `"owner_kind": "account"`)
		assert.Equal(t, rs, readSessionMetadata(t, repo, cid).RemoteSession)
	})

	t.Run("git refs", func(t *testing.T) {
		t.Parallel()
		store := newRefsStore(t)
		cid := id.MustCheckpointID("b1b2b3b4b5b6")
		require.NoError(t, store.Write(context.Background(), remoteSessionWrite(cid, rs)))

		meta, err := store.ReadSessionMetadata(context.Background(), cid, 0)
		require.NoError(t, err)
		assert.Equal(t, rs, meta.RemoteSession)
	})
}

// TestWrite_NoRemoteSessionLeavesMetadataUnchanged pins that a session with
// no cloud identity writes no remote_session key at all.
func TestWrite_NoRemoteSessionLeavesMetadataUnchanged(t *testing.T) {
	t.Parallel()
	repo := initRepoForCheckpointTest(t)
	cid := id.MustCheckpointID("c1c2c3c4c5c6")
	require.NoError(t, NewGitStore(repo, DefaultV1Refs()).Write(context.Background(), remoteSessionWrite(cid, nil)))

	raw := rawSessionMetadata(t, repo, cid)
	assert.NotContains(t, raw, "remote_session", "metadata without a cloud identity must not carry the key:\n%s", raw)
	assert.Nil(t, readSessionMetadata(t, repo, cid).RemoteSession)
}
