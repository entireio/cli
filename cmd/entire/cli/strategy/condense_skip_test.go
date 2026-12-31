package strategy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests in this file use t.Chdir (process-global state),
// so they cannot use t.Parallel().

func TestCondenseSession_SkipsWhenNoTranscriptAndNoFiles(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	checkpointID := id.MustCheckpointID("a1b2c3d4e5f6")

	// Create a session with no transcript path and no files touched
	state := &SessionState{
		SessionID:  "test-skip-session",
		AgentType:  "Codex",
		BaseCommit: getHeadHash(t, repo),
		Phase:      session.PhaseActive,
	}

	result, err := s.CondenseSession(context.Background(), repo, checkpointID, state, nil)
	require.NoError(t, err)
	assert.True(t, result.Skipped, "should skip when no transcript and no files")
	assert.Equal(t, checkpointID, result.CheckpointID)
	assert.Equal(t, "test-skip-session", result.SessionID)
}

// Regression test: empty sessions must be skipped even when committedFiles is
// non-empty. Before the fix, filterFilesTouched's fallback assigned all committed
// files to sessions with empty FilesTouched, which made the skip gate think the
// session had meaningful data (checkpoint 12a9a7e2ffbe).
func TestCondenseSession_SkipsEmptySessionEvenWithCommittedFiles(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	checkpointID := id.MustCheckpointID("b2c3d4e5f6a1")

	// Session with no transcript path, no steps, no FilesTouched (empty Codex companion)
	state := &SessionState{
		SessionID:  "empty-codex-with-committed-files",
		AgentType:  "Codex",
		BaseCommit: getHeadHash(t, repo),
		Phase:      session.PhaseActive,
	}

	// Non-nil committedFiles simulates PostCommit passing the committed file set.
	// Before the fix, filterFilesTouched's fallback would assign these to the
	// session, defeating the skip gate.
	committedFiles := map[string]struct{}{
		"cmd/entire/cli/strategy/manual_commit_condensation.go": {},
	}

	result, err := s.CondenseSession(context.Background(), repo, checkpointID, state, committedFiles)
	require.NoError(t, err)
	assert.True(t, result.Skipped, "should skip empty session even when committedFiles is non-empty")
}

func TestCondenseSession_DoesNotSkipWhenFilesTouchedButNoTranscript(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	s := &ManualCommitStrategy{}
	checkpointID := id.MustCheckpointID("c3d4e5f6a1b2")

	// Modify and commit a file so committedFiles has content
	testFile := filepath.Join(dir, "test.txt")
	require.NoError(t, os.WriteFile(testFile, []byte("modified"), 0o644))
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("test.txt")
	require.NoError(t, err)
	commitHash, err := wt.Commit("modify test.txt", &git.CommitOptions{})
	require.NoError(t, err)

	state := &SessionState{
		SessionID:    "test-files-no-transcript",
		AgentType:    "Claude Code",
		BaseCommit:   commitHash.String(),
		Phase:        session.PhaseActive,
		FilesTouched: []string{"test.txt"},
	}

	committedFiles := map[string]struct{}{"test.txt": {}}
	result, err := s.CondenseSession(context.Background(), repo, checkpointID, state, committedFiles)
	require.NoError(t, err)
	assert.False(t, result.Skipped, "should not skip when files are touched even without transcript")
}

