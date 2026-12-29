package strategy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	_ "github.com/entireio/cli/cmd/entire/cli/agent/grok"
)

// A session the external entire-agent-grok plugin was tracking in
// chat_history.jsonl moves to updates.jsonl at its next turn. The offset the
// plugin left counts lines of the other file, so it starts over at the end of
// the new one; an ordinary next turn keeps its offset.
func TestInitializeSession_GrokHistoryHandover(t *testing.T) {
	t.Chdir(setupGitRepo(t))
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	const sessionID = "grok-handover"
	dir := filepath.Join(home, "sessions", "group", sessionID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	history, updates := filepath.Join(dir, "chat_history.jsonl"), filepath.Join(dir, "updates.jsonl")
	require.NoError(t, os.WriteFile(history, []byte("{\"type\":\"user\"}\n"), 0o600))
	require.NoError(t, os.WriteFile(updates, []byte("{}\n{}\n{}\n"), 0o600))

	s := &ManualCommitStrategy{}
	require.NoError(t, s.startTurn(t.Context(), sessionID, agent.AgentTypeGrok, history, "one", ""))
	require.NoError(t, MutateSessionState(t.Context(), sessionID, func(state *SessionState) error {
		state.CheckpointTranscriptStart = 40
		state.SetTokenStart(30)
		return nil
	}))

	for _, turn := range []string{"handover", "next turn"} {
		require.NoError(t, s.startTurn(t.Context(), sessionID, agent.AgentTypeGrok, updates, turn, ""))
		state, err := s.loadSessionState(t.Context(), sessionID)
		require.NoError(t, err)
		assert.Equal(t, updates, state.TranscriptPath, turn)
		assert.Equal(t, 3, state.CheckpointTranscriptStart, turn)
		assert.Equal(t, 3, state.TokenStart(), turn)
		require.NoError(t, os.WriteFile(updates, []byte("{}\n{}\n{}\n{}\n{}\n"), 0o600))
	}
}
