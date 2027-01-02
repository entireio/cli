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