// Regression: a session whose tracked files don't overlap with this commit AND
// whose transcript is dropped by redaction (malformed JSONL) must be skipped
// instead of writing a metadata-only stub. The pre-redaction skip gate cannot
// catch this combination because both Transcript and FilesTouched are non-empty
// before the filter and redaction run.
func TestCondenseSession_SkipsWhenNoOverlapAndRedactionFails(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	// Commit a file so committedFiles is non-empty.
	committedTestFile := filepath.Join(dir, "committed.txt")
	require.NoError(t, os.WriteFile(committedTestFile, []byte("committed change"), 0o644))
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("committed.txt")
	require.NoError(t, err)
	commitHash, err := wt.Commit("modify committed.txt", &git.CommitOptions{})
	require.NoError(t, err)

	// Session tracks an UNRELATED file so the intersect in filterFilesTouched
	// produces an empty result. Transcript is readable so the pre-redaction
	// skip gate won't fire.
	sessionID := "redaction-failure-no-overlap"
	transcriptPath := filepath.Join(dir, "fake-rollout.jsonl")
	require.NoError(t, os.WriteFile(transcriptPath, []byte(`{"any":"jsonl line"}`+"\n"), 0o644))

	state := &SessionState{
		SessionID:      sessionID,
		AgentType:      "Codex",
		BaseCommit:     commitHash.String(),
		Phase:          session.PhaseActive,
		TranscriptPath: transcriptPath,
		FilesTouched:   []string{"unrelated.txt"}, // not in committedFiles
	}

	// Force the redactor to fail so redactedTranscript ends up empty.
	originalRedactor := redactSessionJSONLBytes
	redactSessionJSONLBytes = func(_ context.Context, _ []byte) (redact.RedactedBytes, error) {
		return redact.RedactedBytes{}, errors.New("simulated redaction failure")
	}
	t.Cleanup(func() { redactSessionJSONLBytes = originalRedactor })

	s := &ManualCommitStrategy{}
	checkpointID := id.MustCheckpointID("d4e5f6a1b2c3")
	committedFiles := map[string]struct{}{"committed.txt": {}}

	result, err := s.CondenseSession(context.Background(), repo, checkpointID, state, committedFiles)
	require.NoError(t, err)
	assert.True(t, result.Skipped, "should skip when no file overlap AND redaction drops transcript")
}

// filterFilesTouched should still apply the all-committed-files fallback for a
// legitimate mid-turn commit where the session has run SaveStep before but
// hasn't recorded files for the current turn yet (StepCount > 0 is the
// evidence-of-work signal).
func TestFilterFilesTouched_AppliesFallbackForMidTurnCommit(t *testing.T) {
	t.Parallel()

	sessionData := &ExtractedSessionData{
		Transcript:   nil,
		FilesTouched: nil,
	}
	state := &SessionState{
		SessionID: "mid-turn",
		StepCount: 2, // prior SaveStep evidence
	}
	committedFiles := map[string]struct{}{
		"app/foo.go":       {},
		".entire/internal": {},
		"app/bar.go":       {},
	}

	filterFilesTouched(sessionData, committedFiles, state, nil)

	require.ElementsMatch(t, []string{"app/foo.go", "app/bar.go"}, sessionData.FilesTouched,
		"should fall back to committed files (excluding .entire/) when session has SaveStep evidence")
}

// A first-turn mid-session commit can happen before SaveStep records the
// touched files. In that case StepCount==0 but we have a non-empty transcript,
// which is enough evidence to apply the committed-files fallback. This is the
// happy-path case for the fallback (e.g. Claude Code mid-turn user commits).
func TestFilterFilesTouched_AppliesFallbackWithTranscriptEvidence(t *testing.T) {
	t.Parallel()

	sessionData := &ExtractedSessionData{
		Transcript:   []byte(`{"role":"user","content":"hi"}` + "\n"),
		FilesTouched: nil,
	}
	state := &SessionState{
		SessionID: "first-turn",
		StepCount: 0,
	}
	committedFiles := map[string]struct{}{"app/foo.go": {}}

	filterFilesTouched(sessionData, committedFiles, state, nil)

	require.Equal(t, []string{"app/foo.go"}, sessionData.FilesTouched,
		"should fall back when transcript is non-empty even without StepCount")
}

// filterFilesTouched must NOT apply the fallback when there is no evidence the
// session did anything (no transcript, no prior SaveStep). This is the bug
// scenario that produced false attribution to ephemeral Codex sessions.
func TestFilterFilesTouched_SkipsFallbackWithoutEvidence(t *testing.T) {
	t.Parallel()

	sessionData := &ExtractedSessionData{
		Transcript:   nil,
		FilesTouched: nil,
	}
	state := &SessionState{
		SessionID: "no-evidence",
		StepCount: 0,
	}
	committedFiles := map[string]struct{}{"app/foo.go": {}, "app/bar.go": {}}

	filterFilesTouched(sessionData, committedFiles, state, nil)

	assert.Empty(t, sessionData.FilesTouched,
		"must not attribute committed files to a session with no evidence of work")
}

