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

// intentPayloads returns the session_intent payloads that carry an echo.
func intentPayloads(t *testing.T, log string) []map[string]any {
	t.Helper()
	return sessionIntentPayloads(t, log, true)
}

// stillHerePayloads returns the session_intent payloads a tool result sent to
// check for a due still-here: no command.
func stillHerePayloads(t *testing.T, log string) []map[string]any {
	t.Helper()
	return sessionIntentPayloads(t, log, false)
}

func sessionIntentPayloads(t *testing.T, log string, withCommand bool) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		name, body, ok := strings.Cut(line, "\t")
		if !ok || name != HookNameSessionIntent {
			continue
		}
		var p map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &p))
		if _, has := p["command"]; has == withCommand {
			out = append(out, p)
		}
	}
	return out
}

// stillHereCheckMs mirrors the extension's STILL_HERE_CHECK_INTERVAL_MS.
const stillHereCheckMs = 5 * 60_000

func toolResult(id, tool string) fireEvent {
	return fireEvent{Event: "tool_result", Data: map[string]any{"toolCallId": id, "toolName": tool, "isError": false, "input": map[string]any{"path": "x"}}}
}

func advance(ms int) fireEvent { return fireEvent{AdvanceMs: ms} }

// setClockBack moves the wall clock back by ms, as a system clock correction
// does; elapsed time does not change.
func setClockBack(ms int) fireEvent { return fireEvent{WallMs: -ms} }

var turnStart = fireEvent{Event: "before_agent_start"}

// Tool results check for a due still-here at most once per check interval,
// counted from the turn start, which has just checked.
func TestExtension_ToolResultsCheckStillHere(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			turnStart,
			toolResult("c1", "read"),
			advance(stillHereCheckMs - 60_000),
			toolResult("c2", "grep"),
			advance(2 * 60_000),
			bashCall("c3", "ls"), bashResult("c3", "ls", false),
			toolResult("c4", "read"),
		},
	}, payloadEntire)

	got := stillHerePayloads(t, res.HookLog)
	require.Len(t, got, 1, "hook log: %q", res.HookLog)
	require.Equal(t, map[string]any{"type": "session_intent", "session_file": "/tmp/pi-session.jsonl"}, got[0])
}

// The check interval is elapsed time, so setting the system clock back does
// not hold checks off.
func TestExtension_ClockSetBackDoesNotHoldOffChecks(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			turnStart,
			setClockBack(60 * 60_000),
			advance(stillHereCheckMs + 60_000),
			toolResult("c1", "read"),
		},
	}, payloadEntire)
	require.Len(t, stillHerePayloads(t, res.HookLog), 1, "hook log: %q", res.HookLog)
}

// A first tool result with no turn start in this process, such as a long
// first call in a resumed session, checks at once.
func TestExtension_FirstToolResultWithoutTurnStartChecks(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire:      []fireEvent{toolResult("c1", "read"), toolResult("c2", "read")},
	}, payloadEntire)
	require.Len(t, stillHerePayloads(t, res.HookLog), 1, "hook log: %q", res.HookLog)
}

// An intent echo is never held back, and it restarts the clock: its hook
// checks for a due still-here too. One that failed states nothing but is
// still activity.
func TestExtension_IntentEchoIsNotThrottled(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			turnStart,
			advance(stillHereCheckMs + 60_000),
			bashCall("c1", intentEcho), bashResult("c1", intentEcho, false),
			toolResult("c2", "read"),
			advance(stillHereCheckMs + 60_000),
			bashCall("c3", intentEcho), bashResult("c3", intentEcho, true),
		},
	}, payloadEntire)
	require.Len(t, intentPayloads(t, res.HookLog), 1, "hook log: %q", res.HookLog)
	require.Len(t, stillHerePayloads(t, res.HookLog), 1, "hook log: %q", res.HookLog)
}

