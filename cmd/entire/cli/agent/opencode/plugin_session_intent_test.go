package opencode

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

const intentEcho = `echo "Entire-Session-Intent: ship the intent sender"`

// sessionIntentHooks returns the session-intent hooks that carry an echo.
func sessionIntentHooks(hooks []v2Hook) []v2Hook {
	var out []v2Hook
	for _, h := range hooks {
		if _, ok := h.Payload["command"]; ok && h.Name == HookNameSessionIntent {
			out = append(out, h)
		}
	}
	return out
}

// stillHereHooks returns the session-intent hooks a tool call fired to check
// for a due still-here: no command.
func stillHereHooks(hooks []v2Hook) []v2Hook {
	var out []v2Hook
	for _, h := range hooks {
		if _, ok := h.Payload["command"]; !ok && h.Name == HookNameSessionIntent {
			out = append(out, h)
		}
	}
	return out
}

// stillHereCheckMs mirrors the plugin's STILL_HERE_CHECK_INTERVAL_MS.
const stillHereCheckMs = 5 * 60_000

func advance(ms int) map[string]any { return map[string]any{"advanceMs": ms} }

// setClockBack moves the wall clock back by ms, as a system clock correction
// does; elapsed time does not change.
func setClockBack(ms int) map[string]any { return map[string]any{"wallMs": -ms} }

func v1ToolAfter(sessionID, tool string) map[string]any {
	return map[string]any{"after": map[string]any{
		"input":  map[string]any{"tool": tool, "sessionID": sessionID, "callID": "call_r", "args": map[string]any{"filePath": "x"}},
		"output": map[string]any{"metadata": map[string]any{}},
	}}
}

// v1ParentUserMessage saves a user message before the parent begins work.
func v1ParentUserMessage() map[string]any {
	return map[string]any{"event": map[string]any{"type": "message.updated", "properties": map[string]any{
		"info": map[string]any{"id": "msg_parent", "sessionID": "ses_parent", "role": "user"}}}}
}

func v1ChildCreated(childID, parentID string) map[string]any {
	return map[string]any{"event": map[string]any{"type": "session.created", "properties": map[string]any{
		"info": map[string]any{"id": childID, "parentID": parentID}}}}
}

// OpenCode 1: tool calls check for a due still-here at most once per check
// interval, counted from the turn start, which has just checked.
func TestPlugin_ToolCallsCheckStillHere(t *testing.T) {
	t.Parallel()
	hooks := stillHereHooks(runPluginV1Scenario(t, []map[string]any{
		v1ParentUserMessage(), v1Busy("ses_parent"), v1Assistant("ses_parent", "reply", "msg_parent"),
		v1ToolAfter("ses_parent", "read"),
		advance(stillHereCheckMs - 60_000),
		v1ToolAfter("ses_parent", "grep"),
		advance(2 * 60_000),
		v1ToolAfter("ses_parent", "bash"),
		v1ToolAfter("ses_parent", "read"),
	}))
	require.Len(t, hooks, 1, "one check once the interval has passed")
	require.Equal(t, map[string]any{"session_id": "ses_parent"}, hooks[0].Payload)
}

// OpenCode 1: a session's first tool call with no turn start in this process,
// such as a long first call in a resumed session, checks at once.
func TestPlugin_FirstToolCallWithoutTurnStartChecks(t *testing.T) {
	t.Parallel()
	hooks := stillHereHooks(runPluginV1Scenario(t, []map[string]any{
		v1ToolAfter("ses_parent", "read"),
		v1ToolAfter("ses_parent", "read"),
	}))
	require.Len(t, hooks, 1)
	require.Equal(t, "ses_parent", hooks[0].Payload["session_id"])
}

// OpenCode 1: a subagent's tool calls are its user's session's activity,
// including a call that mentions the intent marker, which states no intent
// for the user's session.
func TestPlugin_ChildToolCallsCheckStillHereForTheirRoot(t *testing.T) {
	t.Parallel()
	for name, call := range map[string]map[string]any{
		"read":        v1ToolAfter("ses_child", "read"),
		"marker echo": v1BashAfter("ses_child", intentEcho),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			all := runPluginV1Scenario(t, []map[string]any{
				v1ChildCreated("ses_child", "ses_parent"),
				v1ParentUserMessage(), v1Busy("ses_parent"), v1Assistant("ses_parent", "reply", "msg_parent"),
				advance(stillHereCheckMs + 60_000),
				call,
			})
			hooks := stillHereHooks(all)
			require.Len(t, hooks, 1)
			require.Equal(t, map[string]any{"session_id": "ses_parent"}, hooks[0].Payload)
			require.Empty(t, sessionIntentHooks(all))
		})
	}
}

