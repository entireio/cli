package strategy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"

	"github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/require"
)

// Tests for the session's checkpoint history (State.CheckpointIDs) and the
// previous checkpoint each checkpoint's metadata records from it.

// sessionMetadataFor reads sessionID's metadata from checkpoint cpID.
func sessionMetadataFor(t *testing.T, repo *git.Repository, cpID id.CheckpointID, sessionID string) *checkpoint.Metadata {
	t.Helper()
	results, err := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs()).ReadSessionsMetadata(context.Background(), cpID)
	require.NoError(t, err)
	for _, r := range results {
		require.NoError(t, r.Err)
		if r.Metadata != nil && r.Metadata.SessionID == sessionID {
			return r.Metadata
		}
	}
	t.Fatalf("checkpoint %s has no session %s", cpID, sessionID)
	return nil
}

// requirePrevious asserts the recorded previous checkpoint: want "" means the
// session's first checkpoint, which is recorded as an empty ID, not omitted.
func requirePrevious(t *testing.T, meta *checkpoint.Metadata, want id.CheckpointID) {
	t.Helper()
	require.NotNil(t, meta.PreviousCheckpointID, "checkpoint %s must record its previous checkpoint", meta.CheckpointID)
	require.Equal(t, want, *meta.PreviousCheckpointID, "previous checkpoint of %s", meta.CheckpointID)
}

func saveStepWithNewFiles(t *testing.T, s *ManualCommitStrategy, dir, sessionID string, files ...string) {
	t.Helper()
	for _, f := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("agent content for "+f), 0o644))
	}
	metadataDir := ".entire/metadata/" + sessionID
	require.NoError(t, os.MkdirAll(filepath.Join(dir, metadataDir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, metadataDir, paths.TranscriptFileName), []byte(testTranscriptPromptResponse), 0o644))
	require.NoError(t, s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		NewFiles:      files,
		MetadataDir:   metadataDir,
		CommitMessage: "step",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	}))
}

// TestCheckpointHistory_SurvivesTurnsAndCarryForward walks one session
// through two commits in one turn (the first leaves a file to carry forward),
// turn end, a new turn start, and a third commit. Every condensation appends;
// nothing that clears TurnCheckpointIDs or LastCheckpointID clears the list;
// each checkpoint records the one before it.
func TestCheckpointHistory_SurvivesTurnsAndCarryForward(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "history-session"
	cp1, cp2, cp3 := id.MustCheckpointID("a1a1a1a1a1a1"), id.MustCheckpointID("b2b2b2b2b2b2"), id.MustCheckpointID("c3c3c3c3c3c3")

	saveStepWithNewFiles(t, s, dir, sessionID, "A.txt", "B.txt")
	setPhase(t, s, sessionID, session.PhaseActive, time.Now())

	// Commit A only: B is carried forward, which clears LastCheckpointID.
	commitFilesWithTrailer(t, repo, dir, cp1.String(), "A.txt")
	require.NoError(t, s.PostCommit(ctx))
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, []string{"B.txt"}, state.FilesTouched, "B must be carried forward")
	require.Empty(t, state.LastCheckpointID, "carry-forward clears LastCheckpointID")
	require.Equal(t, []id.CheckpointID{cp1}, state.CheckpointIDs)
	requirePrevious(t, sessionMetadataFor(t, repo, cp1, sessionID), id.EmptyCheckpointID)

	// Commit B in the same turn.
	commitFilesWithTrailer(t, repo, dir, cp2.String(), "B.txt")
	require.NoError(t, s.PostCommit(ctx))
	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, []string{cp1.String(), cp2.String()}, state.TurnCheckpointIDs)
	require.Equal(t, []id.CheckpointID{cp1, cp2}, state.CheckpointIDs)
	requirePrevious(t, sessionMetadataFor(t, repo, cp2, sessionID), cp1)

	// Turn end finalizes (rewrites) both checkpoints and clears
	// TurnCheckpointIDs.
	state.TranscriptPath = filepath.Join(t.TempDir(), "live.jsonl")
	require.NoError(t, os.WriteFile(state.TranscriptPath, []byte(testTranscriptPromptResponse), 0o644))
	require.NoError(t, s.HandleTurnEnd(ctx, state, time.Time{}))
	require.Empty(t, state.TurnCheckpointIDs, "turn end clears TurnCheckpointIDs")
	require.Equal(t, []id.CheckpointID{cp1, cp2}, state.CheckpointIDs, "turn end must keep the checkpoint list")
	state.Phase = session.PhaseIdle
	require.NoError(t, s.saveSessionState(ctx, state))
	requirePrevious(t, sessionMetadataFor(t, repo, cp1, sessionID), id.EmptyCheckpointID)
	requirePrevious(t, sessionMetadataFor(t, repo, cp2, sessionID), cp1)

	// A new prompt clears LastCheckpointID and TurnCheckpointIDs.
	_, err = s.InitializeSessionForPrompt(ctx, sessionID, agent.AgentTypeClaudeCode, "", "next prompt", "", "", false)
	require.NoError(t, err)
	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.Empty(t, state.LastCheckpointID, "turn start clears LastCheckpointID")
	require.Equal(t, []id.CheckpointID{cp1, cp2}, state.CheckpointIDs, "turn start must keep the checkpoint list")

	// A commit in the new turn follows cp2.
	saveStepWithNewFiles(t, s, dir, sessionID, "C.txt")
	setPhase(t, s, sessionID, session.PhaseActive, time.Now())
	commitFilesWithTrailer(t, repo, dir, cp3.String(), "C.txt")
	require.NoError(t, s.PostCommit(ctx))
	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, []id.CheckpointID{cp1, cp2, cp3}, state.CheckpointIDs)
	requirePrevious(t, sessionMetadataFor(t, repo, cp3, sessionID), cp2)
}