// A nested Pi (a subagent) has no session of its own to keep alive.
func TestExtension_StillHereNestedIsIgnored(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire:      []fireEvent{toolResult("c1", "read"), advance(stillHereCheckMs + 60_000), toolResult("c2", "read")},
	}, payloadEntire, piNestedEnvVar+"=1")
	require.Empty(t, stillHerePayloads(t, res.HookLog), "hook log: %q", res.HookLog)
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

	// A command with no intent, or none at all, still shows the session is
	// running.
	for _, input := range []string{
		`{"type":"session_intent","session_file":"/tmp/sessions/x.jsonl","command":"echo hello"}`,
		`{"type":"session_intent","session_file":"/tmp/sessions/x.jsonl"}`,
	} {
		event, err = ag.ParseHookEvent(context.Background(), HookNameSessionIntent, strings.NewReader(input))
		require.NoError(t, err)
		require.NotNil(t, event, input)
		require.Equal(t, agent.ToolUse, event.Type)
		require.Equal(t, extractSessionIDFromPath("/tmp/sessions/x.jsonl"), event.SessionID)
		require.Empty(t, event.SessionIntent, input)
	}

	require.Contains(t, ag.HookNames(), HookNameSessionIntent)
}

func hookPayloads(t *testing.T, log, hook string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		name, body, ok := strings.Cut(line, "\t")
		if !ok || name != hook {
			continue
		}
		var p map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &p))
		out = append(out, p)
	}
	return out
}

// session_shutdown carries what the hook needs to end the session's intent:
// the session it closes, why, and where Pi goes next.
func TestExtension_SessionShutdownNamesSessionAndReason(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			{Event: "session_shutdown", Data: map[string]any{"type": "session_shutdown", "reason": "quit"}},
			{Event: "session_shutdown", Data: map[string]any{
				"type": "session_shutdown", "reason": "resume", "targetSessionFile": "/tmp/other.jsonl",
			}},
		},
	}, payloadEntire)

	got := hookPayloads(t, res.HookLog, HookNameSessionShutdown)
	require.Len(t, got, 2, "hook log: %q", res.HookLog)
	require.Equal(t, map[string]any{
		"type": "session_shutdown", "session_file": "/tmp/pi-session.jsonl", "reason": "quit",
	}, got[0])
	require.Equal(t, map[string]any{
		"type": "session_shutdown", "session_file": "/tmp/pi-session.jsonl", "reason": "resume",
		"target_session_file": "/tmp/other.jsonl",
	}, got[1])
}

// heldIntentsEntire holds two session_intent hooks open until agent_end
// releases them, the second first, so the order does not depend on timing.
// tool_result must return while a hook is held, or agent_end never runs and
// the hook gives up. session_shutdown logs whether both intent hooks had
// finished when it started.
const heldIntentsEntire = `#!/bin/sh
body=$(cat)
log="$ENTIRE_TEST_HOOK_LOG"
dir=$(dirname "$log")
wait_for() {
  i=0
  while [ ! -f "$1" ]; do
    i=$((i+1))
    if [ "$i" -gt 100 ]; then return 1; fi
    sleep 0.05
  done
}
case "$3" in
session_intent)
  name=first
  case "$body" in *"second goal"*) name=second ;; esac
  if ! wait_for "$dir/release-$name"; then echo "session_intent $name never released" >> "$log"; exit 0; fi
  sleep 0.3
  echo "session_intent $name" >> "$log"
  : > "$dir/done-$name"
  ;;
agent_end)
  : > "$dir/release-second"
  wait_for "$dir/done-second"
  : > "$dir/release-first"
  echo agent_end >> "$log"
  ;;
session_shutdown)
  if [ -f "$dir/done-first" ] && [ -f "$dir/done-second" ]; then echo session_shutdown >> "$log"; else echo "session_shutdown before every intent hook finished" >> "$log"; fi
  ;;
esac
`

// An intent stated just before Pi quits must be recorded before the shutdown
// hook runs: a shutdown that finds no intent ends nothing, and the late intent
// would then stay listed for a session that has already closed. Shutdown waits
// for every intent hook still running, not only the latest, and for its own
// hook, since Pi may exit as soon as the handler returns. Pi's own handlers
// must not wait for the intent hook.
func TestExtension_SessionShutdownWaitsForIntentHooks(t *testing.T) {
	t.Parallel()
	const secondEcho = `echo "Entire-Session-Intent: second goal"`
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			bashCall("c1", intentEcho), bashResult("c1", intentEcho, false),
			bashCall("c2", secondEcho), bashResult("c2", secondEcho, false),
			{Event: "agent_end"},
			{Event: "session_shutdown", Data: map[string]any{"type": "session_shutdown", "reason": "quit"}, LogReturn: true},
		},
	}, heldIntentsEntire)
	require.Equal(t, "session_intent second\nagent_end\nsession_intent first\nsession_shutdown\nsession_shutdown returned\n", res.HookLog)
}

