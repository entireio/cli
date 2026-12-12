package strategy

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testNewActiveSessionID = "new-active-session"

// TestPostCommit_ActiveSession_CondensesImmediately verifies that PostCommit on
// an ACTIVE session condenses immediately and stays ACTIVE.
// With the 1:1 checkpoint model, each commit gets its own checkpoint right away.
func TestPostCommit_ActiveSession_CondensesImmediately(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-active"

	// Initialize session and save a checkpoint so there is a recorded turn-end step
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ACTIVE (simulating agent mid-turn)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Create a commit WITH the Entire-Checkpoint trailer on the main branch
	commitWithCheckpointTrailer(t, repo, dir, "a1b2c3d4e5f6")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify phase stays ACTIVE (immediate condensation, no deferred phase)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, session.PhaseActive, state.Phase,
		"ACTIVE session should stay ACTIVE after immediate condensation on GitCommit")

	// Verify condensation happened: the entire/checkpoints/v1 branch should exist
	sessionsRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err, "entire/checkpoints/v1 branch should exist after immediate condensation")
	assert.NotNil(t, sessionsRef)

	// Verify StepCount was reset to 0 by condensation
	assert.Equal(t, 0, state.StepCount,
		"StepCount should be reset after immediate condensation")
}

// TestPostCommit_ReviewSession_PinnedToSingleCheckpoint verifies that a
// read-only review session is marked terminal once it has been condensed into a
// checkpoint, so PostCommit stops re-attaching it to every later commit in the
// worktree. This is the regression guard for the bug where a single `entire
// review` session leaked into many unrelated checkpoints' session lists (its
// prompt then rendering once per checkpoint on the session page). Contrast with
// TestPostCommit_ActiveSession_CondensesImmediately, where a normal ACTIVE
// session is expected to stay ACTIVE.
func TestPostCommit_ReviewSession_PinnedToSingleCheckpoint(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-review"

	// Give the review session a real turn-end step so its first PostCommit
	// actually condenses (handler.condensed == true).
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Tag it as an in-flight agent-review session.
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseActive
	state.Kind = session.KindAgentReview
	state.LastInteractionTime = &now
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// First commit: the review is condensed into this one checkpoint, then pinned.
	commitWithCheckpointTrailer(t, repo, dir, "a1b2c3d4e5f6")
	require.NoError(t, s.PostCommit(context.Background()))

	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, session.PhaseEnded, state.Phase,
		"review session should be marked ENDED after its single condensation")
	assert.True(t, state.FullyCondensed,
		"review session should be FullyCondensed so PostCommit skips it on later commits")
	require.NotNil(t, state.EndedAt, "review session should have EndedAt stamped")
	firstCheckpoint := state.LastCheckpointID

	// Second commit (with a genuinely new file so it isn't an empty commit): the
	// pinned review session must NOT be re-condensed, i.e. it must not be
	// attached to a second checkpoint.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "second.txt"), []byte("unrelated change"), 0o644))
	commitFilesWithTrailer(t, repo, dir, "b2c3d4e5f6a1", "second.txt")
	require.NoError(t, s.PostCommit(context.Background()))

	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, session.PhaseEnded, state.Phase, "review session should stay terminal")
	assert.True(t, state.FullyCondensed, "review session should stay FullyCondensed")
	assert.Equal(t, firstCheckpoint, state.LastCheckpointID,
		"review session must not be condensed into a second checkpoint")
}

// TestPostCommit_IdleSession_Condenses verifies that PostCommit on an IDLE
// session condenses session data.
func TestPostCommit_IdleSession_Condenses(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-idle"

	// Initialize session and save a checkpoint so there is a recorded turn-end step
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to IDLE (agent turn finished, waiting for user)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	state.LastInteractionTime = nil
	state.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Create a commit WITH the Entire-Checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "b2c3d4e5f6a1")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify condensation happened: the entire/checkpoints/v1 branch should exist
	sessionsRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err, "entire/checkpoints/v1 branch should exist after condensation")
	assert.NotNil(t, sessionsRef)
}

// TestPostCommit_RebaseDuringActive_SkipsTransition verifies that PostCommit
// is a no-op during rebase operations, leaving the session phase unchanged.
func TestPostCommit_RebaseDuringActive_SkipsTransition(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-rebase"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ACTIVE
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(context.Background(), state))

	originalStepCount := state.StepCount

	// Simulate rebase in progress by creating .git/rebase-merge/ directory
	gitDir := filepath.Join(dir, ".git")
	rebaseMergeDir := filepath.Join(gitDir, "rebase-merge")
	require.NoError(t, os.MkdirAll(rebaseMergeDir, 0o755))
	defer os.RemoveAll(rebaseMergeDir)

	// Create a commit WITH the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "c3d4e5f6a1b2")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify phase stayed ACTIVE (no transition during rebase)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, session.PhaseActive, state.Phase,
		"session should stay ACTIVE during rebase (no transition)")

	// Verify StepCount was NOT reset (no condensation happened)
	assert.Equal(t, originalStepCount, state.StepCount,
		"StepCount should be unchanged - no condensation during rebase")

	// Verify NO condensation happened (entire/checkpoints/v1 branch should not exist)
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.Error(t, err,
		"entire/checkpoints/v1 branch should NOT exist - no condensation during rebase")
}

// TestPostCommit_ReadOnlyActiveSessionNotCondensed verifies that an ACTIVE session
// with no tracked files is NOT condensed when another session claims the committed
// files. This prevents read-only sessions (e.g., codex exec from summarize) from
// being condensed into checkpoints they didn't contribute to.
func TestPostCommit_ReadOnlyActiveSessionNotCondensed(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	idleSessionID := "test-postcommit-idle-multi"
	activeSessionID := "test-postcommit-active-multi"

	// Initialize the idle session with a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, idleSessionID)

	// Get worktree path and base commit from the idle session
	idleState, err := s.loadSessionState(context.Background(), idleSessionID)
	require.NoError(t, err)
	worktreePath := idleState.WorktreePath
	baseCommit := idleState.BaseCommit
	worktreeID := idleState.WorktreeID

	// Set idle session to IDLE phase
	idleState.Phase = session.PhaseIdle
	idleState.LastInteractionTime = nil
	idleState.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), idleState))

	// Create a second session with the SAME base commit and worktree (concurrent session).
	// This session is ACTIVE but has NO checkpoints (StepCount=0)
	// and NO files touched. With multiple sessions present, the read-only gate prevents
	// this session from being condensed — it never modified files, so there's nothing
	// meaningful to attach to the checkpoint.
	now := time.Now()
	activeState := &SessionState{
		SessionID:           activeSessionID,
		BaseCommit:          baseCommit,
		WorktreePath:        worktreePath,
		WorktreeID:          worktreeID,
		StartedAt:           now,
		Phase:               session.PhaseActive,
		LastInteractionTime: &now,
		StepCount:           0,
	}
	require.NoError(t, s.saveSessionState(context.Background(), activeState))

	// Create a commit WITH the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "d4e5f6a1b2c3")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify the ACTIVE session stays ACTIVE (immediate condensation model)
	activeState, err = s.loadSessionState(context.Background(), activeSessionID)
	require.NoError(t, err)
	assert.Equal(t, session.PhaseActive, activeState.Phase,
		"ACTIVE session should stay ACTIVE after GitCommit")

	// Only the IDLE session should be condensed (entire/checkpoints/v1 branch should exist)
	idleState, err = s.loadSessionState(context.Background(), idleSessionID)
	require.NoError(t, err)
	sessionsRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err, "entire/checkpoints/v1 branch should exist after condensation")
	require.NotNil(t, sessionsRef)

	// Verify IDLE session's StepCount was reset by condensation
	assert.Equal(t, 0, idleState.StepCount,
		"IDLE session StepCount should be reset after condensation")
}

// TestPostCommit_CondensationFailure_PreservesState verifies that when
// condensation fails (corrupted metadata branch), BaseCommit is NOT updated.
func TestPostCommit_CondensationFailure_PreservesState(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-condense-fail-idle"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to IDLE
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	state.LastInteractionTime = nil
	state.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Record original BaseCommit and StepCount before corruption
	originalBaseCommit := state.BaseCommit
	originalStepCount := state.StepCount

	// Corrupt the metadata branch so the checkpoint write fails
	corruptTip := corruptMetadataBranch(t, repo)

	// Create a commit with the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "e5f6a1b2c3d4")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err, "PostCommit should not return error even when condensation fails")

	// Verify BaseCommit was NOT updated (condensation failed)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, originalBaseCommit, state.BaseCommit,
		"BaseCommit should NOT be updated when condensation fails")
	assert.Equal(t, originalStepCount, state.StepCount,
		"StepCount should NOT be reset when condensation fails")

	// Verify entire/checkpoints/v1 branch does NOT exist (condensation failed)
	metadataRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err)
	require.Equal(t, corruptTip, metadataRef.Hash(),
		"entire/checkpoints/v1 must be untouched when condensation fails")

	// Phase transition still applies even when condensation fails
	assert.Equal(t, session.PhaseIdle, state.Phase,
		"phase should remain IDLE when condensation fails")
}

// TestPostCommit_IdleSession_NoNewContent_PreservesBaseCommit verifies that when
// an IDLE session has no new transcript content since last condensation,
// PostCommit skips condensation and does NOT update BaseCommit.
//
// This prevents the bug where old IDLE sessions would have their BaseCommit
// incorrectly updated, causing them to be condensed on future commits.
func TestPostCommit_IdleSession_NoNewContent_PreservesBaseCommit(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-idle-no-content"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to IDLE with CheckpointTranscriptStart matching transcript length (2 lines)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	state.LastInteractionTime = nil
	state.CheckpointTranscriptStart = 2                                           // Transcript has exactly 2 lines
	state.CheckpointTranscriptSize = mustStoredTranscriptSize(t, state.SessionID) // Match the stored turn-end transcript
	require.NoError(t, s.saveSessionState(context.Background(), state))

	originalBaseCommit := state.BaseCommit
	originalStepCount := state.StepCount

	// Create a commit with the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "f6a1b2c3d4e5")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify BaseCommit was NOT updated (IDLE sessions don't get BaseCommit updated)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, originalBaseCommit, state.BaseCommit,
		"BaseCommit should NOT be updated for IDLE session with no new content")

	// entire/checkpoints/v1 branch should NOT exist (no condensation)
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.Error(t, err,
		"entire/checkpoints/v1 branch should NOT exist when no condensation happened")

	// StepCount should be unchanged
	assert.Equal(t, originalStepCount, state.StepCount,
		"StepCount should be unchanged when no condensation happened")
}

