package strategy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/session"
)

func TestIsForwardedTurnStart(t *testing.T) {
	const (
		id     = "forwarded-turn"
		prompt = "continue"
		owner  = types.AgentType("Owner")
	)
	dir := setupGitRepo(t)
	t.Chdir(dir)
	claude := agent.AgentTypeClaudeCode
	ago := func(d time.Duration) *time.Time {
		at := time.Now().Add(-d)
		return &at
	}
	claudeHome := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	claudeAgent, err := agent.GetByAgentType(claude)
	require.NoError(t, err)
	claudeDir, err := claudeAgent.GetSessionDir(dir)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		change     func(s *SessionState)
		transcript string
		want       bool
	}{
		"the owner just reported it":            {func(*SessionState) {}, "", true},
		"the owner reported it a while ago":     {func(s *SessionState) { s.LastTurnStartAt = ago(2 * turnStartDedupeWindow) }, "", false},
		"the owner's turn is over":              {func(s *SessionState) { s.Phase = session.PhaseIdle }, "", false},
		"a third agent reported it":             {func(s *SessionState) { s.LastPromptAgent = "Third" }, "", false},
		"the session has no owner yet":          {func(s *SessionState) { s.AgentType = "" }, "", false},
		"this agent reported it":                {func(s *SessionState) { s.LastPromptAgent = claude }, "", false},
		"the transcript shows this agent's own": {func(*SessionState) {}, filepath.Join(claudeDir, id+".jsonl"), false},
	} {
		t.Run(name, func(t *testing.T) {
			state := &SessionState{
				SessionID: id, BaseCommit: "abc", StartedAt: time.Now(), AgentType: owner, Phase: session.PhaseActive,
				LastTurnStartAt: ago(time.Second), LastPromptKey: turnStartKey(id, prompt, ""), LastPromptAgent: owner,
			}
			tc.change(state)
			require.NoError(t, SaveSessionState(context.Background(), state))
			require.Equal(t, tc.want, IsForwardedTurnStart(context.Background(), id, claude, tc.transcript, prompt))
			require.False(t, IsForwardedTurnStart(context.Background(), id, claude, tc.transcript, "another prompt"))
		})
	}
}

// Without the window, a prompt repeated much later from the other agent's hooks
// would go missing.
func TestClaimPrompt_OnlyWithinTheWindow(t *testing.T) {
	t.Parallel()
	for age, want := range map[time.Duration]bool{time.Second: true, 2 * turnStartDedupeWindow: false} {
		at := time.Now().Add(-age)
		state := &SessionState{LastPromptKey: "k", LastPromptAgent: "A", LastTurnStartAt: &at}
		require.Equal(t, want, claimPrompt(state, turnDedupe{promptKey: "k", agentType: "B"}))
	}
}
