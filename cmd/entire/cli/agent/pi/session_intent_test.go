package pi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

const intentEcho = `echo "Entire-Session-Intent: ship the intent sender"`

// payloadEntire logs each hook name and its stdin payload on one line.
const payloadEntire = "#!/bin/sh\nbody=$(cat)\nprintf '%s\\t%s\\n' \"$3\" \"$body\" >> \"$ENTIRE_TEST_HOOK_LOG\"\n"

func bashCall(id, command string) fireEvent {
	return fireEvent{Event: "tool_call", Data: map[string]any{"toolCallId": id, "toolName": "bash", "input": map[string]any{"command": command}}}
}

// bashResult is Pi's tool_result for a bash call. Its input is the command as
// it ran, after the extension's hardening rewrote it.
func bashResult(id, command string, isError bool) fireEvent {
	return fireEvent{Event: "tool_result", Data: map[string]any{
		"toolCallId": id, "toolName": "bash", "isError": isError,
		"input": map[string]any{"command": "export GIT_TERMINAL_PROMPT=0\n" + command},
	}}
}

func intentPayloads(t *testing.T, log string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		name, body, ok := strings.Cut(line, "\t")
		if !ok || name != HookNameSessionIntent {
			continue
		}
		var p map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &p))
		out = append(out, p)
	}
	return out
}

// The extension forwards a marked echo once it has run, as the agent wrote it
// (before its own GIT_TERMINAL_PROMPT hardening rewrote the command), and
// ignores other bash calls.
func TestExtension_SessionIntentEcho(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			bashCall("c1", "echo hello"), bashResult("c1", "echo hello", false),
			bashCall("c2", intentEcho), bashResult("c2", intentEcho, false),
		},
	}, payloadEntire)

	got := intentPayloads(t, res.HookLog)
	require.Len(t, got, 1, "hook log: %q", res.HookLog)
	require.Equal(t, intentEcho, got[0]["command"])
	require.Equal(t, "/tmp/pi-session.jsonl", got[0]["session_file"])
}

// An echo that did not run, or failed, states nothing: the call may have been
// blocked or denied after tool_call.
func TestExtension_SessionIntentNeedsASuccessfulResult(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			bashCall("c1", intentEcho),
			bashCall("c2", intentEcho), bashResult("c2", intentEcho, true),
		},
	}, payloadEntire)
	require.Empty(t, intentPayloads(t, res.HookLog), "hook log: %q", res.HookLog)
}

// A nested Pi (a subagent) never publishes the user's intent.
func TestExtension_SessionIntentNestedIsIgnored(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire:      []fireEvent{bashCall("c1", intentEcho), bashResult("c1", intentEcho, false)},
	}, payloadEntire, piNestedEnvVar+"=1")
	require.Empty(t, intentPayloads(t, res.HookLog), "hook log: %q", res.HookLog)
}

// The extension's in-process check must spell the marker as the parser does.
func TestExtension_SessionIntentMarkerMatchesParser(t *testing.T) {
	t.Parallel()
	require.Contains(t, renderExtensionFor(false), `const SESSION_INTENT_MARKER = "`+transcriptlib.SessionIntentMarker+`"`)
}

func TestParseHookEvent_SessionIntent(t *testing.T) {
	t.Parallel()
	ag := &PiAgent{}

	event, err := ag.ParseHookEvent(context.Background(), HookNameSessionIntent,
		strings.NewReader(`{"type":"session_intent","session_file":"/tmp/sessions/2026-12-08_abc.jsonl","command":"echo \"Entire-Session-Intent: ship it\""}`))
	require.NoError(t, err)
	require.NotNil(t, event)
	require.Equal(t, agent.ToolUse, event.Type)
	require.Equal(t, extractSessionIDFromPath("/tmp/sessions/2026-12-08_abc.jsonl"), event.SessionID)
	require.Equal(t, "ship it", event.SessionIntent)

	event, err = ag.ParseHookEvent(context.Background(), HookNameSessionIntent,
		strings.NewReader(`{"type":"session_intent","session_file":"/tmp/sessions/x.jsonl","command":"echo hello"}`))
	require.NoError(t, err)
	require.Nil(t, event)

	require.Contains(t, ag.HookNames(), HookNameSessionIntent)
}