// TestPostCommit_LegacySession_NoTranscriptSize_Condenses verifies that a session
// created by an older CLI (has CheckpointTranscriptStart but no CheckpointTranscriptSize)
// conservatively condenses rather than silently skipping. After condensation,
// CheckpointTranscriptSize is populated so future commits use the fast path.
func TestPostCommit_LegacySession_NoTranscriptSize_Condenses(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-legacy-no-size"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Simulate a legacy session: has line count but no byte size (old CLI version).
	// The transcript has 2 lines and hasn't changed, but without CheckpointTranscriptSize
	// the new code can't verify that — it should conservatively condense.
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	state.LastInteractionTime = nil
	state.CheckpointTranscriptStart = 2 // Set by old CLI after condensation
	state.CheckpointTranscriptSize = 0  // Not set by old CLI (field didn't exist)
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Create a commit with the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "a1b2c3d4e5f6")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Legacy session should have been condensed (conservative assumption)
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err,
		"entire/checkpoints/v1 should exist — legacy session should condense conservatively")

	// After condensation, CheckpointTranscriptSize should now be populated
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Positive(t, state.CheckpointTranscriptSize,
		"CheckpointTranscriptSize should be populated after condensation (self-healing)")
}

// TestPostCommit_BaselineLargerThanStoredTranscript_Condenses verifies that a
// baseline recorded before the agent's sanitizer started removing more (so it
// is larger than the stored transcript can currently be) does not hide the
// session's new content. After condensation the baseline is back in the stored
// transcript's coordinate.
func TestPostCommit_BaselineLargerThanStoredTranscript_Condenses(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-baseline-above-stored"

	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	storedSize := mustStoredTranscriptSize(t, state.SessionID)
	state.Phase = session.PhaseIdle
	state.LastInteractionTime = nil
	state.CheckpointTranscriptStart = 1
	state.CheckpointTranscriptSize = storedSize + 1000
	require.NoError(t, s.saveSessionState(context.Background(), state))

	commitWithCheckpointTrailer(t, repo, dir, "b2c3d4e5f6a1")

	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err,
		"entire/checkpoints/v1 should exist: a baseline above the stored size cannot prove there is no new content")

	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, storedSize, state.CheckpointTranscriptSize,
		"CheckpointTranscriptSize should be re-based onto the stored transcript's size")
}

// TestPostCommit_EndedSession_FilesTouched_Condenses verifies that an ENDED
// session with files touched and new content condenses on commit.
func TestPostCommit_EndedSession_FilesTouched_Condenses(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-ended-condenses"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ENDED with files touched
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Create a commit with the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "a1b2c3d4e5f7")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify entire/checkpoints/v1 branch exists (condensation happened)
	sessionsRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err, "entire/checkpoints/v1 branch should exist after condensation")
	assert.NotNil(t, sessionsRef)

	// Verify StepCount was reset by condensation
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, 0, state.StepCount,
		"StepCount should be reset after condensation")

	// Phase stays ENDED
	assert.Equal(t, session.PhaseEnded, state.Phase,
		"ENDED session should stay ENDED after condensation")
}

// TestPostCommit_EndedSession_FilesTouched_NoNewContent verifies that an ENDED
// session with files touched but no new transcript content skips condensation
// and does NOT update BaseCommit.
//
// This prevents the bug where old ENDED sessions would have their BaseCommit
// incorrectly updated, causing them to be condensed on future commits.
func TestPostCommit_EndedSession_FilesTouched_NoNewContent(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-ended-no-content"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ENDED with files touched but no new content
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = []string{"test.txt"}
	state.CheckpointTranscriptStart = 2                                           // Transcript has exactly 2 lines
	state.CheckpointTranscriptSize = mustStoredTranscriptSize(t, state.SessionID) // Match the stored turn-end transcript
	require.NoError(t, s.saveSessionState(context.Background(), state))

	originalBaseCommit := state.BaseCommit
	originalStepCount := state.StepCount

	// Create a commit with the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "b2c3d4e5f6a2")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify entire/checkpoints/v1 branch does NOT exist (no condensation)
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.Error(t, err,
		"entire/checkpoints/v1 branch should NOT exist when no new content")

	// BaseCommit should NOT be updated (ENDED sessions don't get BaseCommit updated)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, originalBaseCommit, state.BaseCommit,
		"BaseCommit should NOT be updated for ENDED session with no new content")

	// StepCount unchanged
	assert.Equal(t, originalStepCount, state.StepCount,
		"StepCount should be unchanged when no condensation happened")
}

// TestPostCommit_EndedSession_NoFilesTouched_Discards verifies that an ENDED
// session with no files touched takes the discard path and does NOT update BaseCommit.
//
// This prevents the bug where old ENDED sessions would have their BaseCommit
// incorrectly updated, causing them to be condensed on future commits.
func TestPostCommit_EndedSession_NoFilesTouched_Discards(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-ended-discard"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ENDED with no files touched
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = nil // No files touched
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Record original BaseCommit and StepCount
	originalBaseCommit := state.BaseCommit
	originalStepCount := state.StepCount

	// Create a commit with the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "c3d4e5f6a1b3")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify entire/checkpoints/v1 branch does NOT exist (no condensation for discard path)
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.Error(t, err,
		"entire/checkpoints/v1 branch should NOT exist for discard path")

	// BaseCommit should NOT be updated (ENDED sessions don't get BaseCommit updated)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, originalBaseCommit, state.BaseCommit,
		"BaseCommit should NOT be updated for ENDED session on discard path")

	// StepCount unchanged
	assert.Equal(t, originalStepCount, state.StepCount,
		"StepCount should be unchanged on discard path")

	// Phase stays ENDED
	assert.Equal(t, session.PhaseEnded, state.Phase,
		"ENDED session should stay ENDED on discard path")
}

// TestPostCommit_CondensationFailure_EndedSession_PreservesState verifies
// that when condensation fails for an ENDED session with files touched,
// BaseCommit is preserved (not updated).
func TestPostCommit_CondensationFailure_EndedSession_PreservesState(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-condense-fail-ended"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ENDED with files touched
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Record original BaseCommit and StepCount
	originalBaseCommit := state.BaseCommit
	originalStepCount := state.StepCount

	// Corrupt the metadata branch so the checkpoint write fails
	corruptTip := corruptMetadataBranch(t, repo)

	// Create a commit with the checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "e5f6a1b2c3d5")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err, "PostCommit should not return error even when condensation fails")

	// Verify BaseCommit was NOT updated (condensation failed)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, originalBaseCommit, state.BaseCommit,
		"BaseCommit should NOT be updated when condensation fails for ENDED session")
	assert.Equal(t, originalStepCount, state.StepCount,
		"StepCount should NOT be reset when condensation fails for ENDED session")

	// Verify entire/checkpoints/v1 branch does NOT exist (condensation failed)
	metadataRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err)
	require.Equal(t, corruptTip, metadataRef.Hash(),
		"entire/checkpoints/v1 must be untouched when condensation fails")

	// Phase stays ENDED
	assert.Equal(t, session.PhaseEnded, state.Phase,
		"ENDED session should stay ENDED when condensation fails")
}

// TestTurnEnd_Active_NoActions verifies that HandleTurnEnd with no actions
// is a no-op (normal ACTIVE → IDLE transition has no strategy-specific actions).
func TestTurnEnd_Active_NoActions(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-turnend-no-actions"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ACTIVE (normal turn, no commit during turn)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(context.Background(), state))

	originalBaseCommit := state.BaseCommit
	originalStepCount := state.StepCount

	// ACTIVE + TurnEnd → IDLE with no strategy-specific actions
	result := session.Transition(state.Phase, session.EventTurnEnd, session.TransitionContext{})

	// Apply transition with no-op handler (no strategy actions for ACTIVE → IDLE)
	err = session.ApplyTransition(context.Background(), state, result, session.NoOpActionHandler{})
	require.NoError(t, err)

	// Call HandleTurnEnd — should be a no-op (no TurnCheckpointIDs)
	err = s.HandleTurnEnd(context.Background(), state, time.Time{})
	require.NoError(t, err)

	// Verify state is unchanged
	assert.Equal(t, originalBaseCommit, state.BaseCommit,
		"BaseCommit should be unchanged for no-op turn end")
	assert.Equal(t, originalStepCount, state.StepCount,
		"StepCount should be unchanged for no-op turn end")
}

// TestPostCommit_FilesTouched_ResetsAfterCondensation verifies that FilesTouched
// is reset after condensation, so subsequent condensations only contain the files
// touched since the last commit — not the accumulated history.
func TestPostCommit_FilesTouched_ResetsAfterCondensation(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-filestouched-reset"

	// --- Round 1: Save checkpoint touching files A.txt and B.txt ---

	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	transcript := `{"type":"human","message":{"content":"round 1 prompt"}}
{"type":"assistant","message":{"content":"round 1 response"}}
`
	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(transcript), 0o644))

	// Create files A.txt and B.txt
	require.NoError(t, os.WriteFile(filepath.Join(dir, "A.txt"), []byte("file A"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "B.txt"), []byte("file B"), 0o644))

	err = s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{"A.txt", "B.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint 1: files A and B",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	// Set phase to IDLE so PostCommit triggers immediate condensation
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Verify FilesTouched has A.txt and B.txt before condensation
	assert.ElementsMatch(t, []string{"A.txt", "B.txt"}, state.FilesTouched,
		"FilesTouched should contain A.txt and B.txt before first condensation")

	// --- Commit A.txt, B.txt and condense (round 1) ---
	checkpointID1 := "a1a2a3a4a5a6"
	commitFilesWithTrailer(t, repo, dir, checkpointID1, "A.txt", "B.txt")

	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify condensation happened
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err, "entire/checkpoints/v1 should exist after first condensation")

	// Verify first condensation contains A.txt and B.txt
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	cpID1 := id.MustCheckpointID(checkpointID1)
	summary1, err := store.Read(context.Background(), cpID1)
	require.NoError(t, err)
	require.NotNil(t, summary1)
	assert.ElementsMatch(t, []string{"A.txt", "B.txt"}, summary1.FilesTouched,
		"First condensation should contain A.txt and B.txt")

	// Verify FilesTouched was reset after condensation
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Nil(t, state.FilesTouched,
		"FilesTouched should be nil after condensation (all files were committed)")

	// The staged transcript and prompt are released once the work is condensed:
	// their content is in the checkpoint tree now, and nothing ever removed the
	// transcript before, so it accumulated in the worktree forever. The metadata
	// directory itself must survive — the next Stop writes into it.
	assert.NoFileExists(t, filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		"staged full.jsonl should be released after condensation")
	assert.NoFileExists(t, filepath.Join(metadataDirAbs, paths.PromptFileName),
		"staged prompt.txt should be released after condensation")
	assert.DirExists(t, metadataDirAbs,
		"the session metadata directory must survive condensation")

	// --- Round 2: Save checkpoint touching files C.txt and D.txt ---

	// Restage the transcript for round 2 the way production does: lifecycle
	// writes the WHOLE sanitized transcript from the agent's own rollout on
	// every Stop, and condensation removes the staged copy, so round 2 recreates
	// the file with the cumulative content rather than appending to a file it
	// assumes survived.
	transcript2 := transcript + `{"type":"human","message":{"content":"round 2 prompt"}}
{"type":"assistant","message":{"content":"round 2 response"}}
`
	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(transcript2), 0o600))

	// Create files C.txt and D.txt
	require.NoError(t, os.WriteFile(filepath.Join(dir, "C.txt"), []byte("file C"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "D.txt"), []byte("file D"), 0o644))

	err = s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{"C.txt", "D.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint 2: files C and D",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	// Set phase to IDLE for immediate condensation
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Verify FilesTouched only has C.txt and D.txt (NOT A.txt, B.txt)
	assert.ElementsMatch(t, []string{"C.txt", "D.txt"}, state.FilesTouched,
		"FilesTouched should only contain C.txt and D.txt after reset")

	// --- Commit C.txt, D.txt and condense (round 2) ---
	checkpointID2 := "b1b2b3b4b5b6"
	commitFilesWithTrailer(t, repo, dir, checkpointID2, "C.txt", "D.txt")

	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify second condensation contains ONLY C.txt and D.txt
	cpID2 := id.MustCheckpointID(checkpointID2)
	summary2, err := store.Read(context.Background(), cpID2)
	require.NoError(t, err)
	require.NotNil(t, summary2, "Second condensation should exist")
	assert.ElementsMatch(t, []string{"C.txt", "D.txt"}, summary2.FilesTouched,
		"Second condensation should only contain C.txt and D.txt, not accumulated files from first condensation")
}

