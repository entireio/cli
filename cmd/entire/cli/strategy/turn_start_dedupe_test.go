package strategy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/session"
)

// A second turn-start for the prompt the running turn started from (a
// user-level hook firing beside a project one) is refused without touching
// the turn; a different prompt, a different agent turn ID, a turn that has
// ended, or a repeat past the window each start a new turn.
func TestInitializeSessionForPrompt_SkipsARepeatOfTheRunningTurn(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	const sessionID = "dedupe-session"
	var started StartedTurn
	start := func(prompt, agentTurnID string) error {
		var err error
		started, err = s.InitializeSessionForPrompt(ctx, sessionID, agent.AgentTypeCodex, "", prompt, "", agentTurnID, true)
		return err
	}
	turnID := func() string {
		state, err := s.loadSessionState(ctx, sessionID)
		require.NoError(t, err)
		return state.TurnID
	}

	assert.Equal(t, TurnStartHint{}, ReadTurnStartHint(ctx, sessionID, "fix the bug", "", true), "no turn yet")
	require.NoError(t, start("fix the bug", ""))
	assert.False(t, started.PreviousTurnRunning, "the session's first turn")
	first := turnID()
	assert.Equal(t, TurnStartHint{Repeat: true, TurnRunning: true}, ReadTurnStartHint(ctx, sessionID, "fix the bug", "", true))
	assert.Equal(t, TurnStartHint{TurnRunning: true}, ReadTurnStartHint(ctx, sessionID, "fix the bug", "", false), "cannot repeat")
	assert.Equal(t, TurnStartHint{TurnRunning: true}, ReadTurnStartHint(ctx, sessionID, "fix the bug", "turn-2", true), "another agent turn")
	require.ErrorIs(t, start("fix the bug", ""), ErrDuplicateTurnStart)
	assert.Equal(t, first, turnID(), "the repeat leaves the running turn alone")

	require.NoError(t, start("fix the bug", "turn-2"), "a new agent turn ID is a new prompt")
	assert.True(t, started.PreviousTurnRunning, "the first turn never ended")
	second := turnID()
	assert.NotEqual(t, first, second)

	require.NoError(t, start("another prompt", ""))
	third := turnID()

	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	require.NoError(t, s.saveSessionState(ctx, state))
	require.NoError(t, start("another prompt", ""), "the same prompt after its turn ended is a new turn")
	assert.False(t, started.PreviousTurnRunning, "the turn before ended")
	fourth := turnID()
	assert.NotEqual(t, third, fourth)

	state, err = s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	old := time.Now().Add(-2 * turnStartDedupeWindow)
	state.LastTurnStartAt = &old
	require.NoError(t, s.saveSessionState(ctx, state))
	require.NoError(t, start("another prompt", ""), "a repeat past the window is a new turn")
	assert.NotEqual(t, fourth, turnID())
}

// A turn-start that cannot be a second install's repeat (mayRepeat false) is
// always a new turn, even for the prompt the running turn started from: the
// same short prompt sent again after a missed Stop is a real prompt.
func TestInitializeSessionForPrompt_NeverSkipsWhenItCannotRepeat(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	ctx := context.Background()
	s := &ManualCommitStrategy{}
	require.NoError(t, s.startTurn(ctx, "no-repeat", agent.AgentTypeClaudeCode, "", "yes", ""))
	require.NoError(t, s.startTurn(ctx, "no-repeat", agent.AgentTypeClaudeCode, "", "yes", ""))
}

// The dedupe key stores only a hash of the prompt.
func TestTurnStartKey_HashesPrompt(t *testing.T) {
	t.Parallel()
	assert.Empty(t, turnStartKey("s", "", ""), "nothing to tell prompts apart by")
	key := turnStartKey("s", "secret prompt", "")
	assert.Len(t, key, 64)
	assert.NotContains(t, key, "secret")
}