// filterFilesTouched should still intersect when sessionData already has
// FilesTouched populated, regardless of evidence-of-work signals.
func TestFilterFilesTouched_IntersectsWhenFilesTouchedPopulated(t *testing.T) {
	t.Parallel()

	sessionData := &ExtractedSessionData{
		Transcript:   nil,
		FilesTouched: []string{"app/foo.go", "app/bar.go", "app/unrelated.go"},
	}
	state := &SessionState{
		SessionID: "intersect-case",
		StepCount: 0, // no evidence of work, but FilesTouched is populated
	}
	committedFiles := map[string]struct{}{"app/foo.go": {}, "app/bar.go": {}}

	filterFilesTouched(sessionData, committedFiles, state, nil)

	require.ElementsMatch(t, []string{"app/foo.go", "app/bar.go"}, sessionData.FilesTouched,
		"should intersect existing FilesTouched with committedFiles")
}

func TestCondenseSessionByID_SkippedPreservesState(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}
	sessionID := "test-byid-skip"

	// Create a metadata dir with NO transcript (empty dir)
	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	// Write a dummy file so SaveStep has something to record
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dummy.txt"), []byte("x"), 0o644))

	// SaveStep records a turn-end step (so CondenseSessionByID sees pending
	// work), but there's no transcript in the metadata dir.
	err := s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{"dummy.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint without transcript",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	// Clear FilesTouched so the skip gate fires (no transcript + no files = skip)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	state.FilesTouched = nil
	require.NoError(t, s.saveSessionState(context.Background(), state))
	originalStepCount := state.StepCount

	// CondenseSessionByID should return nil (no error) and mark fully condensed
	err = s.CondenseSessionByID(context.Background(), sessionID)
	require.NoError(t, err)

	// State should be marked FullyCondensed so doctor doesn't retry
	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state, "session state should still exist after skipped condensation")
	assert.True(t, state.FullyCondensed, "should be marked FullyCondensed when condensation is skipped")
	assert.Equal(t, originalStepCount, state.StepCount, "StepCount should be preserved when condensation is skipped")
	assert.Equal(t, session.PhaseIdle, state.Phase, "Phase should be preserved when condensation is skipped")
}

// Condense-by-ID clears a state with nothing pending, but not one that lists
// checkpoints: without it the session's next checkpoint would record itself as
// the first. Only the reservation the condense made goes.
func TestCondenseSessionByID_NoPendingWorkKeepsCheckpointHistory(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}
	ctx := context.Background()
	listed := []id.CheckpointID{id.MustCheckpointID("0123456789ab"), id.MustCheckpointID("123456789abc")}
	require.NoError(t, s.saveSessionState(ctx, &SessionState{
		SessionID:     "test-byid-history",
		BaseCommit:    "abc1234",
		StartedAt:     time.Now(),
		Phase:         session.PhaseEnded,
		CheckpointIDs: listed,
	}))

	require.NoError(t, s.CondenseSessionByID(ctx, "test-byid-history"))

	state, err := s.loadSessionState(ctx, "test-byid-history")
	require.NoError(t, err)
	require.NotNil(t, state, "a state with a checkpoint history was cleared")
	assert.Equal(t, listed, state.CheckpointIDs)
	assert.Nil(t, state.CondensationAttempt, "the reservation must not outlive the condense")
	assert.True(t, state.FullyCondensed)
}

func TestCondenseAndMarkFullyCondensed_SkippedMarksFullyCondensed(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}
	sessionID := "test-eager-skip"

	// Create a metadata dir with NO transcript
	metadataDir := ".entire/metadata/" + sessionID
	metadataDirAbs := filepath.Join(dir, metadataDir)
	require.NoError(t, os.MkdirAll(metadataDirAbs, 0o755))

	// Write a dummy file so SaveStep has something to record
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dummy.txt"), []byte("x"), 0o644))

	// SaveStep records a turn-end step
	err := s.SaveStep(context.Background(), StepContext{
		SessionID:     sessionID,
		ModifiedFiles: []string{},
		NewFiles:      []string{"dummy.txt"},
		DeletedFiles:  []string{},
		MetadataDir:   metadataDir,
		CommitMessage: "Checkpoint without transcript",
		AuthorName:    "Test",
		AuthorEmail:   "test@test.com",
	})
	require.NoError(t, err)

	// Set phase to ENDED with no files (skip gate: no transcript + no files = skip)
	state, err := s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	now := time.Now()
	state.Phase = session.PhaseEnded
	state.EndedAt = &now
	state.FilesTouched = nil
	require.NoError(t, s.saveSessionState(context.Background(), state))

	err = s.CondenseAndMarkFullyCondensed(context.Background(), sessionID)
	require.NoError(t, err)

	state, err = s.loadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.True(t, state.FullyCondensed, "should be marked FullyCondensed when condensation is skipped")
	assert.Equal(t, session.PhaseEnded, state.Phase, "Phase should remain ENDED")
}

