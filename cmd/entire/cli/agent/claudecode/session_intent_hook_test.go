package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agentpkg "github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/stretchr/testify/require"
)

func sessionIntentHookCommand() string {
	return agentpkg.WrapProductionSilentHookCommand("entire hooks claude-code " + HookNameSessionIntent)
}

// A fresh install runs the session-intent hook only for Bash echo calls, in
// the background, so a Bash call that is not an echo never starts Entire.
func TestInstallHooks_SessionIntentHook(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	settings := readClaudeSettings(t, tempDir)
	hook, ok := lookupHook(settings.Hooks.PostToolUse, "Bash", sessionIntentHookCommand())
	require.True(t, ok, "session-intent hook not installed under the Bash matcher: %+v", settings.Hooks.PostToolUse)
	require.Equal(t, "Bash(echo *)", hook.If)
	require.NotNil(t, hook.Async)
	require.True(t, *hook.Async)
	require.Zero(t, hook.Timeout, "Claude Code does not enforce a timeout on an async hook")

	before, err := os.ReadFile(filepath.Join(tempDir, ".claude", ClaudeSettingsFileName))
	require.NoError(t, err)
	count, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Zero(t, count, "a second install must add nothing")
	after, err := os.ReadFile(filepath.Join(tempDir, ".claude", ClaudeSettingsFileName))
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

// A user's own Bash hook keeps its if and async values through an install, and
// uninstall removes only Entire's entry.
func TestInstallHooks_SessionIntentHook_KeepsUserBashHook(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	writeSettingsFile(t, tempDir, `{
  "hooks": {
    "PostToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "echo mine", "if": "Bash(git *)", "async": false, "custom": 1}]}
    ]
  }
}`)

	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	settings := readClaudeSettings(t, tempDir)
	mine, ok := lookupHook(settings.Hooks.PostToolUse, "Bash", "echo mine")
	require.True(t, ok)
	require.Equal(t, "Bash(git *)", mine.If)
	assertHookExists(t, settings.Hooks.PostToolUse, "Bash", sessionIntentHookCommand(), "session-intent hook")
	raw, err := os.ReadFile(filepath.Join(tempDir, ".claude", ClaudeSettingsFileName))
	require.NoError(t, err)
	require.Contains(t, string(raw), `"custom": 1`)
	require.Contains(t, string(raw), `"async": false`, "an explicit async false the user wrote survives")

	require.NoError(t, a.UninstallHooks(context.Background()))
	settings = readClaudeSettings(t, tempDir)
	assertNoEntireHookCommand(t, settings.Hooks.PostToolUse, sessionIntentHookCommand())
	_, ok = lookupHook(settings.Hooks.PostToolUse, "Bash", "echo mine")
	require.True(t, ok, "uninstall must keep the user's Bash hook")
}

// A config an older CLI wrote, without the session-intent hook, is outdated so
// `entire status` and `entire doctor` point at the fix.
func TestCheckHookConfig_Outdated_MissingSessionIntentHook(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	settingsPath := filepath.Join(tempDir, ".claude", ClaudeSettingsFileName)
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	var settings, hooks map[string]json.RawMessage
	var postToolUse []ClaudeHookMatcher
	require.NoError(t, json.Unmarshal(data, &settings))
	require.NoError(t, json.Unmarshal(settings["hooks"], &hooks))
	require.NoError(t, json.Unmarshal(hooks["PostToolUse"], &postToolUse))
	postToolUse = slices.DeleteFunc(postToolUse, func(m ClaudeHookMatcher) bool { return m.Matcher == "Bash" })
	hooks["PostToolUse"], err = json.Marshal(postToolUse)
	require.NoError(t, err)
	settings["hooks"], err = json.Marshal(hooks)
	require.NoError(t, err)
	data, err = json.Marshal(settings)
	require.NoError(t, err)
	writeSettingsFile(t, tempDir, string(data))

	require.Equal(t, HooksOutdated, CheckHookConfig(context.Background()))
	_, err = a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, HooksCurrent, CheckHookConfig(context.Background()))
}

func TestParseHookEvent_SessionIntent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      string
		wantIntent string
	}{
		{
			name:       "standalone echo",
			input:      `{"session_id":"s1","tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"echo \"Entire-Session-Intent: ship the intent sender\""}}`,
			wantIntent: "ship the intent sender",
		},
		{
			name:  "subagent echo is ignored",
			input: `{"session_id":"s1","agent_id":"a1","agent_type":"Explore","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: not mine\""}}`,
		},
		{
			name:  "chained echo publishes nothing",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: x\"; ls"}}`,
		},
		{
			name:  "expansion publishes nothing",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: $HOME\""}}`,
		},
		{
			name:  "echo without the marker",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo hello"}}`,
		},
		{
			name:  "marker in another tool",
			input: `{"session_id":"s1","tool_name":"Write","tool_input":{"command":"echo \"Entire-Session-Intent: x\""}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			event, err := (&ClaudeCodeAgent{}).ParseHookEvent(context.Background(), HookNameSessionIntent, strings.NewReader(tt.input))
			require.NoError(t, err)
			if tt.wantIntent == "" {
				require.Nil(t, event)
				return
			}
			require.NotNil(t, event)
			require.Equal(t, agentpkg.ToolUse, event.Type)
			require.Equal(t, "s1", event.SessionID)
			require.Equal(t, tt.wantIntent, event.SessionIntent)
		})
	}
}

// The hook is registered as a subcommand.
func TestHookNames_IncludesSessionIntent(t *testing.T) {
	t.Parallel()
	require.Contains(t, (&ClaudeCodeAgent{}).HookNames(), HookNameSessionIntent)
}