// TestFilesChangedInCommit verifies that filesChangedInCommit correctly extracts
// the set of files changed in a commit by diffing against its parent.
func TestFilesChangedInCommit(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	wt, err := repo.Worktree()
	require.NoError(t, err)

	// Create files and commit them
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file1.txt"), []byte("content1"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file2.txt"), []byte("content2"), 0o644))
	_, err = wt.Add("file1.txt")
	require.NoError(t, err)
	_, err = wt.Add("file2.txt")
	require.NoError(t, err)

	commitHash, err := wt.Commit("add files", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	commit, err := repo.CommitObject(commitHash)
	require.NoError(t, err)

	headTree, err := commit.Tree()
	require.NoError(t, err)
	var parentTree *object.Tree
	if commit.NumParents() > 0 {
		parent, pErr := commit.Parent(0)
		require.NoError(t, pErr)
		parentTree, err = parent.Tree()
		require.NoError(t, err)
	}

	changed := filesChangedInCommit(context.Background(), dir, commit, headTree, parentTree)
	assert.Contains(t, changed, "file1.txt")
	assert.Contains(t, changed, "file2.txt")
	// test.txt was in the initial commit, not this one
	assert.NotContains(t, changed, "test.txt")
}

// TestFilesChangedInCommit_InitialCommit verifies that filesChangedInCommit
// handles the initial commit (no parent) by listing all files.
func TestFilesChangedInCommit_InitialCommit(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	testutil.InitRepo(t, dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	wt, err := repo.Worktree()
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "init.txt"), []byte("initial"), 0o644))
	_, err = wt.Add("init.txt")
	require.NoError(t, err)

	commitHash, err := wt.Commit("initial", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	commit, err := repo.CommitObject(commitHash)
	require.NoError(t, err)

	headTree, err := commit.Tree()
	require.NoError(t, err)

	changed := filesChangedInCommit(context.Background(), dir, commit, headTree, nil)
	assert.Contains(t, changed, "init.txt")
	assert.Len(t, changed, 1)
}

// TestFilesChangedInCommit_FallbackOnBadRepoDir verifies that when git diff-tree fails
// (e.g. invalid repoDir), filesChangedInCommit falls back to go-git tree walk and still
// returns correct results instead of an empty map.
func TestFilesChangedInCommit_FallbackOnBadRepoDir(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	wt, err := repo.Worktree()
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0o644))
	_, err = wt.Add("new.txt")
	require.NoError(t, err)

	commitHash, err := wt.Commit("add new file", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	commit, err := repo.CommitObject(commitHash)
	require.NoError(t, err)

	headTree, err := commit.Tree()
	require.NoError(t, err)
	var parentTree *object.Tree
	if commit.NumParents() > 0 {
		parent, pErr := commit.Parent(0)
		require.NoError(t, pErr)
		parentTree, err = parent.Tree()
		require.NoError(t, err)
	}

	// Pass a bogus repoDir to force git diff-tree to fail, triggering the fallback
	changed := filesChangedInCommit(context.Background(), "/nonexistent/repo", commit, headTree, parentTree)

	// Fallback should still detect the changed file via go-git tree walk
	assert.Contains(t, changed, "new.txt")
	assert.NotEmpty(t, changed, "fallback should return files, not empty map")
}

// TestPostCommit_ActiveSession_CarryForward_PartialCommit verifies that when an
// ACTIVE session has touched files A, B, C but only A and B are committed, the
// remaining file C is carried forward in session state.
func TestPostCommit_ActiveSession_CarryForward_PartialCommit(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-carry-forward-partial"

	// Create metadata directory with transcript
	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	transcript := `{"type":"human","message":{"content":"create files A B C"}}
{"type":"assistant","message":{"content":"creating files"}}
`
	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(transcript), 0o644))

	// Create all three files
	require.NoError(t, os.WriteFile(filepath.Join(dir, "A.txt"), []byte("file A"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "B.txt"), []byte("file B"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "C.txt"), []byte("file C"), 0o644))

	// Save checkpoint with all three files
	err = s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{"A.txt", "B.txt", "C.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint: files A, B, C",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	// Set phase to ACTIVE (agent mid-turn)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Verify FilesTouched contains all three files
	assert.ElementsMatch(t, []string{"A.txt", "B.txt", "C.txt"}, state.FilesTouched)

	// Commit ONLY A.txt and B.txt (not C.txt) with checkpoint trailer
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("A.txt")
	require.NoError(t, err)
	_, err = wt.Add("B.txt")
	require.NoError(t, err)

	cpID := "cf1cf2cf3cf4"
	recordStampedTrailer(context.Background(), id.MustCheckpointID(cpID))
	commitMsg := "commit A and B\n\n" + trailers.CheckpointTrailerKey + ": " + cpID + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify session stayed ACTIVE
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, session.PhaseActive, state.Phase)

	// Verify carry-forward: FilesTouched should now only contain C.txt
	assert.Equal(t, []string{"C.txt"}, state.FilesTouched,
		"carry-forward should preserve only the uncommitted file C.txt")

	// Verify StepCount was set to 1 (carry-forward creates a new checkpoint)
	assert.Equal(t, 1, state.StepCount,
		"carry-forward should set StepCount to 1")

	// Verify CheckpointTranscriptStart was reset to 0 (prompt-level carry-forward)
	assert.Equal(t, 0, state.CheckpointTranscriptStart,
		"carry-forward should reset CheckpointTranscriptStart to 0 for full transcript reprocessing")

	// Verify LastCheckpointID was cleared (next commit generates fresh ID)
	assert.Empty(t, state.LastCheckpointID,
		"carry-forward should clear LastCheckpointID")

	// Verify the carried-forward file kept its recorded hash
	assert.Contains(t, state.TouchedFileHashes, "C.txt",
		"carry-forward should keep the recorded hash of the uncommitted file")
	assert.Len(t, state.TouchedFileHashes, 1,
		"carry-forward should drop the recorded hashes of committed files")
}

// TestPostCommit_UpgradedSession_CarryForwardWithoutRecordedHashes covers a
// session whose state was written by an older CLI: FilesTouched and StepCount
// from the old format, no TouchedFileHashes at all. A partial commit must still
// carry forward the file whose rest is in the worktree, the file that was not
// committed, and the agent's still-pending deletion of a tracked file, and drop
// only the fully committed one.
func TestPostCommit_UpgradedSession_CarryForwardWithoutRecordedHashes(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-upgraded-carry-forward"

	metadataDir := ".entire/metadata/" + sessionID
	require.NoError(t, os.MkdirAll(filepath.Join(dir, metadataDir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, metadataDir, paths.TranscriptFileName),
		[]byte(testTranscriptPromptResponse), 0o644))

	// gone.txt is tracked before the session; the agent deletes it.
	testutil.WriteFile(t, dir, "gone.txt", "tracked\n")
	testutil.GitAdd(t, dir, "gone.txt")
	testutil.GitCommit(t, dir, "add gone.txt")
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.txt")))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "full.txt"), []byte("all of it\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "half.txt"), []byte("first half\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "later.txt"), []byte("not yet\n"), 0o644))

	require.NoError(t, s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		NewFiles:      []string{"full.txt", "half.txt", "later.txt"},
		DeletedFiles:  []string{"gone.txt"},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	}))

	// Rewrite the state as the old format stored it: no recorded hashes.
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.TouchedFileHashes = nil
	state.Phase = session.PhaseIdle
	require.NoError(t, s.saveSessionState(context.Background(), state))
	raw, err := os.ReadFile(filepath.Join(dir, ".git", session.SessionStateDirName, sessionID+".json"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "touched_file_hashes")

	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("full.txt")
	require.NoError(t, err)
	_, err = wt.Add("half.txt")
	require.NoError(t, err)
	// The second half of half.txt stays in the worktree only.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "half.txt"), []byte("first half\nsecond half\n"), 0o644))

	recordStampedTrailer(context.Background(), id.MustCheckpointID("ab12cd34ef56"))
	commitMsg := "partial commit\n\n" + trailers.CheckpointTrailerKey + ": " + "ab12cd34ef56" + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	require.NoError(t, s.PostCommit(context.Background()))

	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, []string{"gone.txt", "half.txt", "later.txt"}, state.FilesTouched,
		"the pending deletion, the partially committed and the uncommitted file carry forward; the fully committed one drops")
	assert.Equal(t, 1, state.StepCount)
}