func TestTryAgentCommitFastPath_SkipsEmptySession(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}

	// Create a commit message file
	commitMsgFile := filepath.Join(dir, "COMMIT_EDITMSG")
	require.NoError(t, os.WriteFile(commitMsgFile, []byte("test commit\n"), 0o644))

	// Empty session: no transcript path, no files, no step count (Codex companion pattern)
	emptySession := &SessionState{
		SessionID: "empty-codex-session",
		AgentType: "Codex",
		Phase:     session.PhaseActive,
		// TranscriptPath: "" (not set by Codex hooks)
		// FilesTouched:   nil
		// StepCount:      0
	}

	// Fast path should NOT add a trailer for the empty session
	result := s.tryAgentCommitFastPath(context.Background(), commitMsgFile, []*SessionState{emptySession}, "message", nil)
	assert.False(t, result, "fast path should not fire for empty session")

	// Verify no trailer was added
	content, err := os.ReadFile(commitMsgFile)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "Entire-Checkpoint", "should not add trailer for empty session")
}

func TestTryAgentCommitFastPath_SkipsAntigravityWithUnflushedTranscript(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}

	commitMsgFile := filepath.Join(dir, "COMMIT_EDITMSG")
	require.NoError(t, os.WriteFile(commitMsgFile, []byte("test commit\n"), 0o644))

	// agy writes its transcript only after Stop: mid-turn the recorded path
	// points at a missing (or empty placeholder) file. With no tracked files
	// and no turn-end step, condensation degrades to an empty transcript and
	// the skip gate fires — a stamped trailer would dangle permanently.
	emptyTranscript := filepath.Join(dir, "transcript_full.jsonl")
	require.NoError(t, os.WriteFile(emptyTranscript, nil, 0o600))

	for name, path := range map[string]string{
		"missing transcript file": filepath.Join(dir, "does-not-exist.jsonl"),
		"empty transcript file":   emptyTranscript,
	} {
		agySession := &SessionState{
			SessionID:      "agy-midturn-" + name,
			AgentType:      agent.AgentTypeAntigravity,
			Phase:          session.PhaseActive,
			TranscriptPath: path,
		}
		result := s.tryAgentCommitFastPath(context.Background(), commitMsgFile, []*SessionState{agySession}, "message", nil)
		assert.False(t, result, "fast path must not fire for agy with %s", name)
	}

	content, err := os.ReadFile(commitMsgFile)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "Entire-Checkpoint", "no trailer for agy sessions condensation would skip")

	// Once the transcript has real content, the trailer is stamped as usual.
	populated := filepath.Join(dir, "transcript_populated.jsonl")
	require.NoError(t, os.WriteFile(populated, []byte(`{"type":"USER_INPUT","content":"hi"}`+"\n"), 0o600))
	agySession := &SessionState{
		SessionID:      "agy-midturn-populated",
		AgentType:      agent.AgentTypeAntigravity,
		Phase:          session.PhaseActive,
		TranscriptPath: populated,
	}
	result := s.tryAgentCommitFastPath(context.Background(), commitMsgFile, []*SessionState{agySession}, "message", nil)
	assert.True(t, result, "fast path should fire for agy with a flushed transcript")
	content, err = os.ReadFile(commitMsgFile)
	require.NoError(t, err)
	assert.Contains(t, string(content), "Entire-Checkpoint")
}

