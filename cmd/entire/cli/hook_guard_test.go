package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// TestShouldSkipForwardedHook_TranscriptBelongsToOtherAgent verifies the
// cross-agent guard for hooks that arrive at the wrong agent. When Cursor IDE
// invokes Claude Code hooks (because .cursor/hooks.json is missing — see
// issue #1262), the hook payload's transcript_path is inside Cursor's session
// directory. The firing agent (claude-code) must skip dispatch so the session
// isn't claimed for the wrong agent.
func TestShouldSkipForwardedHook_TranscriptBelongsToOtherAgent(t *testing.T) {
	setupStopTestRepo(t)
	cursorDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CURSOR_PROJECT_DIR", cursorDir)

	cursorTranscript := filepath.Join(cursorDir, "abc-session", "abc-session.jsonl")

	claudeAgent, err := agent.Get(agent.AgentNameClaudeCode)
	require.NoError(t, err)

	event := &agent.Event{
		Type:       agent.SessionStart,
		SessionID:  "abc-session",
		SessionRef: cursorTranscript,
	}

	require.True(t,
		shouldSkipForwardedHook(context.Background(), claudeAgent, event),
		"claude-code must skip: transcript_path is in Cursor's session dir")
}

// TestShouldSkipForwardedHook_TranscriptBelongsToFiringAgent verifies the
// guard does not fire when the transcript path is in the firing agent's own
// session directory — that's the normal case (Cursor → cursor hook).
func TestShouldSkipForwardedHook_TranscriptBelongsToFiringAgent(t *testing.T) {
	setupStopTestRepo(t)
	cursorDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CURSOR_PROJECT_DIR", cursorDir)

	cursorTranscript := filepath.Join(cursorDir, "abc", "abc.jsonl")

	cursorAgent, err := agent.Get(agent.AgentNameCursor)
	require.NoError(t, err)

	event := &agent.Event{
		Type:       agent.SessionStart,
		SessionID:  "abc",
		SessionRef: cursorTranscript,
	}

	require.False(t,
		shouldSkipForwardedHook(context.Background(), cursorAgent, event),
		"cursor must not skip its own session")
}

// TestExecuteAgentHook_SkipsWhenTranscriptPathBelongsToOtherAgent reproduces
// issue #1262: only .claude/settings.json is installed, so Cursor IDE invokes
// `entire hooks claude-code session-start` with a Cursor-shaped payload. The
// transcript_path inside Cursor's session dir proves the session is Cursor's,
// so executeAgentHook must short-circuit before SessionStart runs. Otherwise
// StoreAgentTypeHint would claim the session for claude-code.
func TestExecuteAgentHook_SkipsWhenTranscriptPathBelongsToOtherAgent(t *testing.T) {
	setupStopTestRepo(t)

	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(cwd, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(cwd, ".entire", "settings.json"),
		[]byte(`{"enabled":true}`),
		0o644,
	))

	cursorDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CURSOR_PROJECT_DIR", cursorDir)
	cursorTranscript := filepath.Join(cursorDir, "abc-session", "abc-session.jsonl")

	payload, err := json.Marshal(map[string]string{
		"session_id":      "abc-session",
		"transcript_path": cursorTranscript,
	})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	cmd.SetIn(bytes.NewReader(payload))
	cmd.SetContext(context.Background())

	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, "session-start", false))

	// State file must not exist — the guard skipped before SessionStart ran.
	statePath := filepath.Join(cwd, ".git", "entire-sessions", "abc-session.json")
	_, statErr := os.Stat(statePath)
	require.True(t, os.IsNotExist(statErr), "session state must not be created when the hook is forwarded from another agent (got: %v)", statErr)

	// Agent hint file must not exist either — it's the precursor to AgentType=ClaudeCode.
	hintPath := filepath.Join(cwd, ".git", "entire-sessions", "abc-session.agent")
	_, hintErr := os.Stat(hintPath)
	require.True(t, os.IsNotExist(hintErr), "agent hint must not be written when the hook is forwarded (got: %v)", hintErr)
}

