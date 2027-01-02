package claudecode

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Grok Build runs the hooks in ~/.claude/settings.json itself, and its payloads
// carry Claude's snake_case fields beside its own camelCase ones. Recording
// them would claim a Grok session as Claude Code's.
func TestParseHookEvent_IgnoresGrokPayloads(t *testing.T) {
	t.Parallel()

	// Captured from Grok 1.0.60, paths shortened.
	const common = `"sessionId":"01a2c3f7-1042-7683-88c8-2b65edf62297","cwd":"/repo","workspaceRoot":"/repo",` +
		`"permissionMode":"default","session_id":"01a2c3f7-1042-7683-88c8-2b65edf62297","permission_mode":"default"`
	const transcript = `,"transcriptPath":"/home/.grok/sessions/%2Frepo/01a2c3f7-1042-7683-88c8-2b65edf62297/updates.jsonl",` +
		`"transcript_path":"/home/.grok/sessions/%2Frepo/01a2c3f7-1042-7683-88c8-2b65edf62297/updates.jsonl"`
	payloads := map[string]string{
		"without transcript": `{"hookEventName":"session_start",` + common + `,"source":"new","hook_event_name":"SessionStart"}`,
		"with transcript":    `{"hookEventName":"stop",` + common + transcript + `,"reason":"end_turn","hook_event_name":"Stop"}`,
	}

	ag := &ClaudeCodeAgent{}
	for name, payload := range payloads {
		for _, verb := range ag.HookNames() {
			t.Run(name+"/"+verb, func(t *testing.T) {
				t.Parallel()
				event, err := ag.ParseHookEvent(context.Background(), verb, strings.NewReader(payload))
				require.NoError(t, err)
				require.Nil(t, event)
			})
		}
	}
}

// A nested or quoted hookEventName is content, not the sender's identity, and
// VS Code's top-level one is not Grok's.
func TestParseHookEvent_KeepsOtherHookEventNames(t *testing.T) {
	t.Parallel()

	vscode := `{"hookEventName":"UserPromptSubmit","session_id":"s1","prompt":"hi"}`
	event, err := (&ClaudeCodeAgent{}).ParseHookEvent(context.Background(), HookNameUserPromptSubmit, strings.NewReader(vscode))
	require.NoError(t, err)
	require.NotNil(t, event)

	payload := `{"session_id":"s1","transcript_path":"/t.jsonl","hook_event_name":"UserPromptSubmit",` +
		`"prompt":"what is \"hookEventName\":\"stop\"?","extra":{"hookEventName":"stop"}}`
	event, err = (&ClaudeCodeAgent{}).ParseHookEvent(context.Background(), HookNameUserPromptSubmit, strings.NewReader(payload))
	require.NoError(t, err)
	require.NotNil(t, event)
	require.Equal(t, "s1", event.SessionID)
}

// GROK_SESSION_ID names the session Grok's hook is about. A payload for that
// session is Grok's however it spells the event; any other session is not,
// since a Claude Code started from inside Grok inherits the variable.
func TestIsGrokPayload_SessionFromEnv(t *testing.T) {
	t.Parallel()

	const grokSession = "01a2c3f7-1042-7683-88c8-2b65edf62297"
	tests := map[string]struct {
		payload string
		env     string
		want    bool
	}{
		"grok's session, event spelled as Claude does": {
			payload: `{"hookEventName":"SessionStart","session_id":"` + grokSession + `","hook_event_name":"SessionStart"}`,
			env:     grokSession, want: true,
		},
		"grok's session, no hookEventName": {
			payload: `{"session_id":"` + grokSession + `","hook_event_name":"Stop"}`,
			env:     grokSession, want: true,
		},
		"claude started inside grok": {
			payload: `{"session_id":"s1","hook_event_name":"SessionStart"}`,
			env:     grokSession, want: false,
		},
		"no variable, no session_id": {
			payload: `{"hook_event_name":"SessionStart"}`,
			env:     "", want: false,
		},
		"lowercase event without the variable": {
			payload: `{"hookEventName":"session_start","session_id":"` + grokSession + `"}`,
			env:     "", want: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isGrokPayload([]byte(tt.payload), tt.env))
		})
	}
}

// Not parallel: it sets GROK_SESSION_ID for the process.
func TestParseHookEvent_IgnoresGrokSessionFromEnv(t *testing.T) {
	const grokSession = "01a2c3f7-1042-7683-88c8-2b65edf62297"
	t.Setenv(grokSessionEnv, grokSession)
	ag := &ClaudeCodeAgent{}

	grok := `{"hookEventName":"UserPromptSubmit","session_id":"` + grokSession + `","prompt":"hi"}`
	event, err := ag.ParseHookEvent(context.Background(), HookNameUserPromptSubmit, strings.NewReader(grok))
	require.NoError(t, err)
	require.Nil(t, event)

	claude := `{"session_id":"s1","hook_event_name":"UserPromptSubmit","prompt":"hi"}`
	event, err = ag.ParseHookEvent(context.Background(), HookNameUserPromptSubmit, strings.NewReader(claude))
	require.NoError(t, err)
	require.NotNil(t, event)
	require.Equal(t, "s1", event.SessionID)
}
