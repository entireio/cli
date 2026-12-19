package strategy

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"

	"github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests in this file use t.Chdir (process-global state), so they cannot use
// t.Parallel().

func TestAgentStamps_RecordAndTake(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	first, second := id.MustCheckpointID("a1b2c3d4e5f6"), id.MustCheckpointID("b2c3d4e5f6a1")

	// Prepare records the agent stamp after the stamp itself.
	require.True(t, recordStampedTrailer(ctx, first))
	recordAgentStamp(ctx, first, "sess-1")
	require.True(t, recordStampedTrailer(ctx, second))
	recordAgentStamp(ctx, second, "sess-2")

	commit := commitOn("", addCheckpointTrailer(addCheckpointTrailer("both\n", first), second))
	stamps := takeStampRecords(ctx, commit).agentStamps
	assert.Equal(t, map[id.CheckpointID]string{first: "sess-1", second: "sess-2"}, stamps)
	stamps = takeStampRecords(ctx, commit).agentStamps
	assert.Empty(t, stamps, "taking consumes the record")
}

// The agent stamp joins the entry prepare wrote for the same trailer, keeping
// the sessions it linked.
func TestAgentStamps_KeepLinkedSessionsOfTheSameTrailer(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	head := testutil.GetHeadHash(t, dir)
	cpID := id.MustCheckpointID("a1b2c3d4e5f6")
	require.True(t, recordStampedTrailer(withLinkedSessions(context.Background(), []string{"sess-1", "sess-2"}), cpID))
	recordAgentStamp(context.Background(), cpID, "sess-1")

	records := takeStampRecords(context.Background(), commitWith(t, dir, "agent", cpID))
	assert.Equal(t, map[id.CheckpointID]stampedSessions{
		cpID: {CheckpointID: cpID, SessionIDs: []string{"sess-1", "sess-2"}, AgentStamp: "sess-1", Head: head},
	}, records.sessions)
	assert.Equal(t, map[id.CheckpointID]string{cpID: "sess-1"}, records.agentStamps)
}

// A later prepare stamping the same reservation keeps the agent stamp an
// earlier one recorded for it, as it did before the stamp records were
// written together.
func TestAgentStamps_KeptWhenTheTrailerIsStampedAgain(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	cpID := id.MustCheckpointID("a1b2c3d4e5f6")
	require.True(t, recordStampedTrailer(context.Background(), cpID))
	recordAgentStamp(context.Background(), cpID, "sess-1")
	require.True(t, recordStampedTrailer(withLinkedSessions(context.Background(), []string{"sess-2"}), cpID))

	records := takeStampRecords(context.Background(), commitWith(t, dir, "again", cpID))
	assert.Equal(t, []string{"sess-2"}, records.sessions[cpID].SessionIDs)
	assert.Equal(t, map[id.CheckpointID]string{cpID: "sess-1"}, records.agentStamps)
}

func TestAgentStamps_UnreadableRecordIsEmpty(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	testutil.WriteFile(t, filepath.Join(dir, ".git"), stampedSessionsFile, "not json")

	assert.Empty(t, takeStampRecords(context.Background(), commitOn("", "")).agentStamps)
}

func TestAgentStampedFor(t *testing.T) {
	t.Parallel()
	cpID := id.MustCheckpointID("a1b2c3d4e5f6")
	ctx := withAgentStamp(context.Background(), cpID, "sess-1")

	assert.True(t, agentStampedFor(ctx, cpID, "sess-1"))
	assert.False(t, agentStampedFor(ctx, cpID, "sess-2"), "another session sharing the checkpoint")
	assert.False(t, agentStampedFor(ctx, id.MustCheckpointID("b2c3d4e5f6a1"), "sess-1"), "another checkpoint")
	assert.False(t, agentStampedFor(context.Background(), cpID, "sess-1"), "no stamp")
}

// A session whose transcript cannot be produced (here: the recorded path does
// not exist) and that recorded no files is written when the agent-commit fast
// path stamped the trailer for it; the commit
// already names its checkpoint.
func TestCondenseSession_AgentStampedSessionWithoutTranscript(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	s := &ManualCommitStrategy{}
	cpID := id.MustCheckpointID("c3d4e5f6a1b2")
	newState := func(sessionID string) *SessionState {
		return &SessionState{
			SessionID:  sessionID,
			AgentType:  agent.AgentTypeOpenCode,
			BaseCommit: getHeadHash(t, repo),
			// IDLE: an ACTIVE OpenCode session would run `opencode export`
			// to prepare the transcript.
			Phase:          session.PhaseIdle,
			TranscriptPath: filepath.Join(t.TempDir(), "missing.json"),
		}
	}
	committed := map[string]struct{}{"test.txt": {}}

	t.Run("stamped for this session", func(t *testing.T) {
		ctx := withAgentStamp(context.Background(), cpID, "stamped")
		result, err := s.CondenseSession(ctx, repo, cpID, newState("stamped"), committed)
		require.NoError(t, err)
		assert.False(t, result.Skipped)
		// Whole-commit credit comes only from PostCommit's rule
		// (condenseOpts.agentCommitFiles), not from the stamp alone.
		assert.Empty(t, result.FilesTouched)
	})
	t.Run("stamped, only Entire metadata committed", func(t *testing.T) {
		// Nothing is left to store after filtering, but the trailer is already
		// in the commit, so the checkpoint is still written.
		ctx := withAgentStamp(context.Background(), cpID, "stamped-meta")
		result, err := s.CondenseSession(ctx, repo, cpID, newState("stamped-meta"), map[string]struct{}{".entire/settings.json": {}})
		require.NoError(t, err)
		assert.False(t, result.Skipped)
	})
	t.Run("stamped for another session", func(t *testing.T) {
		// The other session made the commit; this one has no evidence of
		// work and keeps today's outcome.
		ctx := withAgentStamp(context.Background(), cpID, "stamped")
		_, err := s.CondenseSession(ctx, repo, cpID, newState("bystander"), committed)
		require.ErrorContains(t, err, "live transcript is empty or unreadable")
	})
	t.Run("not stamped", func(t *testing.T) {
		_, err := s.CondenseSession(context.Background(), repo, cpID, newState("unstamped"), committed)
		require.ErrorContains(t, err, "live transcript is empty or unreadable")
	})
}

// A stamped checkpoint written without a transcript stored none of it, so the
// window stays where the last checkpoint left it: the next checkpoint covers
// the transcript this one could not, without re-covering earlier ones.
func TestAdvanceWindowAfterCondense(t *testing.T) {
	t.Parallel()
	cpID := id.MustCheckpointID("d4e5f6a1b2c3")
	stamped := withAgentStamp(context.Background(), cpID, "sess")
	for _, tt := range []struct {
		name      string
		ctx       context.Context
		lines     int
		wantStart int
	}{
		{"stamped, no transcript", stamped, 0, 7},
		{"stamped, transcript", stamped, 12, 12},
		{"not stamped, no transcript", context.Background(), 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := &SessionState{SessionID: "sess", CheckpointTranscriptStart: 7}
			advanceWindowAfterCondense(tt.ctx, state, &CondenseResult{CheckpointID: cpID, TotalTranscriptLines: tt.lines})
			assert.Equal(t, tt.wantStart, state.CheckpointTranscriptStart)
		})
	}
}