func TestTryAgentCommitFastPath_AcceptsSessionWithContent(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}

	commitMsgFile := filepath.Join(dir, "COMMIT_EDITMSG")
	require.NoError(t, os.WriteFile(commitMsgFile, []byte("test commit\n"), 0o644))

	// Session with content: has transcript path and step count
	contentSession := &SessionState{
		SessionID:      "claude-session",
		AgentType:      "Claude Code",
		Phase:          session.PhaseActive,
		TranscriptPath: "/some/path/to/transcript.jsonl",
		StepCount:      1,
	}

	result := s.tryAgentCommitFastPath(context.Background(), commitMsgFile, []*SessionState{contentSession}, "message", nil)
	assert.True(t, result, "fast path should fire for session with content")

	// Verify trailer was added
	content, err := os.ReadFile(commitMsgFile)
	require.NoError(t, err)
	assert.Contains(t, string(content), "Entire-Checkpoint", "should add trailer for session with content")
}

func TestTryAgentCommitFastPath_SkipsEmptyButAcceptsContentSession(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)

	s := &ManualCommitStrategy{}

	commitMsgFile := filepath.Join(dir, "COMMIT_EDITMSG")
	require.NoError(t, os.WriteFile(commitMsgFile, []byte("test commit\n"), 0o644))

	// Two sessions: empty Codex companion + Claude Code with content
	emptySession := &SessionState{
		SessionID: "empty-codex-session",
		AgentType: "Codex",
		Phase:     session.PhaseActive,
	}
	contentSession := &SessionState{
		SessionID:      "claude-session",
		AgentType:      "Claude Code",
		Phase:          session.PhaseActive,
		TranscriptPath: "/some/path/to/transcript.jsonl",
		StepCount:      1,
	}

	result := s.tryAgentCommitFastPath(context.Background(), commitMsgFile, []*SessionState{emptySession, contentSession}, "message", nil)
	assert.True(t, result, "fast path should fire for the content session")

	content, err := os.ReadFile(commitMsgFile)
	require.NoError(t, err)
	assert.Contains(t, string(content), "Entire-Checkpoint", "should add trailer from the content session")
}

// TestTryAgentCommitFastPath_IdleTaskRecordEligibility covers the idle+record
// eligibility regressions in one table: an IDLE session links only with a
// fresh in-flight task record (the incident fix — six of seven commits on a real
// subagent-driven branch went unlinked under the old ACTIVE-only gate), while
// no-record idle, completed-record, ENDED-with-record, and stale-record
// sessions all decline.
func TestTryAgentCommitFastPath_IdleTaskRecordEligibility(t *testing.T) {
	freshRecord := []session.TaskRecord{
		{ToolUseID: "toolu_01X", AgentID: "a123", StartedAt: time.Now()},
	}
	staleRecord := []session.TaskRecord{
		{ToolUseID: "toolu_01X", AgentID: "a123", StartedAt: time.Now().Add(-25 * time.Hour)},
	}
	completedRecord := []session.TaskRecord{
		{ToolUseID: "toolu_01X", AgentID: "a123", StartedAt: time.Now(), CompletedAt: time.Now()},
	}
	boundaryRecord := []session.TaskRecord{
		{ToolUseID: "toolu_01X", AgentID: "a123", StartedAt: time.Now().Add(-activeSessionInteractionThreshold)},
	}
	tests := []struct {
		name        string
		phase       session.Phase
		taskRecords []session.TaskRecord
		wantLinked  bool
	}{
		{
			// An idle session with a fresh task record must take the fast path.
			name:        "AcceptsIdleSessionWithTaskRecord",
			phase:       session.PhaseIdle,
			taskRecords: freshRecord,
			wantLinked:  true,
		},
		{
			// A completed subagent can no longer be the committer. Its files
			// reached FilesTouched at completion, so content detection links
			// the commit when it carries them; the fast path must not.
			name:        "DeclinesIdleSessionWithCompletedTaskRecord",
			phase:       session.PhaseIdle,
			taskRecords: completedRecord,
			wantLinked:  false,
		},
		{
			// An idle session with no records is an ordinary post-turn commit
			// and must stay unlinked.
			name:       "DeclinesIdleSessionWithoutTaskRecords",
			phase:      session.PhaseIdle,
			wantLinked: false,
		},
		{
			// An ENDED session's records belong to its own final condensation,
			// not this fast path.
			name:        "DeclinesEndedSessionWithTaskRecord",
			phase:       session.PhaseEnded,
			taskRecords: freshRecord,
			wantLinked:  false,
		},
		{
			// A record older than idleWithLiveTaskRecord's 24h freshness bound
			// must not confer linkage forever.
			name:        "DeclinesIdleSessionWithStaleTaskRecord",
			phase:       session.PhaseIdle,
			taskRecords: staleRecord,
			wantLinked:  false,
		},
		{
			// The bound is exclusive: a record exactly at 24h is already out.
			name:        "DeclinesIdleSessionAtFreshnessBoundary",
			phase:       session.PhaseIdle,
			taskRecords: boundaryRecord,
			wantLinked:  false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupGitRepo(t)
			t.Chdir(dir)

			s := &ManualCommitStrategy{}
			commitMsgFile := filepath.Join(dir, "COMMIT_EDITMSG")
			require.NoError(t, os.WriteFile(commitMsgFile, []byte("test commit\n"), 0o644))

			state := &SessionState{
				SessionID:      "claude-session",
				AgentType:      "Claude Code",
				Phase:          tt.phase,
				TranscriptPath: "/some/path/to/transcript.jsonl",
				TaskRecords:    tt.taskRecords,
			}

			result := s.tryAgentCommitFastPath(context.Background(), commitMsgFile, []*SessionState{state}, "message", nil)
			assert.Equal(t, tt.wantLinked, result, "fast path taken")

			content, err := os.ReadFile(commitMsgFile)
			require.NoError(t, err)
			if tt.wantLinked {
				assert.Contains(t, string(content), "Entire-Checkpoint")
			} else {
				assert.NotContains(t, string(content), "Entire-Checkpoint")
			}
		})
	}
}

