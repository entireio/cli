package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// followSessionHome reads the session from the payload before the agent's
// handler runs, so it must name the same session the handler would, for every
// agent with user-level hooks.
func TestHookPayloadSessionID_MatchesTheAgentsParser(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent   types.AgentName
		verb    string
		payload string
	}{
		{agent.AgentNameClaudeCode, "session-start", `{"session_id":"claude-1","transcript_path":"/tmp/t.jsonl"}`},
		{agent.AgentNameCodex, "session-start", `{"session_id":"codex-1","transcript_path":null,"cwd":"/tmp","hook_event_name":"SessionStart","model":"m","source":"startup"}`},
		{agent.AgentNameOpenCode, "session-start", `{"session_id":"opencode-1"}`},
		{agent.AgentNamePi, "session_start", `{"type":"session_start","session_file":"/tmp/2026-01-01T00-00-00_pi-1.jsonl"}`},
		{agent.AgentNamePi, "session_start", `{"type":"session_start","session_id":"pi-2","session_file":"/tmp/x_other.jsonl"}`},
	} {
		ag, err := agent.Get(tc.agent)
		require.NoError(t, err)
		handler, ok := agent.AsHookSupport(ag)
		require.True(t, ok)
		event, err := handler.ParseHookEvent(context.Background(), tc.verb, strings.NewReader(tc.payload))
		require.NoError(t, err, "%s %s", tc.agent, tc.verb)
		require.NotNil(t, event, "%s %s", tc.agent, tc.verb)
		assert.Equal(t, event.SessionID, hookPayloadSessionID(tc.agent, []byte(tc.payload)), "%s %s", tc.agent, tc.verb)
	}
}
