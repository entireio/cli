package strategy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// The commit whose post-commit writes a checkpoint is recorded in it. An amend
// that keeps the trailer and carries new session work writes the same
// checkpoint again and appends the amended commit, keeping the original: the
// agent's output for both commits is in the session log. Neither commit
// becomes a link.
func TestPostCommit_RecordsCommitsThatWroteTheCheckpoint(t *testing.T) {
	ctx := context.Background()
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	s := NewManualCommitStrategy()
	const sessionID = "written-by-session"
	cpID := id.MustCheckpointID("a1b2c3d4e5f6")

	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)
	commitWithCheckpointTrailer(t, repo, dir, cpID.String())
	first := testutil.GetHeadHash(t, dir)
	require.NoError(t, s.PostCommit(ctx))

	summary := readCommittedSummary(t, repo, cpID)
	assert.Equal(t, []string{first}, summary.WrittenByCommits)
	assert.Empty(t, summary.LinkedCommits, "recording the commit must not link it")
	assert.Empty(t, summary.CommitSHA, "commit_sha stays the import-only anchor")

	// The session's next step adds more.txt, and the amend takes it in. The
	// amend keeps the trailer and stamps nothing.
	metadataDir := paths.EntireMetadataDir + "/" + sessionID
	testutil.WriteFile(t, dir, "more.txt", "agent content for more.txt")
	testutil.WriteFile(t, dir, filepath.Join(metadataDir, paths.TranscriptFileName),
		testTranscriptPromptResponse+`{"type":"human","message":{"content":"add more"}}`+"\n")
	require.NoError(t, s.SaveStep(ctx, StepContext{
		SessionID:     sessionID,
		NewFiles:      []string{"more.txt"},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint 2",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	}))
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseIdle
	state.LastInteractionTime = &now
	require.NoError(t, s.saveSessionState(ctx, state))

	testutil.GitAdd(t, dir, "more.txt")
	testutil.RunGit(t, dir, "commit", "-q", "--amend", "--no-edit")
	amended := testutil.GetHeadHash(t, dir)
	require.NotEqual(t, first, amended)
	require.NoError(t, s.PostCommit(ctx))

	summary = readCommittedSummary(t, repo, cpID)
	require.Contains(t, summary.FilesTouched, "more.txt", "sanity: the amend wrote the checkpoint again")
	assert.Equal(t, []string{first, amended}, summary.WrittenByCommits)
	assert.Empty(t, summary.LinkedCommits)
}

// Condensation that no commit makes (doctor, session end, snapshots all call
// CondenseSession without a commit) records no commit.
func TestCondenseSession_WithoutCommitRecordsNone(t *testing.T) {
	ctx := context.Background()
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	s := NewManualCommitStrategy()
	const sessionID = "no-commit-session"
	cpID := id.MustCheckpointID("b2c3d4e5f6a1")

	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	_, err = s.CondenseSession(ctx, repo, cpID, state, nil)
	require.NoError(t, err)

	assert.Empty(t, readCommittedSummary(t, repo, cpID).WrittenByCommits)
}

// A cross-repository marker is written by its commit's post-commit too, so it
// records that commit like any other checkpoint; the marker's own commit_sha
// stays as it was, and nothing becomes a link.
func TestWriteCrossRepoMarker_RecordsItsCommit(t *testing.T) {
	ctx := context.Background()
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	s := NewManualCommitStrategy()
	cpID := id.MustCheckpointID("c3d4e5f6a1b2")

	testutil.WriteFile(t, dir, "marked.txt", "committed by an agent homed elsewhere")
	testutil.GitAdd(t, dir, "marked.txt")
	testutil.GitCommit(t, dir, "agent commit")
	head, err := repo.Head()
	require.NoError(t, err)
	commit, err := repo.CommitObject(head.Hash())
	require.NoError(t, err)

	home := &crossRepoSource{SessionID: "home-session", HomeWorktree: t.TempDir()}
	require.NoError(t, s.writeCrossRepoMarker(ctx, repo, cpID, home, commit, dir))

	store, err := s.getPersistentStore(ctx, repo)
	require.NoError(t, err)
	summary, err := store.Read(ctx, cpID)
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.Equal(t, []string{commit.Hash.String()}, summary.WrittenByCommits)
	assert.Empty(t, summary.LinkedCommits, "recording the commit must not link it")

	meta, err := store.ReadSessionMetadata(ctx, cpID, 0)
	require.NoError(t, err)
	require.NotNil(t, meta.CrossRepo, "sanity: a marker was written")
	assert.Equal(t, commit.Hash.String(), meta.CrossRepo.CommitSHA, "the marker's own commit_sha is unchanged")
}
