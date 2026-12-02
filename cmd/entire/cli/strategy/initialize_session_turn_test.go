package strategy

import (
	"context"
	"errors"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/stretchr/testify/require"
)

// InitializeSessionForPrompt reports the turn ID it saved for the turn that is
// starting, on both the new-session and the existing-session path, so the
// turn anchor never carries the previous turn's ID.
func TestInitializeSession_ReportsSavedTurn(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "test-session-started-turn"

	first, err := s.InitializeSessionForPrompt(ctx, sessionID, "Claude Code", "", "", "", "", false)
	require.NoError(t, err)
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.NotEmpty(t, first.TurnID)
	require.Equal(t, state.TurnID, first.TurnID, "new session: the reported turn is the saved one")
	require.Equal(t, state.AgentType, first.AgentType)

	second, err := s.InitializeSessionForPrompt(ctx, sessionID, "Claude Code", "", "", "", "", false)
	require.NoError(t, err)
	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.NotEqual(t, first.TurnID, second.TurnID)
	require.Equal(t, state.TurnID, second.TurnID, "existing session: the reported turn is the saved one")
	require.Equal(t, state.AgentType, second.AgentType)
}

// A source session adopted into another worktree starts no turn here, so it
// reports no turn ID rather than the stale one still in its state.
func TestInitializeSession_AdoptedAwaySourceReportsNoTurn(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "test-session-adopted-away"

	_, err := s.InitializeSessionForPrompt(ctx, sessionID, "Claude Code", "", "", "", "", false)
	require.NoError(t, err)
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	staleTurnID := state.TurnID
	state.AdoptedIntoWorktreePath = t.TempDir()
	require.NoError(t, s.saveSessionState(ctx, state))

	started, err := s.InitializeSessionForPrompt(ctx, sessionID, "Claude Code", "", "", "", "", false)
	require.NoError(t, err)
	require.Empty(t, started.TurnID)
	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, staleTurnID, state.TurnID, "the skipped turn start leaves state alone")
}

// A turn start whose save fails reports no turn, on both paths, so the turn
// anchor never goes out with an ID that session state does not hold.
func TestInitializeSession_FailedSaveReportsNoTurn(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	errSave := errors.New("disk full")

	// New session: initializeSession writes the state, then the turn-start
	// mutation's save fails.
	restore := FailSessionStateSavesForTest(errSave)
	started, err := s.InitializeSessionForPrompt(ctx, "test-session-new-save-fails", "Claude Code", "", "", "", "", false)
	restore()
	require.ErrorIs(t, err, errSave)
	require.Empty(t, started.TurnID, "new session: a failed save reports no turn")

	// Existing session: the turn-start mutation's save fails.
	const sessionID = "test-session-existing-save-fails"
	_, err = s.InitializeSessionForPrompt(ctx, sessionID, "Claude Code", "", "", "", "", false)
	require.NoError(t, err)
	restore = FailSessionStateSavesForTest(errSave)
	started, err = s.InitializeSessionForPrompt(ctx, sessionID, "Claude Code", "", "", "", "", false)
	restore()
	require.ErrorIs(t, err, errSave)
	require.Empty(t, started.TurnID, "existing session: a failed save reports no turn")
}

// startTurn runs InitializeSessionForPrompt for tests that only need the turn started.
func (s *ManualCommitStrategy) startTurn(ctx context.Context, sessionID string, agentType types.AgentType, transcriptPath, userPrompt, model string) error {
	_, err := s.InitializeSessionForPrompt(ctx, sessionID, agentType, transcriptPath, userPrompt, model, "", false)
	return err
}