// OpenCode 1: an intent echo is never held back, and it restarts the clock:
// its hook checks for a due still-here too.
func TestPlugin_IntentEchoIsNotThrottled(t *testing.T) {
	t.Parallel()
	all := runPluginV1Scenario(t, []map[string]any{
		v1ParentUserMessage(), v1Busy("ses_parent"), v1Assistant("ses_parent", "reply", "msg_parent"),
		advance(stillHereCheckMs + 60_000),
		v1BashAfter("ses_parent", intentEcho),
		v1BashAfter("ses_parent", `echo "Entire-Session-Intent: ship the docs too"`),
		v1ToolAfter("ses_parent", "read"),
	})
	require.Len(t, sessionIntentHooks(all), 2)
	require.Empty(t, stillHereHooks(all))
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

// OpenCode 1 and 2: the check interval is elapsed time, so setting the system
// clock back does not hold checks off.
func TestPlugin_ClockSetBackDoesNotHoldOffChecks(t *testing.T) {
	t.Parallel()
	v1 := stillHereHooks(runPluginV1Scenario(t, []map[string]any{
		v1ParentUserMessage(), v1Busy("ses_parent"), v1Assistant("ses_parent", "reply", "msg_parent"),
		setClockBack(60 * 60_000),
		advance(stillHereCheckMs + 60_000),
		v1ToolAfter("ses_parent", "read"),
	}))
	require.Len(t, v1, 1, "OpenCode 1")
	v2 := stillHereHooks(runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "make it red"),
		setClockBack(60 * 60_000),
		advance(stillHereCheckMs + 60_000),
		v2ToolAfter("ses_a", "read"),
	}))
	require.Len(t, v2, 1, "OpenCode 2")
}

// A hook that exits without reading its payload fails the stdin write
// asynchronously (EPIPE); that must not take OpenCode down.
func TestPlugin_HookStdinErrorDoesNotCrash(t *testing.T) {
	t.Parallel()
	big := `echo "Entire-Session-Intent: ` + strings.Repeat("x", 4<<20) + `"`
	runPluginV1ScenarioWith(t, "#!/bin/sh\nexit 0\n", []map[string]any{
		v1BashAfter("ses_parent", big),
	})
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

func v2ToolAfter(sessionID, tool string) map[string]any {
	return map[string]any{"after": map[string]any{"tool": tool, "sessionID": sessionID, "id": "call_r", "status": "completed",
		"input": map[string]any{"filePath": "x"}}}
}

// OpenCode 2: the same check, for sessions this instance tracks, each on its
// own clock from its turn start. A session this instance does not own never
// fires.
func TestPluginV2_ToolCallsCheckStillHere(t *testing.T) {
	t.Parallel()
	hooks := stillHereHooks(runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_b": ""}, []map[string]any{
		v2Prompt("ses_a", "make it red"),
		v2Prompt("ses_b", "make it blue"),
		v2ToolAfter("ses_a", "read"),
		v2ToolAfter("ses_other", "read"),
		advance(stillHereCheckMs - 60_000),
		v2ToolAfter("ses_b", "grep"),
		v2ToolAfter("ses_a", "edit"),
		advance(2 * 60_000),
		v2ToolAfter("ses_a", "read"),
		v2ToolAfter("ses_a", "read"),
		v2ToolAfter("ses_b", "read"),
		v2ToolAfter("ses_other", "read"),
		advance(stillHereCheckMs),
		v2ToolAfter("ses_other", "read"),
	}))
	got := hookStrings(hooks)
	slices.Sort(got)
	require.Equal(t, []string{"session-intent:ses_a", "session-intent:ses_b"}, got)
}

// OpenCode 2: a child's calls, and calls that mention the marker but state no
// intent for a tracked session (a child's, or one that failed), count for the
// top-level session.
func TestPluginV2_ChildAndMarkerCallsCheckStillHere(t *testing.T) {
	t.Parallel()
	for name, call := range map[string]map[string]any{
		"child read":         v2ToolAfter("ses_child", "read"),
		"child marker echo":  v2BashAfter("ses_child", intentEcho),
		"failed marker echo": v2BashAfterStatus("ses_a", intentEcho, "error"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			all := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
				v2Prompt("ses_a", "make it red"),
				v2Prompt("ses_child", "help"),
				advance(stillHereCheckMs + 60_000),
				call,
			})
			hooks := stillHereHooks(all)
			require.Len(t, hooks, 1, "hooks: %v", hookStrings(all))
			require.Equal(t, map[string]any{"session_id": "ses_a"}, hooks[0].Payload)
			require.Empty(t, sessionIntentHooks(all))
		})
	}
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

	// A chained echo states no intent, and a call with no command is a
	// still-here check; both show the session is running.
	for _, input := range []string{
		`{"session_id":"ses_a","command":"echo \"Entire-Session-Intent: x\" && ls"}`,
		`{"session_id":"ses_a"}`,
	} {
		event, err = ag.ParseHookEvent(context.Background(), HookNameSessionIntent, strings.NewReader(input))
		require.NoError(t, err)
		require.NotNil(t, event, input)
		require.Equal(t, agent.ToolUse, event.Type)
		require.Equal(t, "ses_a", event.SessionID)
		require.Empty(t, event.SessionIntent, input)
	}

	require.Contains(t, ag.HookNames(), HookNameSessionIntent)
}

// New OpenCode 2 versions call the tool shell. Only a successful shell
// call in a top-level session may forward its command.
func TestPluginV2_ShellSessionIntent(t *testing.T) {
	t.Parallel()
	command := func(sessionID, tool, status string) map[string]any {
		return map[string]any{"after": map[string]any{"tool": tool, "sessionID": sessionID, "id": "call", "status": status,
			"input": map[string]any{"command": intentEcho}}}
	}
	hooks := sessionIntentHooks(runPluginV2Scenario(t, map[string]string{"ses_a": "", "child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "work"),
		v2Prompt("child", "task"),
		command("ses_a", "shell", "completed"),
		command("ses_a", "shell", "error"),
		command("child", "shell", "completed"),
		command("ses_a", "read", "completed"),
	}))
	require.Len(t, hooks, 1)
	require.Equal(t, map[string]any{"session_id": "ses_a", "command": intentEcho}, hooks[0].Payload)
}
