package opencode

import (
	"context"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

const intentEcho = `echo "Entire-Session-Intent: ship the intent sender"`

func sessionIntentHooks(hooks []v2Hook) []v2Hook {
	var out []v2Hook
	for _, h := range hooks {
		if h.Name == HookNameSessionIntent {
			out = append(out, h)
		}
	}
	return out
}

func v1BashAfter(sessionID, command string) map[string]any {
	return map[string]any{"after": map[string]any{
		"input":  map[string]any{"tool": "bash", "sessionID": sessionID, "callID": "call_1", "args": map[string]any{"command": command}},
		"output": map[string]any{"metadata": map[string]any{}},
	}}
}

// OpenCode 1: a top-level session's echo of the marker goes to the
// session-intent hook with the command as run; the CLI parses it.
func TestPlugin_SessionIntentEcho(t *testing.T) {
	t.Parallel()
	hooks := sessionIntentHooks(runPluginV1Scenario(t, []map[string]any{
		v1BashAfter("ses_parent", "echo hello"),
		v1BashAfter("ses_parent", intentEcho),
	}))
	require.Len(t, hooks, 1, "only the marked echo reaches the hook")
	require.Equal(t, "ses_parent", hooks[0].Payload["session_id"])
	require.Equal(t, intentEcho, hooks[0].Payload["command"])
}

// OpenCode 1: a subagent's child session never publishes the user's intent.
func TestPlugin_SessionIntentIgnoresChildSession(t *testing.T) {
	t.Parallel()
	hooks := sessionIntentHooks(runPluginV1Scenario(t, []map[string]any{
		{"event": map[string]any{"type": "session.created", "properties": map[string]any{"info": map[string]any{"id": "ses_child", "parentID": "ses_parent"}}}},
		v1BashAfter("ses_child", intentEcho),
	}))
	require.Empty(t, hooks)
}

func v2BashAfter(sessionID, command string) map[string]any {
	return v2BashAfterStatus(sessionID, command, "completed")
}

func v2BashAfterStatus(sessionID, command, status string) map[string]any {
	return map[string]any{"after": map[string]any{"tool": "bash", "sessionID": sessionID, "id": "call_1", "status": status,
		"input": map[string]any{"command": command}}}
}

// OpenCode 2: the same, for a session this instance saw in its prompt hook.
func TestPluginV2_SessionIntentEcho(t *testing.T) {
	t.Parallel()
	hooks := sessionIntentHooks(runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "make it red"),
		v2BashAfter("ses_a", "echo hello"),
		v2BashAfter("ses_a", intentEcho),
		v2BashAfter("ses_child", intentEcho),
		v2BashAfter("ses_other", intentEcho),
		// Denied or failed: the echo never ran.
		v2BashAfterStatus("ses_a", `echo "Entire-Session-Intent: never ran"`, "error"),
	}))
	require.Len(t, hooks, 1, "only the tracked top-level session's marked echo that ran reaches the hook")
	require.Equal(t, "ses_a", hooks[0].Payload["session_id"])
	require.Equal(t, intentEcho, hooks[0].Payload["command"])
}

// The plugin's in-process check must spell the marker as the parser does.
func TestPlugin_SessionIntentMarkerMatchesParser(t *testing.T) {
	t.Parallel()
	require.Contains(t, renderPlugin(), `const SESSION_INTENT_MARKER = "`+transcriptlib.SessionIntentMarker+`"`)
}

func TestParseHookEvent_SessionIntent(t *testing.T) {
	t.Parallel()
	ag := &OpenCodeAgent{}

	event, err := ag.ParseHookEvent(context.Background(), HookNameSessionIntent,
		strings.NewReader(`{"session_id":"ses_a","command":"echo \"Entire-Session-Intent: ship it\""}`))
	require.NoError(t, err)
	require.NotNil(t, event)
	require.Equal(t, agent.ToolUse, event.Type)
	require.Equal(t, "ses_a", event.SessionID)
	require.Equal(t, "ship it", event.SessionIntent)

	event, err = ag.ParseHookEvent(context.Background(), HookNameSessionIntent,
		strings.NewReader(`{"session_id":"ses_a","command":"echo \"Entire-Session-Intent: x\" && ls"}`))
	require.NoError(t, err)
	require.Nil(t, event, "a chained echo publishes nothing")

	require.Contains(t, ag.HookNames(), HookNameSessionIntent)
}