// TestPostCommit_HashedFileDeletedByCommit_NotCarriedForward: the agent edits
// a tracked file (SaveStep records its hash), the human deletes the file and
// commits the deletion. Nothing is left of the agent's edit, so PostCommit must
// not carry the path forward or re-arm carry-forward for it.
func TestPostCommit_HashedFileDeletedByCommit_NotCarriedForward(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}
	sessionID := "test-hashed-file-deleted"

	metadataDir := ".entire/metadata/" + sessionID
	require.NoError(t, os.MkdirAll(filepath.Join(dir, metadataDir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, metadataDir, paths.TranscriptFileName),
		[]byte(testTranscriptPromptResponse), 0o644))

	testutil.WriteFile(t, dir, "doomed.txt", "original\n")
	testutil.GitAdd(t, dir, "doomed.txt")
	testutil.GitCommit(t, dir, "add doomed.txt")
	testutil.WriteFile(t, dir, "doomed.txt", "agent edit\n")

	require.NoError(t, s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{"doomed.txt"},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	}))
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.Contains(t, state.TouchedFileHashes, "doomed.txt", "fixture: the agent edit has a recorded hash")
	state.Phase = session.PhaseIdle
	require.NoError(t, s.saveSessionState(context.Background(), state))

	testutil.RunGit(t, dir, "rm", "-q", "-f", "--", "doomed.txt")
	recordStampedTrailer(context.Background(), id.MustCheckpointID("cd34ef56ab12"))
	testutil.GitCommit(t, dir, "delete doomed.txt\n\n"+trailers.CheckpointTrailerKey+": "+"cd34ef56ab12")

	require.NoError(t, s.PostCommit(context.Background()))

	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.NotContains(t, state.FilesTouched, "doomed.txt")
	assert.NotContains(t, state.TouchedFileHashes, "doomed.txt")
	assert.Zero(t, state.StepCount, "carry-forward must not be re-armed for a deleted file")
}

// TestPostCommit_ActiveSession_CarryForward_AllCommitted verifies that when an
// ACTIVE session's files are ALL included in the commit, no carry-forward occurs.
func TestPostCommit_ActiveSession_CarryForward_AllCommitted(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-carry-forward-all"

	// Initialize session and save a checkpoint with files A and B
	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	transcript := `{"type":"human","message":{"content":"create files A B"}}
{"type":"assistant","message":{"content":"creating files"}}
`
	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(transcript), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "A.txt"), []byte("file A"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "B.txt"), []byte("file B"), 0o644))

	err = s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{"A.txt", "B.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint: files A, B",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	// Set phase to ACTIVE
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Commit ALL files (A.txt and B.txt) with checkpoint trailer
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("A.txt")
	require.NoError(t, err)
	_, err = wt.Add("B.txt")
	require.NoError(t, err)

	cpID := "cf5cf6cf7cf8"
	recordStampedTrailer(context.Background(), id.MustCheckpointID(cpID))
	commitMsg := "commit A and B\n\n" + trailers.CheckpointTrailerKey + ": " + cpID + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify session stayed ACTIVE
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, session.PhaseActive, state.Phase)

	// Verify NO carry-forward: FilesTouched should be nil (all condensed, nothing remaining)
	assert.Nil(t, state.FilesTouched,
		"when all files are committed, no carry-forward should occur (FilesTouched cleared by condensation)")

	// Verify StepCount was reset to 0 by condensation (not 1 from carry-forward)
	assert.Equal(t, 0, state.StepCount,
		"without carry-forward, StepCount should be reset to 0 by condensation")
}

// TestPostCommit_ActiveSession_RecordsTurnCheckpointIDs verifies that PostCommit
// records the checkpoint ID in TurnCheckpointIDs for ACTIVE sessions.
// This enables HandleTurnEnd to finalize all checkpoints with the full transcript.
func TestPostCommit_ActiveSession_RecordsTurnCheckpointIDs(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-turn-checkpoint-ids"

	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ACTIVE (simulating agent mid-turn)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	state.TurnCheckpointIDs = nil // Start clean
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Create first commit with checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "a1b2c3d4e5f6")

	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify TurnCheckpointIDs was populated
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, []string{"a1b2c3d4e5f6"}, state.TurnCheckpointIDs,
		"TurnCheckpointIDs should contain the checkpoint ID after condensation")
}

// TestPostCommit_IdleSession_DoesNotRecordTurnCheckpointIDs verifies that PostCommit
// does NOT record TurnCheckpointIDs for IDLE sessions.
func TestPostCommit_IdleSession_DoesNotRecordTurnCheckpointIDs(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-idle-no-turn-ids"

	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to IDLE with files touched so overlap check passes
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	state.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	commitWithCheckpointTrailer(t, repo, dir, "c3d4e5f6a1b2")

	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify TurnCheckpointIDs was NOT set (IDLE sessions don't need finalization)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Empty(t, state.TurnCheckpointIDs,
		"TurnCheckpointIDs should not be populated for IDLE sessions")
}

// TestHandleTurnEnd_PartialFailure verifies that HandleTurnEnd continues
// processing remaining checkpoints when one UpdateCommitted call fails.
// This locks the best-effort behavior: valid checkpoints get finalized even
// when one checkpoint ID is invalid or missing from entire/checkpoints/v1.
func TestHandleTurnEnd_PartialFailure(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	t.Cleanup(osroot.ResetShared)

	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repo.Close()) })

	s := &ManualCommitStrategy{}
	sessionID := "test-partial-failure"

	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ACTIVE and create a transcript file with updated content
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	state.TurnCheckpointIDs = nil
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// First commit → creates real checkpoint on entire/checkpoints/v1
	commitWithCheckpointTrailer(t, repo, dir, "a1b2c3d4e5f6")
	require.NoError(t, s.PostCommit(context.Background()))

	// Write new content and record a second turn-end step.
	// Use SaveStep directly (instead of setupSessionWithCheckpoint) so that
	// second.txt is included in FilesTouched — the overlap check needs it.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "second.txt"), []byte("second file"), 0o644))
	metadataDir := ".entire/metadata/" + sessionID
	err = s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{"test.txt"},
		NewFiles:      []string{"second.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint 2",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err, "SaveStep should succeed for second checkpoint")
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	// Preserve TurnCheckpointIDs from the first commit
	state.TurnCheckpointIDs = []string{"a1b2c3d4e5f6"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	commitFilesWithTrailer(t, repo, dir, "b2c3d4e5f6a1", "second.txt")
	require.NoError(t, s.PostCommit(context.Background()))

	// Verify we now have 2 real checkpoint IDs
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.Len(t, state.TurnCheckpointIDs, 2,
		"Should have 2 real checkpoint IDs after 2 mid-turn commits")

	// Inject a fake 3rd checkpoint ID that doesn't exist on entire/checkpoints/v1
	state.TurnCheckpointIDs = append(state.TurnCheckpointIDs, "ffffffffffff")

	// Write a full transcript file for HandleTurnEnd to read
	state.AgentType = agent.AgentTypeClaudeCode
	fullTranscript := testTranscriptPromptResponse + `{"type":"human","message":{"content":"now test it"}}
{"type":"assistant","message":{"content":"tests pass"}}
`
	transcriptPath := filepath.Join(dir, ".entire", "metadata", sessionID, "full_transcript.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcriptPath), 0o755))
	require.NoError(t, os.WriteFile(transcriptPath, []byte(fullTranscript), 0o644))
	state.TranscriptPath = transcriptPath
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Call HandleTurnEnd — should NOT return error (best-effort)
	err = s.HandleTurnEnd(context.Background(), state, time.Time{})
	require.NoError(t, err,
		"HandleTurnEnd should return nil even with partial failures (best-effort)")

	assert.Equal(t, []string{"ffffffffffff"}, state.TurnCheckpointIDs,
		"only the checkpoint that failed to write is kept for a repeated Stop")
	assert.NotNil(t, state.CaptureDegradedAt,
		"a checkpoint that failed to write keeps its provisional transcript, so capture degraded")

	// Verify the 2 valid checkpoints were finalized with the full transcript
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	for _, cpIDStr := range []string{"a1b2c3d4e5f6", "b2c3d4e5f6a1"} {
		cpID := id.MustCheckpointID(cpIDStr)
		content, readErr := store.ReadSessionContent(context.Background(), cpID, 0)
		require.NoError(t, readErr,
			"Should be able to read finalized checkpoint %s", cpIDStr)
		assert.Contains(t, string(content.Transcript), "now test it",
			"Checkpoint %s should contain the full transcript (including later messages)", cpIDStr)
	}
}

// TestFinalizeAllTurnCheckpoints_ScannerDegraded verifies that a degraded sole
// scanner skips the finalize rewrite entirely: the provisional checkpoint's
// transcript stays intact (no empty-transcript finalize), the call counts as
// an error, and TurnCheckpointIDs is preserved so a repeated Stop process can
// retry instead of orphaning the provisional checkpoints. The degraded exit
// returns before the network phase, so a live deadline never comes into play.
func TestFinalizeAllTurnCheckpoints_ScannerDegraded(t *testing.T) {
	// No t.Parallel: t.Chdir plus redact's process-global scanner state.
	workDir := setupGitRepo(t)
	t.Chdir(workDir)
	paths.ClearWorktreeRootCache()

	repo, err := git.PlainOpen(workDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.Close() })

	sessionID := "degraded-turn-finalize"
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	require.NoError(t, store.Write(context.Background(), checkpoint.Session{
		CheckpointID: testTrailerCheckpointID,
		SessionID:    sessionID,
		Strategy:     StrategyNameManualCommit,
		Transcript:   redact.AlreadyRedacted([]byte("old transcript\n")),
		Prompts:      []string{"old prompt"},
		AuthorName:   "Test",
		AuthorEmail:  "test@test.com",
		Agent:        "Claude Code",
	}))

	metadataDir := filepath.Join(workDir, ".entire", "metadata", sessionID)
	require.NoError(t, os.MkdirAll(metadataDir, 0o755))
	transcriptPath := filepath.Join(metadataDir, paths.TranscriptFileName)
	require.NoError(t, os.WriteFile(transcriptPath, []byte(testTranscriptPromptResponse), 0o644))

	state := &SessionState{
		SessionID:         sessionID,
		AgentType:         "Claude Code",
		TranscriptPath:    transcriptPath,
		TurnCheckpointIDs: []string{testTrailerCheckpointID.String()},
	}

	redact.WithScannerDegradedSole(t)

	errCount := NewManualCommitStrategy().finalizeAllTurnCheckpoints(context.Background(), state, time.Now().Add(time.Minute))
	require.Equal(t, 1, errCount)
	require.Equal(t, []string{testTrailerCheckpointID.String()}, state.TurnCheckpointIDs,
		"TurnCheckpointIDs must survive a degraded finalize so a repeated Stop process can retry")
	require.NotNil(t, state.CaptureDegradedAt, "a skipped finalize leaves the checkpoint provisional")

	content, err := store.ReadSessionContent(context.Background(), testTrailerCheckpointID, 0)
	require.NoError(t, err)
	require.Equal(t, "old transcript\n", string(content.Transcript),
		"prior checkpoint transcript must stay intact when the finalize is skipped")
}