// setupDevinPluginTest prepares a repository and an entire-agent-devin plugin
// that is not yet on $PATH. The plugin reports its hooks as installed while the
// marker file exists and logs each subcommand it is run with.
func setupDevinPluginTest(t *testing.T) (pluginDir, marker, runLog string) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	// The plugin the test registers must not outlive its TempDir.
	t.Cleanup(agent.SnapshotRegistryForTesting())
	setupStopTestRepo(t)
	require.NoError(t, os.MkdirAll(".entire", 0o755))
	writeDevinTestSettings(t, true)

	pluginDir = t.TempDir()
	marker = filepath.Join(pluginDir, "installed")
	runLog = filepath.Join(pluginDir, "ran")
	script := `#!/bin/sh
echo "$1" >> '` + runLog + `'
case "$1" in
  info) echo '{"protocol_version":1,"name":"devin","type":"Devin","description":"d","protected_dirs":[],"hook_names":["stop"],"capabilities":{"hooks":true}}' ;;
  are-hooks-installed) if [ -e '` + marker + `' ]; then echo '{"installed":true}'; else echo '{"installed":false}'; fi ;;
  parse-hook) echo null ;;
  get-session-dir) echo '{"session_dir":"` + pluginDir + `"}' ;;
  resolve-session-file) echo '{"session_file":"` + pluginDir + `/'"$5"'.jsonl"}' ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "entire-agent-devin"), []byte(script), 0o755))
	t.Setenv("DEVIN_PROJECT_DIR", "/repo")
	return pluginDir, marker, runLog
}

func prependPath(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writeDevinTestSettings(t *testing.T, externalAgents bool) {
	t.Helper()
	content := fmt.Sprintf(`{"enabled":true,"external_agents":%t}`, externalAgents)
	require.NoError(t, os.WriteFile(filepath.Join(".entire", "settings.local.json"), []byte(content), 0o600))
}

// Devin runs Claude Code's hooks next to its own, with no transcript path in
// the payload. Claude Code's must step aside only while Devin's own hooks work,
// or the session would not be recorded at all.
func TestShouldSkipForwardedHook_DevinRunsClaudeCodeHooks(t *testing.T) {
	// Cannot use t.Parallel: mutates $PATH, cwd, env, and the agent registry.
	pluginDir, marker, runLog := setupDevinPluginTest(t)
	claude, err := agent.Get(agent.AgentNameClaudeCode)
	require.NoError(t, err)
	cursor, err := agent.Get(agent.AgentNameCursor)
	require.NoError(t, err)
	event := &agent.Event{Type: agent.TurnStart, SessionID: "snowy-efraasia", Prompt: "hi"}
	skips := func(ag agent.Agent, ev *agent.Event) bool {
		return shouldSkipForwardedHook(context.Background(), ag, ev)
	}

	require.False(t, skips(claude, event), "plugin not installed: Claude Code's hook must record the session")

	prependPath(t, pluginDir)
	writeDevinTestSettings(t, false)
	require.False(t, skips(claude, event), "external agents not allowed")
	require.NoFileExists(t, runLog, "a plugin must not run without external_agents")

	writeDevinTestSettings(t, true)
	require.False(t, skips(claude, event), "Devin's hooks not installed here")

	// A Devin plugin can declare Entire's hooks instead of the repository.
	transcript := filepath.Join(pluginDir, event.SessionID+".jsonl")
	require.NoError(t, os.WriteFile(transcript, nil, 0o600))
	require.True(t, skips(claude, event), "Devin's hooks have recorded this session's start")
	other := *event
	other.SessionID = "another-session"
	require.False(t, skips(claude, &other), "Devin's hooks have not fired for this session")
	require.NoError(t, os.Remove(transcript))
	require.NoError(t, strategy.SaveSessionState(context.Background(), &strategy.SessionState{SessionID: event.SessionID, AgentType: "Devin", StartedAt: time.Now()}))
	require.True(t, skips(claude, event), "the session is Devin's")
	require.NoError(t, strategy.ClearSessionState(context.Background(), event.SessionID))
	require.False(t, skips(claude, event))

	require.NoError(t, os.WriteFile(marker, nil, 0o600))
	require.True(t, skips(claude, event), "Devin's own hook handles this event")
	require.False(t, skips(cursor, event), "only Claude Code's hooks are run by Devin")

	devin, err := agent.Get("devin")
	require.NoError(t, err)
	require.False(t, skips(devin, event), "Devin must record its own session")

	nested := *event
	nested.SessionRef = filepath.Join(t.TempDir(), "claude.jsonl")
	require.False(t, skips(claude, &nested), "a Claude Code session started inside Devin names its transcript")

	require.NoError(t, os.Remove(runLog))
	turnEnd := *event
	turnEnd.Type = agent.TurnEnd
	require.False(t, skips(claude, &turnEnd), "left to the dispatcher's ownership check")
	require.NoFileExists(t, runLog, "the plugin must not run for events the dispatcher filters")

	t.Setenv("DEVIN_PROJECT_DIR", "")
	require.False(t, skips(claude, event), "not running under Devin")
}

// The whole hook command: a prompt Devin forwards to Claude Code's hook writes
// no session state or owner hint while Devin's own hooks are installed, and is
// recorded while they are not.
func TestExecuteAgentHook_DevinRunsClaudeCodeHooks(t *testing.T) {
	// Cannot use t.Parallel: mutates $PATH, cwd, env, and the agent registry.
	pluginDir, marker, _ := setupDevinPluginTest(t)
	prependPath(t, pluginDir)
	newCmd := func(payload string) *cobra.Command {
		cmd := &cobra.Command{}
		cmd.SetIn(strings.NewReader(payload))
		cmd.SetOut(io.Discard)
		cmd.SetContext(context.Background())
		return cmd
	}
	sessionFiles := func(sessionID string) []string {
		files, err := filepath.Glob(filepath.Join(".git", "entire-sessions", sessionID+".*"))
		require.NoError(t, err)
		return files
	}

	cmd := newCmd(`{"session_id":"not-installed","prompt":"hi"}`)
	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, "user-prompt-submit", false))
	require.NotEmpty(t, sessionFiles("not-installed"), "Claude Code's hook must record the session")

	require.NoError(t, os.WriteFile(marker, nil, 0o600))
	cmd = newCmd(`{"session_id":"installed"}`)
	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, "session-start", false))
	cmd = newCmd(`{"session_id":"installed","prompt":"hi"}`)
	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, "user-prompt-submit", false))
	require.Empty(t, sessionFiles("installed"), "Devin's own hooks record this session")
}

// An unrelated plugin that hangs must not use up the hook's time before its own
// plugin is loaded: Claude Code's hook has already stepped aside for this one.
func TestHooksCmd_ExternalAgentHookSurvivesStalledPlugin(t *testing.T) {
	// Cannot use t.Parallel: mutates $PATH, cwd, env, and the agent registry.
	pluginDir, _, runLog := setupDevinPluginTest(t)
	prependPath(t, pluginDir)
	saved := hookDiscoveryTimeout
	hookDiscoveryTimeout = 2 * time.Second
	t.Cleanup(func() { hookDiscoveryTimeout = saved })
	// Sorts before devin, so a scan reaches it first and waits out the deadline.
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "entire-agent-aaa"), []byte("#!/bin/sh\nexec sleep 8\n"), 0o755))

	cmd := newHooksCmd()
	cmd.SetIn(strings.NewReader(`{"session_id":"s"}`))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"devin", "stop"})
	require.NoError(t, cmd.ExecuteContext(context.Background()))
	ran, err := os.ReadFile(runLog)
	require.NoError(t, err)
	require.Contains(t, string(ran), "parse-hook", "Devin's hook must reach its plugin")
}

// The other plugins are still loaded, for their protected paths and sessions.
func TestHooksCmd_ExternalAgentHookLoadsOtherPlugins(t *testing.T) {
	// Cannot use t.Parallel: mutates $PATH, cwd, env, and the agent registry.
	pluginDir, _, _ := setupDevinPluginTest(t)
	prependPath(t, pluginDir)
	other := `#!/bin/sh
echo '{"protocol_version":1,"name":"aaa","type":"AAA","description":"d","protected_dirs":[".aaa"],"hook_names":[],"capabilities":{}}'
`
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "entire-agent-aaa"), []byte(other), 0o755))

	cmd := newHooksCmd()
	cmd.SetIn(strings.NewReader(`{"session_id":"s"}`))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"devin", "stop"})
	require.NoError(t, cmd.ExecuteContext(context.Background()))
	require.Contains(t, agent.AllProtectedDirs(), ".aaa")
}