// getHeadHash returns the HEAD commit hash as a string.
func getHeadHash(t *testing.T, repo *git.Repository) string {
	t.Helper()
	head, err := repo.Head()
	require.NoError(t, err)
	return head.Hash().String()
}

// A commit in another worktree that shares nothing with the session's record
// of that worktree (its agent committed a shell edit, linked by ancestry)
// falls back to the committed files as an empty record would; at home a
// non-overlapping record still narrows to nothing.
func TestFilterFilesTouched_WorktreeRecordWithoutOverlapFallsBack(t *testing.T) {
	t.Parallel()
	committed := map[string]struct{}{"g.txt": {}}

	inView := &ExtractedSessionData{Transcript: []byte("x\n"), FilesTouched: []string{"f.txt"}}
	filterFilesTouched(inView, committed, &SessionState{SessionID: "view", InWorktreeView: true}, nil)
	require.Equal(t, []string{"g.txt"}, inView.FilesTouched)

	atHome := &ExtractedSessionData{Transcript: []byte("x\n"), FilesTouched: []string{"f.txt"}}
	filterFilesTouched(atHome, committed, &SessionState{SessionID: "home"}, nil)
	require.Empty(t, atHome.FilesTouched)
}

// An agent's own mid-turn commit credits every committed file outside Entire
// and agent metadata (plus metadata the session recorded), even with nothing recorded and
// no other evidence of work; without the flag the recorded files narrow it.
func TestFilterFilesTouched_AgentCommitCreditsEveryCommittedFile(t *testing.T) {
	t.Parallel()
	committed := map[string]struct{}{
		"client.js":             {},
		"app.js":                {},
		".entire/settings.json": {},
		".claude/settings.json": {},
	}
	amended := map[string]struct{}{"client.js": {}}
	tests := []struct {
		name     string
		recorded []string
		credited map[string]struct{}
		want     []string
	}{
		{"agent commit, recorded", []string{"app.js", "elsewhere.go"}, committed, []string{"app.js", "client.js"}},
		{"agent commit, nothing recorded", nil, committed, []string{"app.js", "client.js"}},
		{"agent commit, recorded metadata", []string{".claude/settings.json"}, committed, []string{".claude/settings.json", "app.js", "client.js"}},
		{"agent amend, credits only the amended files", nil, amended, []string{"client.js"}},
		{"agent amend, keeps recorded committed files", []string{"app.js"}, amended, []string{"app.js", "client.js"}},
		{"other commit, recorded", []string{"app.js", "elsewhere.go"}, nil, []string{"app.js"}},
		{"other commit, nothing recorded", nil, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// No transcript and no steps: no evidence of work.
			data := &ExtractedSessionData{FilesTouched: slices.Clone(tt.recorded)}
			filterFilesTouched(data, committed, &SessionState{SessionID: "s"}, tt.credited)
			require.Equal(t, tt.want, data.FilesTouched)
		})
	}
}