// setupSessionWithCheckpoint initializes a session and creates one checkpoint
// recorded in session state so there is content available for condensation.
// Also modifies test.txt to "agent modified content" and includes it in the checkpoint,
// so content-aware carry-forward comparisons work correctly when commitFilesWithTrailer
// commits the same content.
func setupSessionWithCheckpoint(t *testing.T, s *ManualCommitStrategy, _ *git.Repository, dir, sessionID string) {
	t.Helper()

	// Modify test.txt with agent content (same content that commitFilesWithTrailer will commit)
	testFile := filepath.Join(dir, "test.txt")
	require.NoError(t, os.WriteFile(testFile, []byte("agent modified content"), 0o644))

	// Create metadata directory with a transcript file
	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(testTranscriptPromptResponse), 0o644))

	// SaveStep records the turn-end step
	// Include test.txt as a modified file so its hash is recorded
	err := s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{"test.txt"},
		NewFiles:      []string{},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint 1",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err, "SaveStep should succeed")
}

// setupSessionWithCheckpointAndFile initializes a session with a checkpoint for
// a caller-provided new file. This lets tests create multiple independent
// sessions that all overlap with the same commit.
func setupSessionWithCheckpointAndFile(t *testing.T, s *ManualCommitStrategy, dir, sessionID, fileName string) {
	t.Helper()

	filePath := filepath.Join(dir, fileName)
	fileContent := "agent content for " + fileName
	require.NoError(t, os.WriteFile(filePath, []byte(fileContent), 0o644))

	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(testTranscriptPromptResponse), 0o644))

	err := s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{fileName},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint 1",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err, "SaveStep should succeed")
}

// mustStoredTranscriptSize returns the size of the session's stored turn-end
// transcript (.entire/metadata/<session>/full.jsonl), the coordinate
// CheckpointTranscriptSize is compared in.
func mustStoredTranscriptSize(t *testing.T, sessionID string) int64 {
	t.Helper()
	size, ok := storedTranscriptSize(context.Background(), &SessionState{SessionID: sessionID})
	require.True(t, ok, "stored transcript missing for %s", sessionID)
	return size
}

// corruptMetadataBranch points the checkpoint metadata branch at a blob, so
// any condensation's checkpoint write fails.
func corruptMetadataBranch(t *testing.T, repo *git.Repository) plumbing.Hash {
	t.Helper()
	blob, err := checkpoint.CreateBlobFromContent(repo, []byte("not a commit"))
	require.NoError(t, err)
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), blob)))
	return blob
}

// commitWithCheckpointTrailer creates a commit on the current branch with the
// Entire-Checkpoint trailer in the commit message. This simulates what happens
// after PrepareCommitMsg adds the trailer and the user completes the commit.
func commitWithCheckpointTrailer(t *testing.T, repo *git.Repository, dir, checkpointIDStr string) {
	t.Helper()
	commitFilesWithTrailer(t, repo, dir, checkpointIDStr, "test.txt")
}

// commitFilesWithTrailer stages the given files and commits with a checkpoint trailer.
// Files must already exist on disk. The test.txt file is modified to ensure there's always something to commit.
// Important: For tests using content-aware carry-forward, call setupSessionWithCheckpointAndFile first
// so the recorded hash matches the content that will be committed.
func commitFilesWithTrailer(t *testing.T, repo *git.Repository, dir, checkpointIDStr string, files ...string) {
	t.Helper()

	cpID := id.MustCheckpointID(checkpointIDStr)

	// Modify test.txt with agent-like content that matches what setupSessionWithCheckpointAndFile saves
	testFile := filepath.Join(dir, "test.txt")
	content := "agent modified content"
	require.NoError(t, os.WriteFile(testFile, []byte(content), 0o644))

	wt, err := repo.Worktree()
	require.NoError(t, err)

	_, err = wt.Add("test.txt")
	require.NoError(t, err)
	for _, f := range files {
		_, err = wt.Add(f)
		require.NoError(t, err)
	}

	commitMsg := "test commit\n\n" + trailers.CheckpointTrailerKey + ": " + cpID.String() + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test",
			Email: "test@test.com",
			When:  time.Now(),
		},
	})
	require.NoError(t, err, "commit with checkpoint trailer should succeed")
	recordStampedTrailer(context.Background(), cpID)
}

// TestPostCommit_OldIdleSession_BaseCommitNotUpdated verifies that when an IDLE
// session from a previous commit exists, and a NEW session makes a commit, the
// old IDLE session's BaseCommit is NOT updated to the new HEAD.
//
// This is a regression test for the bug where old sessions (IDLE/ENDED) would
// have their BaseCommit updated, causing them to be incorrectly condensed on
// future commits because their BaseCommit matched the new HEAD.
func TestPostCommit_OldIdleSession_BaseCommitNotUpdated(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}

	// --- Create an old IDLE session from a previous commit ---
	oldSessionID := "old-idle-session"
	setupSessionWithCheckpoint(t, s, repo, dir, oldSessionID)

	oldState, err := s.loadSessionState(context.Background(), oldSessionID)
	require.NoError(t, err)
	oldState.Phase = session.PhaseIdle
	oldState.FilesTouched = []string{"old-file.txt"} // Has files touched (important for bug)
	require.NoError(t, s.saveSessionState(context.Background(), oldState))

	// Record the old session's BaseCommit BEFORE the new commit
	oldSessionOriginalBaseCommit := oldState.BaseCommit

	// Create a commit to move HEAD forward (simulating old session was condensed)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("unrelated"), 0o644))
	_, err = wt.Add("unrelated.txt")
	require.NoError(t, err)
	_, err = wt.Commit("unrelated commit without trailer", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// --- Create a NEW ACTIVE session at the new HEAD ---
	newSessionID := testNewActiveSessionID
	setupSessionWithCheckpoint(t, s, repo, dir, newSessionID)

	newState, err := s.loadSessionState(context.Background(), newSessionID)
	require.NoError(t, err)
	newState.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(context.Background(), newState))

	// --- Commit from the new session ---
	commitWithCheckpointTrailer(t, repo, dir, "a1b2c3d4e5f6")

	// Get new HEAD for comparison
	head, err := repo.Head()
	require.NoError(t, err)
	newHead := head.Hash().String()

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// --- Verify: old IDLE session's BaseCommit should NOT be updated ---
	oldState, err = s.loadSessionState(context.Background(), oldSessionID)
	require.NoError(t, err)
	assert.Equal(t, oldSessionOriginalBaseCommit, oldState.BaseCommit,
		"OLD IDLE session's BaseCommit should NOT be updated when a different session commits")
	assert.NotEqual(t, newHead, oldState.BaseCommit,
		"OLD IDLE session's BaseCommit should NOT match new HEAD")

	// New ACTIVE session's BaseCommit SHOULD be updated (it was condensed)
	newState, err = s.loadSessionState(context.Background(), newSessionID)
	require.NoError(t, err)
	assert.Equal(t, newHead, newState.BaseCommit,
		"NEW ACTIVE session's BaseCommit should be updated after condensation")
}

// TestPostCommit_OldEndedSession_BaseCommitNotUpdated verifies that when an ENDED
// session from a previous commit exists (with no new content to condense), and a
// NEW session makes a commit, the old ENDED session's BaseCommit is NOT updated.
//
// This simulates the scenario where:
// 1. Old session ran and was already condensed (no new transcript content)
// 2. Old session is now ENDED
// 3. New session commits
// 4. Old ENDED session should NOT have BaseCommit updated
func TestPostCommit_OldEndedSession_BaseCommitNotUpdated(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}

	// --- Create an old ENDED session that has NO new content to condense ---
	oldSessionID := "old-ended-session"
	setupSessionWithCheckpoint(t, s, repo, dir, oldSessionID)

	oldState, err := s.loadSessionState(context.Background(), oldSessionID)
	require.NoError(t, err)
	now := time.Now()
	oldState.Phase = session.PhaseEnded
	oldState.EndedAt = &now
	oldState.FilesTouched = []string{"old-file.txt"} // Has files touched
	// Mark transcript as fully condensed (no new content since last checkpoint)
	// The transcript has 2 lines, so CheckpointTranscriptStart=2 means no new content
	oldState.CheckpointTranscriptStart = 2
	require.NoError(t, s.saveSessionState(context.Background(), oldState))

	// Record the old session's BaseCommit BEFORE the new commit
	oldSessionOriginalBaseCommit := oldState.BaseCommit

	// Create a commit to move HEAD forward
	wt, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("unrelated"), 0o644))
	_, err = wt.Add("unrelated.txt")
	require.NoError(t, err)
	_, err = wt.Commit("unrelated commit without trailer", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// --- Create a NEW ACTIVE session at the new HEAD ---
	newSessionID := testNewActiveSessionID
	setupSessionWithCheckpoint(t, s, repo, dir, newSessionID)

	newState, err := s.loadSessionState(context.Background(), newSessionID)
	require.NoError(t, err)
	newState.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(context.Background(), newState))

	// --- Commit from the new session ---
	commitWithCheckpointTrailer(t, repo, dir, "b1c2d3e4f5a6")

	// Get new HEAD for comparison
	head, err := repo.Head()
	require.NoError(t, err)
	newHead := head.Hash().String()

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// --- Verify: old ENDED session's BaseCommit should NOT be updated ---
	oldState, err = s.loadSessionState(context.Background(), oldSessionID)
	require.NoError(t, err)
	assert.Equal(t, oldSessionOriginalBaseCommit, oldState.BaseCommit,
		"OLD ENDED session's BaseCommit should NOT be updated when a different session commits")
	assert.NotEqual(t, newHead, oldState.BaseCommit,
		"OLD ENDED session's BaseCommit should NOT match new HEAD")

	// New ACTIVE session's BaseCommit SHOULD be updated
	newState, err = s.loadSessionState(context.Background(), newSessionID)
	require.NoError(t, err)
	assert.Equal(t, newHead, newState.BaseCommit,
		"NEW ACTIVE session's BaseCommit should be updated after condensation")
}

