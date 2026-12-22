package strategy

import (
	"context"
	"testing"

	git "github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// A marker checkpoint for a commit made by a cloud session homed elsewhere
// carries that session's remote_session, like its home checkpoints do, next to
// the commit that wrote it.
func TestWriteCrossRepoMarker_CarriesRemoteSession(t *testing.T) {
	// Not parallel: t.Chdir.
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "x")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	head, err := repo.Head()
	require.NoError(t, err)
	commit, err := repo.CommitObject(head.Hash())
	require.NoError(t, err)

	rs := &checkpoint.RemoteSession{Provider: "claude-code-cloud", SessionID: "cse_01ABCdef234567", OwnerKind: "account"}
	home := &SessionState{SessionID: "home-session", AgentType: agent.AgentTypeClaudeCode, RemoteSession: rs}
	cpID := id.MustCheckpointID("d1d2d3d4d5d6")
	s := NewManualCommitStrategy()
	require.NoError(t, s.writeCrossRepoMarker(context.Background(), repo, cpID, home, commit, dir))

	store, err := s.getPersistentStore(context.Background(), repo)
	require.NoError(t, err)
	summary, err := store.Read(context.Background(), cpID)
	require.NoError(t, err)
	require.NotNil(t, summary)
	require.Equal(t, []string{commit.Hash.String()}, summary.WrittenByCommits)
	meta, err := store.ReadSessionMetadata(context.Background(), cpID, 0)
	require.NoError(t, err)
	require.NotNil(t, meta.CrossRepo)
	require.Equal(t, rs, meta.RemoteSession)
}
