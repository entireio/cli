package strategy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// InitializeSessionTurn reports the turn ID it saved for the turn that is
// starting, on both the new-session and the existing-session path, so the
// turn anchor never carries the previous turn's ID.
func TestInitializeSessionTurn_ReportsSavedTurn(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "test-session-started-turn"

	first, err := s.InitializeSessionTurn(ctx, sessionID, "Claude Code", "", "", "")
	require.NoError(t, err)
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.NotEmpty(t, first.TurnID)
	require.Equal(t, state.TurnID, first.TurnID, "new session: the reported turn is the saved one")
	require.Equal(t, state.AgentType, first.AgentType)

	second, err := s.InitializeSessionTurn(ctx, sessionID, "Claude Code", "", "", "")
	require.NoError(t, err)
	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.NotEqual(t, first.TurnID, second.TurnID)
	require.Equal(t, state.TurnID, second.TurnID, "existing session: the reported turn is the saved one")
	require.Equal(t, state.AgentType, second.AgentType)
}

// A source session adopted into another worktree starts no turn here, so it
// reports no turn ID rather than the stale one still in its state.
func TestInitializeSessionTurn_AdoptedAwaySourceReportsNoTurn(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "test-session-adopted-away"

	_, err := s.InitializeSessionTurn(ctx, sessionID, "Claude Code", "", "", "")
	require.NoError(t, err)
	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	staleTurnID := state.TurnID
	state.AdoptedIntoWorktreePath = t.TempDir()
	require.NoError(t, s.saveSessionState(ctx, state))

	started, err := s.InitializeSessionTurn(ctx, sessionID, "Claude Code", "", "", "")
	require.NoError(t, err)
	require.Empty(t, started.TurnID)
	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, staleTurnID, state.TurnID, "the skipped turn start leaves state alone")
}