// TestPostCommit_StaleActiveSession_NotCondensed verifies that a stale ACTIVE
// session (agent killed without Stop hook) is NOT condensed into an unrelated
// commit from a different session.
//
// Root cause: when an agent is killed without the Stop hook firing, its session
// remains in ACTIVE phase permanently. The overlap check prevents stale sessions
// with unrelated files from being condensed. The isRecentInteraction guard
// ensures that genuinely-active sessions (recent LastInteractionTime) skip the
// overlap check, while stale sessions (old/nil LastInteractionTime) must pass it.
func TestPostCommit_StaleActiveSession_NotCondensed(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}

	// --- Create a stale ACTIVE session from an old commit ---
	// This simulates an agent that was killed without the Stop hook firing.
	staleSessionID := "stale-active-session"
	setupSessionWithCheckpoint(t, s, repo, dir, staleSessionID)

	staleState, err := s.loadSessionState(context.Background(), staleSessionID)
	require.NoError(t, err)
	staleState.Phase = session.PhaseActive
	// The stale session touched "test.txt" (set by setupSessionWithCheckpoint)
	// but the new commit will modify a different file.
	staleState.FilesTouched = []string{"test.txt"}
	// Stale session: LastInteractionTime is old (agent was killed days ago)
	staleTime := time.Now().Add(-48 * time.Hour)
	staleState.LastInteractionTime = &staleTime
	require.NoError(t, s.saveSessionState(context.Background(), staleState))

	staleOriginalBaseCommit := staleState.BaseCommit
	staleOriginalStepCount := staleState.StepCount

	// Move HEAD forward with an unrelated commit (no trailer)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("unrelated work"), 0o644))
	_, err = wt.Add("unrelated.txt")
	require.NoError(t, err)
	_, err = wt.Commit("unrelated commit", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// --- Create a NEW ACTIVE session at the new HEAD ---
	newSessionID := testNewActiveSessionID

	// Create a new file for the new session (different from stale session's test.txt)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new-feature.txt"), []byte("new feature content"), 0o644))

	metadataDir := ".entire/metadata/" + newSessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	transcript := `{"type":"human","message":{"content":"add new feature"}}
{"type":"assistant","message":{"content":"adding new feature"}}
`
	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(transcript), 0o644))

	err = s.SaveStep(context.Background(), StepContext{
		SessionID:     newSessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{"new-feature.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint: new feature",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	newState, err := s.loadSessionState(context.Background(), newSessionID)
	require.NoError(t, err)
	newState.Phase = session.PhaseActive
	// New session has recent interaction (agent is genuinely running)
	now := time.Now()
	newState.LastInteractionTime = &now
	require.NoError(t, s.saveSessionState(context.Background(), newState))

	// --- Commit ONLY new-feature.txt (not test.txt) with checkpoint trailer ---
	wt, err = repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("new-feature.txt")
	require.NoError(t, err)

	cpID := "de1de2de3de4"
	recordStampedTrailer(context.Background(), id.MustCheckpointID(cpID))
	commitMsg := "add new feature\n\n" + trailers.CheckpointTrailerKey + ": " + cpID + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	head, err := repo.Head()
	require.NoError(t, err)
	newHead := head.Hash().String()

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// --- Verify: stale ACTIVE session was NOT condensed ---
	staleState, err = s.loadSessionState(context.Background(), staleSessionID)
	require.NoError(t, err)

	// StepCount should be unchanged (not reset by condensation)
	assert.Equal(t, staleOriginalStepCount, staleState.StepCount,
		"Stale ACTIVE session StepCount should NOT be reset (no condensation)")

	// BaseCommit IS updated for ACTIVE sessions (updateBaseCommitIfChanged)
	assert.Equal(t, newHead, staleState.BaseCommit,
		"Stale ACTIVE session BaseCommit should be updated (ACTIVE sessions always get BaseCommit updated)")
	assert.NotEqual(t, staleOriginalBaseCommit, staleState.BaseCommit,
		"Stale ACTIVE session BaseCommit should have changed")

	// Phase stays ACTIVE
	assert.Equal(t, session.PhaseActive, staleState.Phase,
		"Stale ACTIVE session should remain ACTIVE")

	// --- Verify: new ACTIVE session WAS condensed ---
	newState, err = s.loadSessionState(context.Background(), newSessionID)
	require.NoError(t, err)

	// StepCount reset to 0 by condensation
	assert.Equal(t, 0, newState.StepCount,
		"New ACTIVE session StepCount should be reset by condensation")

	// BaseCommit updated to new HEAD
	assert.Equal(t, newHead, newState.BaseCommit,
		"New ACTIVE session BaseCommit should be updated after condensation")

	// Verify entire/checkpoints/v1 exists (new session was condensed)
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err,
		"entire/checkpoints/v1 should exist (new session was condensed)")
}

// TestPostCommit_IdleSessionEmptyFilesTouched_NotCondensed verifies that an IDLE
// session with hasNew=true but empty FilesTouched is NOT condensed into a commit.
//
// This can happen for conversation-only sessions where the transcript grew but no
// files were modified. Previously, filesOverlapWithContent was called with an empty
// list and returned false. The shouldCondenseWithOverlapCheck method must also
// return false when filesTouchedBefore is empty.
func TestPostCommit_IdleSessionEmptyFilesTouched_NotCondensed(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}

	// --- Create an IDLE session with a checkpoint but no files touched ---
	idleSessionID := "idle-no-files-session"
	setupSessionWithCheckpoint(t, s, repo, dir, idleSessionID)

	idleState, err := s.loadSessionState(context.Background(), idleSessionID)
	require.NoError(t, err)
	idleState.Phase = session.PhaseIdle
	// Clear FilesTouched to simulate a conversation-only session
	idleState.FilesTouched = nil
	// CheckpointTranscriptStart=0 so sessionHasNewContent returns true
	idleState.CheckpointTranscriptStart = 0
	require.NoError(t, s.saveSessionState(context.Background(), idleState))

	idleOriginalStepCount := idleState.StepCount

	// --- Make a commit with an unrelated file ---
	wt, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other-work.txt"), []byte("other work"), 0o644))
	_, err = wt.Add("other-work.txt")
	require.NoError(t, err)

	cpID := "f1f2f3f4f5f6"
	recordStampedTrailer(context.Background(), id.MustCheckpointID(cpID))
	commitMsg := "other work\n\n" + trailers.CheckpointTrailerKey + ": " + cpID + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// --- Verify: IDLE session with no files was NOT condensed ---
	idleState, err = s.loadSessionState(context.Background(), idleSessionID)
	require.NoError(t, err)

	assert.Equal(t, idleOriginalStepCount, idleState.StepCount,
		"IDLE session with empty FilesTouched should NOT be condensed")
	assert.Equal(t, session.PhaseIdle, idleState.Phase,
		"IDLE session should remain IDLE")
	// BaseCommit is NOT updated for non-ACTIVE sessions (updateBaseCommitIfChanged skips them)
}

// TestPostCommit_IdleSession_NoTranscriptFallbackForCarryForward verifies that
// carry-forward computation for IDLE sessions does NOT fall back to transcript
// extraction. Only ACTIVE sessions (mid-session commits before Stop) should parse
// the transcript, because IDLE sessions have FilesTouched populated by SaveStep.
//
// Regression test: resolveFilesTouched unconditionally falls back to transcript
// extraction, but the PostCommit call site must gate it on IsActive().
func TestPostCommit_IdleSession_NoTranscriptFallbackForCarryForward(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}

	// Create an IDLE session with checkpoint
	sessionID := "idle-transcript-guard"
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	// Clear FilesTouched to simulate the edge case
	state.FilesTouched = nil
	// Set transcript info so transcript extraction WOULD find files if called
	state.AgentType = agent.AgentTypeClaudeCode
	transcriptPath := filepath.Join(dir, "idle-transcript.jsonl")
	transcript := `{"type":"user","message":{"content":"create file"}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":"` + filepath.Join(dir, "test.txt") + `","content":"committed"}}]}}
`
	require.NoError(t, os.WriteFile(transcriptPath, []byte(transcript), 0o644))
	state.TranscriptPath = transcriptPath
	state.CheckpointTranscriptStart = 0
	require.NoError(t, s.saveSessionState(context.Background(), state))

	originalStepCount := state.StepCount

	// Commit the file the transcript references — if transcript extraction
	// ran, it would find overlap and trigger condensation
	wt, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "test.txt"), []byte("committed"), 0o644))
	_, err = wt.Add("test.txt")
	require.NoError(t, err)

	cpID := "a1a2a3a4a5a6"
	recordStampedTrailer(context.Background(), id.MustCheckpointID(cpID))
	commitMsg := "commit test.txt\n\n" + trailers.CheckpointTrailerKey + ": " + cpID + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify: IDLE session was NOT condensed (transcript fallback was skipped)
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, originalStepCount, state.StepCount,
		"IDLE session should NOT be condensed via transcript fallback — only ACTIVE sessions get transcript extraction for carry-forward")
}

// TestPostCommit_NonActiveSession_SkipsSentinelWait is a regression test verifying
// that PostCommit for an IDLE or ENDED session with AgentType=ClaudeCode and a
// TranscriptPath completes quickly without hitting the 3s sentinel timeout in
// PrepareTranscript. Both IDLE and ENDED sessions should skip the sentinel wait
// since their transcripts are already fully flushed.
//
// Before the fix, the transcript extraction functions called PrepareTranscript
// unconditionally, which triggered waitForTranscriptFlush (3s timeout) even for
// idle/ended sessions where the transcript was already fully flushed.
//
// After the fix, PrepareTranscript is only called when state.Phase.IsActive().
func TestPostCommit_NonActiveSession_SkipsSentinelWait(t *testing.T) {
	tests := []struct {
		name         string
		phase        session.Phase
		setEndedAt   bool
		sessionID    string
		commitTrlSHA string
	}{
		{"idle", session.PhaseIdle, false, "test-idle-skip-sentinel", "a1a2a3a4a5a6"},
		{"ended", session.PhaseEnded, true, "test-ended-skip-sentinel", "e1e2e3e4e5e6"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupGitRepo(t)
			t.Chdir(dir)

			repo, err := git.PlainOpen(dir)
			require.NoError(t, err)

			s := &ManualCommitStrategy{}

			// Initialize session and save a checkpoint
			setupSessionWithCheckpoint(t, s, repo, dir, tt.sessionID)

			// Set phase, AgentType=ClaudeCode, and TranscriptPath. Without
			// TranscriptPath the PrepareTranscript code path is never reached;
			// without AgentType=ClaudeCode the sentinel wait is not triggered.
			state, err := s.loadSessionState(context.Background(), tt.sessionID)
			require.NoError(t, err)
			state.Phase = tt.phase
			if tt.setEndedAt {
				now := time.Now()
				state.EndedAt = &now
			} else {
				state.LastInteractionTime = nil
			}
			state.FilesTouched = []string{"test.txt"}
			state.AgentType = agent.AgentTypeClaudeCode

			// Create a transcript file so PrepareTranscript would be triggered if not guarded
			transcriptFile := filepath.Join(dir, ".entire", "transcript-"+tt.sessionID+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(transcriptFile), 0o755))
			require.NoError(t, os.WriteFile(transcriptFile, []byte(`{"type":"human"}`+"\n"), 0o644))
			state.TranscriptPath = transcriptFile

			require.NoError(t, s.saveSessionState(context.Background(), state))

			// Create a commit WITH the Entire-Checkpoint trailer
			commitWithCheckpointTrailer(t, repo, dir, tt.commitTrlSHA)

			// Time PostCommit — before the fix this would take ~3s+ due to sentinel timeout.
			// Normal PostCommit for these tests runs in <500ms (git operations only).
			start := time.Now()
			err = s.PostCommit(context.Background())
			elapsed := time.Since(start)
			require.NoError(t, err)

			// Assert it completes well under the 3s sentinel timeout.
			assert.Less(t, elapsed, 2*time.Second,
				"%s session PostCommit should skip sentinel wait and complete in <2s, took %v", tt.name, elapsed)

			// Verify condensation still happened correctly
			sessionsRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
			require.NoError(t, err, "entire/checkpoints/v1 branch should exist after condensation")
			assert.NotNil(t, sessionsRef)
		})
	}
}