// stuckIntentEntire takes longer over session_intent than session_shutdown
// waits for it, and logs each hook name when it finishes.
const stuckIntentEntire = "#!/bin/sh\ncat >/dev/null\n[ \"$3\" = session_intent ] && sleep 4.5\nprintf '%s\\n' \"$3\" >> \"$ENTIRE_TEST_HOOK_LOG\"\n"

// A stuck intent hook does not hold Pi's quit: shutdown waits for it only so
// long, then ends the session anyway.
func TestExtension_SessionShutdownStopsWaitingForAStuckIntentHook(t *testing.T) {
	t.Parallel()
	res := runExtension(t, driverConfig{
		Instances: 1,
		Fire: []fireEvent{
			bashCall("c1", intentEcho), bashResult("c1", intentEcho, false),
			{Event: "session_shutdown", Data: map[string]any{"type": "session_shutdown", "reason": "quit"}, LogReturn: true},
		},
	}, stuckIntentEntire)
	require.Equal(t, "session_shutdown\nsession_shutdown returned\nsession_intent\n", res.HookLog)
}

// session_shutdown ends the closing session's intent and nothing else: it is
// never a SessionEnd, which could end the session before agent_end saves its
// last turn. Only a session that really closes ends its intent.
func TestParseHookEvent_SessionShutdownEndsIntent(t *testing.T) {
	t.Parallel()
	const file = "/tmp/sessions/2026-12-11_abc.jsonl"
	cases := []struct {
		name, payload string
		ends          bool
		id            string // the session that ends; "abc" when empty
	}{
		{"quit", `{"type":"session_shutdown","session_file":"` + file + `","reason":"quit"}`, true, ""},
		{"new session", `{"type":"session_shutdown","session_file":"` + file + `","reason":"new","target_session_file":"/tmp/sessions/2026-12-11_new.jsonl"}`, true, ""},
		{"resume another", `{"type":"session_shutdown","session_file":"` + file + `","reason":"resume","target_session_file":"/tmp/sessions/2026-12-11_def.jsonl"}`, true, ""},
		{"fork", `{"type":"session_shutdown","session_file":"` + file + `","reason":"fork","target_session_file":"/tmp/sessions/2026-12-11_ghi.jsonl"}`, true, ""},
		{"reload keeps the session", `{"type":"session_shutdown","session_file":"` + file + `","reason":"reload"}`, false, ""},
		{"resume the same session", `{"type":"session_shutdown","session_file":"` + file + `","reason":"resume","target_session_file":"` + file + `"}`, false, ""},
		{"resume the same session by another path", `{"type":"session_shutdown","session_file":"sessions/2026-12-11_abc.jsonl","reason":"resume","target_session_file":"` + file + `"}`, false, ""},
		{"switch between custom files with the same suffix", `{"type":"session_shutdown","session_file":"/tmp/sessions/alpha_notes.jsonl","reason":"resume","target_session_file":"/tmp/sessions/beta_notes.jsonl"}`, true, "notes"},
		{"resume the same custom file by another path", `{"type":"session_shutdown","session_file":"sessions/alpha_notes.jsonl","reason":"resume","target_session_file":"/tmp/sessions/alpha_notes.jsonl"}`, false, ""},
		{"unknown reason", `{"type":"session_shutdown","session_file":"` + file + `","reason":"later"}`, false, ""},
		{"older extension sends no session", `{"type":"session_shutdown"}`, false, ""},
		{"no session file", `{"type":"session_shutdown","reason":"quit"}`, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ev, err := (&PiAgent{}).ParseHookEvent(context.Background(), HookNameSessionShutdown, strings.NewReader(tc.payload))
			require.NoError(t, err)
			if !tc.ends {
				require.Nil(t, ev)
				return
			}
			require.NotNil(t, ev)
			require.Equal(t, agent.ToolUse, ev.Type)
			wantID := tc.id
			if wantID == "" {
				wantID = "abc"
			}
			require.Equal(t, wantID, ev.SessionID)
			require.True(t, ev.EndsSessionIntent)
			require.Empty(t, ev.SessionIntent)
		})
	}
}
