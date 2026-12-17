package codex

import (
	"context"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/stretchr/testify/require"
)

// Codex reports every shell call, including one nested in code mode, as a
// PostToolUse with tool_name "Bash" and the command as one string
// (codex-rs ExecCommandToolOutput::post_tool_use_input).
func TestParseHookEvent_PostToolUse_SessionIntent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      string
		wantIntent string
	}{
		{
			name:       "standalone echo",
			input:      `{"session_id":"s1","turn_id":"t","cwd":"/r","tool_name":"Bash","tool_use_id":"c1","tool_input":{"command":"echo \"Entire-Session-Intent: ship the intent sender\""},"tool_response":"x"}`,
			wantIntent: "ship the intent sender",
		},
		{
			// A subagent's hook carries the root's session_id, so without this
			// guard its echo would replace the user's intent.
			name:  "subagent echo records no intent",
			input: `{"session_id":"s1","agent_id":"child","agent_type":"worker","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: not mine\""}}`,
		},
		{
			name:  "chained echo records no intent",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: x\"; ls"}}`,
		},
		{
			name:  "other shell command",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"go test ./..."}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			event, err := (&CodexAgent{}).ParseHookEvent(context.Background(), HookNamePostToolUse, strings.NewReader(tt.input))
			require.NoError(t, err)
			if tt.wantIntent == "" {
				// The call still shows the session is running.
				requireToolActivity(t, event, "s1")
				return
			}
			require.NotNil(t, event)
			require.Equal(t, agent.ToolUse, event.Type)
			require.Equal(t, "s1", event.SessionID)
			require.Equal(t, tt.wantIntent, event.SessionIntent)
			require.Empty(t, event.ModifiedFiles)
		})
	}
}