// TestPostCommit_EndedSession_SetsFullyCondensed verifies that an ENDED session
// is marked FullyCondensed after condensation when no carry-forward files remain.
func TestPostCommit_EndedSession_SetsFullyCondensed(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-ended-fully-condensed"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ENDED with files touched (the committed file matches the recorded hash)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// Create a commit that includes test.txt — this commits the only touched file,
	// so carry-forward will be empty afterward.
	commitWithCheckpointTrailer(t, repo, dir, "fc01fc01fc01")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify FullyCondensed is set
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.True(t, state.FullyCondensed,
		"ENDED session with no carry-forward should be marked FullyCondensed")
	assert.Equal(t, session.PhaseEnded, state.Phase)
	assert.Empty(t, state.FilesTouched,
		"FilesTouched should be empty after all files were committed")
}

// TestPostCommit_FullyCondensedEndedSession_SkippedOnNextCommit verifies that
// a FullyCondensed ENDED session is skipped entirely on subsequent commits,
// avoiding redundant content checks and condensation attempts.
func TestPostCommit_FullyCondensedEndedSession_SkippedOnNextCommit(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-skip-fully-condensed"

	// Initialize session and save a checkpoint
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	// Set phase to ENDED with files touched
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = []string{"test.txt"}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// First commit — condenses the ENDED session and marks it FullyCondensed
	commitWithCheckpointTrailer(t, repo, dir, "fc02fc02fc02")
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify it's now fully condensed
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.True(t, state.FullyCondensed)

	// Record the LastCheckpointID — this should persist (the reason the session exists)
	lastCPID := state.LastCheckpointID

	// Second commit — the fully-condensed session should be skipped entirely.
	// Create a new file so there's something to commit.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("other"), 0o644))
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("other.txt")
	require.NoError(t, err)
	recordStampedTrailer(context.Background(), id.MustCheckpointID("fc03fc03fc03"))
	commitMsg := "second commit\n\n" + trailers.CheckpointTrailerKey + ": fc03fc03fc03\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test",
			Email: "test@test.com",
			When:  time.Now(),
		},
	})
	require.NoError(t, err)

	// Run PostCommit again
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify state is unchanged — the session was skipped, not re-processed
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.True(t, state.FullyCondensed,
		"FullyCondensed should still be true after being skipped")
	assert.Equal(t, session.PhaseEnded, state.Phase)
	assert.Equal(t, lastCPID, state.LastCheckpointID,
		"LastCheckpointID should be preserved across skipped commits")
}

// TestPostCommit_NonEndedSession_NotMarkedFullyCondensed verifies that ACTIVE
// and IDLE sessions are never marked FullyCondensed, even when condensed with
// no carry-forward. Only ENDED sessions get the flag.
func TestPostCommit_NonEndedSession_NotMarkedFullyCondensed(t *testing.T) {
	for _, phase := range []session.Phase{session.PhaseActive, session.PhaseIdle} {
		t.Run(string(phase), func(t *testing.T) {
			dir := setupGitRepo(t)
			t.Chdir(dir)

			repo, err := git.PlainOpen(dir)
			require.NoError(t, err)

			s := &ManualCommitStrategy{}
			sessionID := "test-postcommit-" + string(phase) + "-not-fully-condensed"

			// Initialize session and save a checkpoint
			setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

			state, err := s.loadSessionState(context.Background(), sessionID)
			require.NoError(t, err)
			state.Phase = phase
			state.FilesTouched = []string{"test.txt"}
			require.NoError(t, s.saveSessionState(context.Background(), state))

			// Commit the file
			commitWithCheckpointTrailer(t, repo, dir, "fc04fc04fc04")

			// Run PostCommit
			err = s.PostCommit(context.Background())
			require.NoError(t, err)

			// Verify FullyCondensed is NOT set
			state, err = s.loadSessionState(context.Background(), sessionID)
			require.NoError(t, err)
			assert.False(t, state.FullyCondensed,
				"%s sessions must never be marked FullyCondensed", phase)
		})
	}
}

// TestPostCommit_ActiveSession_DifferentFilesThanCommit_ShouldCondense verifies
// that when an ACTIVE session's Turn 1 touched file A (e.g., a cache file) but
// Turn 2 commits different files B and C, condensation still happens.
//
// This is a regression test for the bug where shouldCondenseWithOverlapCheck
// incorrectly skipped condensation because filesTouchedBefore (from Turn 1)
// didn't overlap with the committed files (from Turn 2). ACTIVE sessions with a
// recent LastInteractionTime should condense when hasNew is true — the overlap
// check is only meaningful for IDLE/ENDED sessions and stale ACTIVE sessions.
func TestPostCommit_ActiveSession_DifferentFilesThanCommit_ShouldCondense(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-active-different-files"

	// --- Turn 1: Save checkpoint touching a cache file (not what will be committed) ---
	// Write the cache file so SaveStep can snapshot it
	cacheFile := filepath.Join(dir, ".gitstats_cache.sqlite3")
	require.NoError(t, os.WriteFile(cacheFile, []byte("cache data"), 0o644))

	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	transcript := `{"type":"human","message":{"content":"analyze git stats"}}
{"type":"assistant","message":{"content":"analyzing stats, creating cache"}}
`
	require.NoError(t, os.WriteFile(
		filepath.Join(metadataDirAbs, paths.TranscriptFileName),
		[]byte(transcript), 0o644))

	err = s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{".gitstats_cache.sqlite3"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint: cache created",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	// Set phase to ACTIVE (agent mid-turn) with recent interaction
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseActive
	// FilesTouched reflects Turn 1's cache file — NOT the files about to be committed
	state.FilesTouched = []string{".gitstats_cache.sqlite3"}
	now := time.Now()
	state.LastInteractionTime = &now
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// --- Turn 2: Agent commits DIFFERENT files (README.md, org_commit_activity.py) ---
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Git Stats"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "org_commit_activity.py"), []byte("print('hello')"), 0o644))

	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("README.md")
	require.NoError(t, err)
	_, err = wt.Add("org_commit_activity.py")
	require.NoError(t, err)

	cpID := "d1d2d3d4d5d6"
	recordStampedTrailer(context.Background(), id.MustCheckpointID(cpID))
	commitMsg := "Add git stats tools\n\n" + trailers.CheckpointTrailerKey + ": " + cpID + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	// --- Run PostCommit ---
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// --- Verify condensation happened ---
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)

	// StepCount should be 1 because carry-forward created a new checkpoint for
	// .gitstats_cache.sqlite3 which was NOT committed (remaining agent work)
	assert.Equal(t, 1, state.StepCount,
		"ACTIVE session StepCount should be 1 (carry-forward for uncommitted cache file)")

	// Phase stays ACTIVE
	assert.Equal(t, session.PhaseActive, state.Phase,
		"ACTIVE session should stay ACTIVE after condensation")

	// entire/checkpoints/v1 branch should exist
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err,
		"entire/checkpoints/v1 should exist — ACTIVE session with different files must still condense")
}

// TestPostCommit_EmptyEndedSession_MarkedFullyCondensed verifies that an ENDED
// session with no FilesTouched and no new content (hasNew=false) is marked
// FullyCondensed on the next PostCommit. Without this, empty ENDED sessions
// go through HandleDiscardIfNoFiles (which is a no-op for ENDED) and are
// iterated on every future PostCommit forever.
func TestPostCommit_EmptyEndedSession_MarkedFullyCondensed(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}

	// We need a real session with BaseCommit/WorktreeID to pass PostCommit's
	// session iteration. Use setupSessionWithCheckpoint to create the plumbing,
	// then create a separate empty ENDED session sharing the same base commit.
	helperSessionID := "helper-session"
	setupSessionWithCheckpoint(t, s, repo, dir, helperSessionID)

	helperState, err := s.loadSessionState(context.Background(), helperSessionID)
	require.NoError(t, err)

	// Create the empty ENDED session — no files, no steps. It was condensed
	// once before (LastCheckpointID), which is what keeps listing from
	// clearing it as an orphan, so PostCommit iterates it.
	emptySessionID := "empty-ended-session"
	endedAt := time.Now().Add(-2 * time.Hour)
	emptyState := &SessionState{
		SessionID:        emptySessionID,
		BaseCommit:       helperState.BaseCommit,
		WorktreePath:     helperState.WorktreePath,
		WorktreeID:       helperState.WorktreeID,
		StartedAt:        time.Now().Add(-3 * time.Hour),
		Phase:            session.PhaseEnded,
		EndedAt:          &endedAt,
		FilesTouched:     nil,
		StepCount:        0,
		LastCheckpointID: "a1b2c3d4e5f6",
	}
	require.NoError(t, s.saveSessionState(context.Background(), emptyState))

	// Create a commit with checkpoint trailer
	commitWithCheckpointTrailer(t, repo, dir, "e1e2e3e4e5e6")

	// Run PostCommit
	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	// Verify: empty ENDED session should be marked FullyCondensed
	state, err := s.loadSessionState(context.Background(), emptySessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.True(t, state.FullyCondensed,
		"ENDED session with no files and no new content should be marked FullyCondensed")
	assert.Equal(t, session.PhaseEnded, state.Phase,
		"Phase should stay ENDED")
}