// A state without a base commit (an imported session, or a remnant) is
// replaced when the session starts a turn here; the replacement keeps the
// checkpoints the session already has, so its next one follows them.
func TestCheckpointHistory_TurnStartOnBaseLessStateKeepsTheList(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "2026-12-04-imported-then-resumed"
	imported := []id.CheckpointID{id.MustCheckpointID("0a0a0a0a0a0a"), id.MustCheckpointID("0b0b0b0b0b0b")}
	require.NoError(t, s.saveSessionState(ctx, &SessionState{
		SessionID:     sessionID,
		Kind:          session.KindImported,
		Phase:         session.PhaseEnded,
		AgentType:     agent.AgentTypeClaudeCode,
		StartedAt:     time.Now().Add(-time.Hour),
		CheckpointIDs: imported,
	}))

	_, err := s.InitializeSessionForPrompt(ctx, sessionID, agent.AgentTypeClaudeCode, "", "resumed prompt", "", "", false)
	require.NoError(t, err)
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.NotEmpty(t, state.BaseCommit, "premise: turn start replaced the base-less state")
	require.Equal(t, imported, state.CheckpointIDs)
}

// TestCheckpointHistory_RewriteKeepsPositionAndStoredPrevious condenses into
// a checkpoint the session already holds, after a later one (an amend
// restoring an old trailer, a rewrite, a retry): the ID keeps its first
// position, is not listed twice, and its metadata keeps the previous
// checkpoint it recorded first.
func TestCheckpointHistory_RewriteKeepsPositionAndStoredPrevious(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "history-rewrite"
	cp1, cp2 := id.MustCheckpointID("d4d4d4d4d4d4"), id.MustCheckpointID("e5e5e5e5e5e5")

	saveStepWithNewFiles(t, s, dir, sessionID, "A.txt")
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)

	for _, cp := range []id.CheckpointID{cp1, cp2, cp1, cp2} {
		result, condErr := s.CondenseSession(ctx, repo, cp, state, nil)
		require.NoError(t, condErr)
		require.False(t, result.Skipped)
	}

	require.Equal(t, []id.CheckpointID{cp1, cp2}, state.CheckpointIDs, "a rewritten checkpoint keeps its position and is not repeated")
	requirePrevious(t, sessionMetadataFor(t, repo, cp1, sessionID), id.EmptyCheckpointID)
	requirePrevious(t, sessionMetadataFor(t, repo, cp2, sessionID), cp1)
}

// TestCheckpointHistory_MultiSessionCheckpoint gives every contributing
// session of one checkpoint the ID, each with its own previous checkpoint.
func TestCheckpointHistory_MultiSessionCheckpoint(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const first, second = "history-multi-1", "history-multi-2"
	cp0, cp1 := id.MustCheckpointID("f6f6f6f6f6f6"), id.MustCheckpointID("a7a7a7a7a7a7")

	// The first session has an earlier checkpoint of its own.
	saveStepWithNewFiles(t, s, dir, first, "early.txt")
	commitFilesWithTrailer(t, repo, dir, cp0.String(), "early.txt")
	require.NoError(t, s.PostCommit(ctx))

	// Both sessions then contribute to one commit.
	saveStepWithNewFiles(t, s, dir, first, "one.txt")
	saveStepWithNewFiles(t, s, dir, second, "two.txt")
	commitFilesWithTrailer(t, repo, dir, cp1.String(), "one.txt", "two.txt")
	require.NoError(t, s.PostCommit(ctx))

	firstState, err := s.loadSessionState(ctx, first)
	require.NoError(t, err)
	secondState, err := s.loadSessionState(ctx, second)
	require.NoError(t, err)
	require.Equal(t, []id.CheckpointID{cp0, cp1}, firstState.CheckpointIDs)
	require.Equal(t, []id.CheckpointID{cp1}, secondState.CheckpointIDs)
	requirePrevious(t, sessionMetadataFor(t, repo, cp1, first), cp0)
	requirePrevious(t, sessionMetadataFor(t, repo, cp1, second), id.EmptyCheckpointID)
}