// TestPostCommit_WarnStaleEndedSessions_AfterProcessing verifies that the
// warning is emitted only for sessions that remain stale AFTER the current
// commit is processed.
// Uses t.Chdir — do NOT add t.Parallel().
func TestPostCommit_WarnStaleEndedSessions_AfterProcessing(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	type sessionFile struct {
		sessionID string
		fileName  string
	}
	sessionFiles := []sessionFile{
		{"ended-a", "stale-a.txt"},
		{"ended-b", "stale-b.txt"},
		{"ended-c", "stale-c.txt"},
	}

	filesToCommit := make([]string, 0, len(sessionFiles))
	for _, sf := range sessionFiles {
		setupSessionWithCheckpointAndFile(t, s, dir, sf.sessionID, sf.fileName)

		state, loadErr := s.loadSessionState(context.Background(), sf.sessionID)
		require.NoError(t, loadErr)
		now := time.Now()
		state.Phase = session.PhaseEnded
		state.EndedAt = &now
		state.FilesTouched = []string{sf.fileName}
		require.NoError(t, s.saveSessionState(context.Background(), state))

		filesToCommit = append(filesToCommit, sf.fileName)
	}

	commitFilesWithTrailer(t, repo, dir, "abc123def456", filesToCommit...)

	// Capture warning output via the injectable stderrWriter instead of
	// mutating the process-global os.Stderr.
	var buf bytes.Buffer
	oldWriter := stderrWriter
	stderrWriter = &buf
	defer func() { stderrWriter = oldWriter }()

	err = s.PostCommit(context.Background())
	require.NoError(t, err)

	assert.NotContains(t, buf.String(), "entire doctor",
		"warning should be suppressed when this commit already condensed the stale ended sessions")
}

// TestWarnStaleEndedSessions_RateLimit verifies the 24h sentinel file gate.
// Uses t.Chdir — do NOT add t.Parallel().
func TestWarnStaleEndedSessions_RateLimit(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()

	var buf bytes.Buffer
	seen := func(line string) bool {
		buf.WriteString(line)
		return true
	}

	// First call: no sentinel file → the warning is shown
	warnStaleEndedSessionsTo(ctx, 5, seen)
	assert.Contains(t, buf.String(), "entire doctor")

	// Sentinel file now exists with current mtime → second call suppressed
	buf.Reset()
	warnStaleEndedSessionsTo(ctx, 5, seen)
	assert.Empty(t, buf.String(), "second call within window must be suppressed")

	// Backdate sentinel file by 25h → call should warn again
	commonDir, err := GetGitCommonDir(ctx)
	require.NoError(t, err)
	warnFile := filepath.Join(commonDir, session.SessionStateDirName, staleEndedSessionWarnFile)
	past := time.Now().Add(-25 * time.Hour)
	require.NoError(t, os.Chtimes(warnFile, past, past))

	buf.Reset()
	warnStaleEndedSessionsTo(ctx, 5, seen)
	assert.Contains(t, buf.String(), "entire doctor")
}

// A warning nobody saw (an agent's commit, where git discards hook output)
// must not start the 24h window, or it silences the warning for the person
// who commits next.
// Uses t.Chdir — do NOT add t.Parallel().
func TestWarnStaleEndedSessions_UnseenWarningDoesNotStartTheWindow(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()

	warnStaleEndedSessionsTo(ctx, 5, func(string) bool { return false })

	var buf bytes.Buffer
	warnStaleEndedSessionsTo(ctx, 5, func(line string) bool {
		buf.WriteString(line)
		return true
	})
	assert.Contains(t, buf.String(), "entire doctor")
}

// TestPostCommit_TaskRecordCondensationScope pins both sides of
// idleWithLiveTaskRecord's overlap-check bypass. Idle+fresh is the incident fix: a
// background subagent commits its own work mid-task, so the session never picks
// up the FilesTouched overlap a non-active session normally needs, and only the
// bypass lets the condensation run and materialize the record's
// transcript-so-far under the checkpoint's tasks/ subtree — proving the trailer
// resolves to something real. Ended+lingering is the scoping regression: a
// crashed ENDED session can carry a stale record indefinitely, and an earlier
// bypass keyed only on "has a record" condensed a later, unrelated human commit
// into it.
func TestPostCommit_TaskRecordCondensationScope(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, s *ManualCommitStrategy, repo *git.Repository, dir string)
	}{
		{
			name: "IdleSessionWithTaskRecord_CondensesMaterializedContent",
			run:  runIdleTaskRecordCondenses,
		},
		{
			name: "EndedSessionWithLingeringRecord_UnrelatedCommitNotCondensed",
			run:  runEndedLingeringRecordNotCondensed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupGitRepo(t)
			t.Chdir(dir)
			repo, err := git.PlainOpen(dir)
			require.NoError(t, err)
			tt.run(t, &ManualCommitStrategy{}, repo, dir)
		})
	}
}

func runIdleTaskRecordCondenses(t *testing.T, s *ManualCommitStrategy, repo *git.Repository, dir string) {
	t.Helper()
	const (
		sessionID = "test-postcommit-idle-record"
		toolUseID = "toolu_idlerecord1"
		agentID   = "agent-idlerecord1"
	)

	worktreePath, err := paths.WorktreeRoot(context.Background())
	require.NoError(t, err)
	worktreeID, err := paths.GetWorktreeID(worktreePath)
	require.NoError(t, err)
	head, err := repo.Head()
	require.NoError(t, err)

	transcriptDir := t.TempDir()
	mainTranscriptPath := filepath.Join(transcriptDir, "main.jsonl")
	require.NoError(t, os.WriteFile(mainTranscriptPath, []byte(`{"type":"human","message":{"content":"work in background"}}`+"\n"), 0o644))
	subagentTranscriptPath := filepath.Join(transcriptDir, "agent-"+agentID+".jsonl")
	require.NoError(t, os.WriteFile(subagentTranscriptPath, []byte(`{"role":"assistant","content":"background widget progress"}`+"\n"), 0o644))

	now := time.Now()
	state := &SessionState{
		SessionID:      sessionID,
		BaseCommit:     head.Hash().String(),
		WorktreePath:   worktreePath,
		WorktreeID:     worktreeID,
		StartedAt:      now,
		Phase:          session.PhaseIdle,
		AgentType:      agent.AgentTypeClaudeCode,
		TranscriptPath: mainTranscriptPath,
		TaskRecords: []session.TaskRecord{
			{ToolUseID: toolUseID, AgentID: agentID, StartedAt: now, SubagentType: "dev", TaskDescription: "background widget work", DeclaredTranscriptPath: subagentTranscriptPath},
		},
	}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	// The subagent's own commit: the file it wrote, landing in HEAD alongside
	// the Entire-Checkpoint trailer tryAgentCommitFastPath would have added.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "widget.txt"), []byte("written by background subagent"), 0o644))
	commitFilesWithTrailer(t, repo, dir, "a1a1a1a1a1a1", "widget.txt")

	require.NoError(t, s.PostCommit(context.Background()))

	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err, "entire/checkpoints/v1 branch should exist after condensing the idle+record session")

	jsonlContent, ok := checkpointTaskFile(t, repo, id.MustCheckpointID("a1a1a1a1a1a1"), "tasks/"+toolUseID+"/agent-"+agentID+".jsonl")
	require.True(t, ok, "the condensed checkpoint must materialize the task record's transcript under tasks/")
	assert.Contains(t, jsonlContent, "background widget progress")
}

func runEndedLingeringRecordNotCondensed(t *testing.T, s *ManualCommitStrategy, repo *git.Repository, dir string) {
	t.Helper()
	const sessionID = "test-postcommit-ended-lingering-record"

	// Real earlier work: test.txt modified at a recorded turn end.
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = []string{"test.txt"}
	// A record left behind by a crashed agent: never completed by a real
	// SubagentStop/SessionEnd capture, still here though the session is ENDED.
	state.TaskRecords = []session.TaskRecord{
		{ToolUseID: "toolu_crashed1", AgentID: "agent-crashed1", StartedAt: now},
	}
	require.NoError(t, s.saveSessionState(context.Background(), state))

	originalBaseCommit := state.BaseCommit

	// A later, completely unrelated human commit: a new file, test.txt
	// untouched. It carries a trailer so PostCommit's no-trailer early bail
	// doesn't short-circuit before ever reaching the overlap check.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other-work.txt"), []byte("unrelated work"), 0o644))
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("other-work.txt")
	require.NoError(t, err)
	cpID := id.MustCheckpointID("c1c1c1c1c1c1")
	recordStampedTrailer(context.Background(), cpID)
	commitMsg := "unrelated human commit\n\n" + trailers.CheckpointTrailerKey + ": " + cpID.String() + "\n"
	_, err = wt.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	require.NoError(t, s.PostCommit(context.Background()))

	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.Error(t, err, "an unrelated commit must not condense a stale ended session's lingering record")

	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, originalBaseCommit, state.BaseCommit,
		"BaseCommit must not move for an ended session on an unrelated commit")
	assert.Len(t, state.TaskRecords, 1,
		"the lingering record must remain untouched by an unrelated commit")
}

// TestPostCommit_BeforeCondenseSeesTheCondensedSessions pins that the
// before-condense hook runs for exactly the sessions PostCommit links to the
// commit, before they are condensed, and not at all for a commit without a
// trailer. The cli's Codex refresh relies on it to reconcile child records in
// the same set PostCommit stores.
func TestPostCommit_BeforeCondenseSeesTheCondensedSessions(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	sessionID := "test-postcommit-before-condense"
	setupSessionWithCheckpoint(t, s, repo, dir, sessionID)

	var seen [][]string
	SetBeforeCondense(func(_ context.Context, sessions []*SessionState) bool {
		var ids []string
		for _, st := range sessions {
			ids = append(ids, st.SessionID)
		}
		seen = append(seen, ids)
		return false
	})
	t.Cleanup(func() { SetBeforeCondense(nil) })

	commitWithCheckpointTrailer(t, repo, dir, "b1c2d3e4f5a6")
	require.NoError(t, s.PostCommit(context.Background()))
	require.Equal(t, [][]string{{sessionID}}, seen, "the hook must see the session about to be condensed")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("no trailer"), 0o644))
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("plain.txt")
	require.NoError(t, err)
	_, err = wt.Commit("plain commit", &git.CommitOptions{Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()}})
	require.NoError(t, err)
	require.NoError(t, s.PostCommit(context.Background()))
	require.Len(t, seen, 1, "a commit without a trailer condenses nothing, so the hook must not run")
}

// Every session that owns a refused checkpoint fails on it in the same commit;
// the person needs the notice once per commit, not once per session.
// Swaps stderrWriter — do NOT add t.Parallel().
func TestNoticeLegacyDiverged_OncePerCommit(t *testing.T) {
	var buf bytes.Buffer
	oldWriter := stderrWriter
	stderrWriter = &buf
	defer func() { stderrWriter = oldWriter }()
	cid := id.MustCheckpointID("a1b2c3d4e5f6")

	commit := withLegacyDivergedNotice(context.Background())
	noticeLegacyDiverged(commit, cid)
	noticeLegacyDiverged(commit, cid)
	assert.Equal(t, 1, strings.Count(buf.String(), "[entire] Checkpoint a1b2c3d4e5f6 was not saved."))

	noticeLegacyDiverged(withLegacyDivergedNotice(context.Background()), cid)
	assert.Equal(t, 2, strings.Count(buf.String(), "[entire] Checkpoint a1b2c3d4e5f6 was not saved."), "the next commit says it again")
}
