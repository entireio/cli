//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/stretchr/testify/require"
)

// stillHereCase is one agent's tool hook, run for a session whose intent
// entire-api already holds.
type stillHereCase struct {
	name      string
	agentName string
	agentType string
	hook      string
	sessionID string
	payload   func(sessionID string) map[string]any
}

func stillHereCases() []stillHereCase {
	codex := func(name, tool, agentID string, input any) stillHereCase {
		return stillHereCase{name: name, agentName: "codex", agentType: "Codex", hook: "post-tool-use", sessionID: "codex-session-1",
			payload: func(id string) map[string]any {
				p := map[string]any{"session_id": id, "turn_id": "t", "cwd": "", "tool_name": tool, "tool_use_id": "c1",
					"tool_input": input, "tool_response": ""}
				if agentID != "" {
					// A subagent's calls carry the root's session_id: while the
					// parent waits on it, they are the session's only activity.
					p["agent_id"], p["agent_type"] = agentID, "worker"
				}
				return p
			}}
	}
	claude := func(name, tool, agentID string) stillHereCase {
		return stillHereCase{name: name, agentName: agentClaudeCode, agentType: "Claude Code", hook: "session-intent", sessionID: "claude-session-1",
			payload: func(id string) map[string]any {
				p := map[string]any{"session_id": id, "tool_name": tool, "tool_use_id": "toolu_1", "tool_input": map[string]any{"file_path": "x"}}
				if agentID != "" {
					p["agent_id"], p["agent_type"] = agentID, "Explore"
				}
				return p
			}}
	}
	return []stillHereCase{
		claude("claude read call", "Read", ""),
		claude("claude subagent call", "Grep", "a1"),
		{name: "claude MCP call", agentName: agentClaudeCode, agentType: "Claude Code", hook: "session-intent", sessionID: "claude-session-1",
			payload: func(id string) map[string]any {
				// A full PostToolUse payload: an MCP result is a list of
				// content blocks, not an object.
				return map[string]any{"session_id": id, "transcript_path": "", "cwd": "", "permission_mode": "default",
					"hook_event_name": "PostToolUse", "tool_name": "mcp__linear__get_issue", "tool_use_id": "toolu_2",
					"tool_input": map[string]any{"id": "x"}, "tool_response": []any{map[string]any{"type": "text", "text": "done"}}}
			}},
		codex("codex shell call", "Bash", "", map[string]any{"command": "go test ./..."}),
		codex("codex MCP call", "mcp__linear__get_issue", "", map[string]any{"id": "x"}),
		codex("codex subagent call", "Bash", "child", map[string]any{"command": "ls"}),
		// The plugin calls the hook without a command for a tool call.
		{name: "opencode tool call", agentName: "opencode", agentType: "OpenCode", hook: "session-intent", sessionID: "ses_opencode1",
			payload: func(id string) map[string]any { return map[string]any{"session_id": id} }},
		{name: "pi tool result", agentName: "pi", agentType: "Pi", hook: "session_intent", sessionID: "pi-session-1",
			payload: func(id string) map[string]any { return map[string]any{"type": "session_intent", "session_id": id} }},
	}
}

func stillHereCaseNamed(t *testing.T, name string) stillHereCase {
	t.Helper()
	for _, tc := range stillHereCases() {
		if tc.name == name {
			return tc
		}
	}
	t.Fatalf("no still-here case %q", name)
	return stillHereCase{}
}

// seedSentIntent records an intent entire-api accepted 20 minutes ago, so a
// still-here is due.
func seedSentIntent(t *testing.T, env *TestEnv, sessionID string) {
	t.Helper()
	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	old := time.Now().Add(-20 * time.Minute)
	state.SessionIntent = &session.IntentState{Text: "ship it", SetAt: old, SentText: "ship it", SeenAt: &old, SpawnedAt: &old}
	require.NoError(t, env.WriteSessionState(sessionID, state))
}

func runStillHereHook(t *testing.T, env *TestEnv, tc stillHereCase) {
	t.Helper()
	input, err := json.Marshal(tc.payload(tc.sessionID))
	require.NoError(t, err)
	out := env.newHookRunner().runAgentHookWithOutput(tc.agentName, tc.hook, input)
	require.NoError(t, out.Err, "stdout: %s\nstderr: %s", out.Stdout, out.Stderr)
}

func setupStillHereCase(t *testing.T, tc stillHereCase) (*TestEnv, *sessionIntentServer) {
	t.Helper()
	env, server := newSessionIntentEnv(t)
	writeAgentState(t, env, tc.sessionID, tc.agentType)
	seedSentIntent(t, env, tc.sessionID)
	return env, server
}

// Through a long turn, any tool call tells entire-api the session is still
// here once the last send is 15 minutes old, not only turn start and end.
func TestSessionIntent_ToolCallSendsStillHere(t *testing.T) {
	t.Parallel()
	for _, tc := range stillHereCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, server := setupStillHereCase(t, tc)

			runStillHereHook(t, env, tc)
			require.True(t, spawnedRecently(t, env, tc.sessionID), "a tool call must start a sender for a due still-here")
			waitForRefusedHookSender(t, env)

			runSender(t, env, tc.sessionID)
			posts := server.recordedPosts()
			require.Len(t, posts, 1)
			require.Empty(t, posts[0].Body, "still-here is an empty body")
		})
	}
}

// A Codex apply_patch call still records the files it touched, and counts as
// activity too.
func TestSessionIntent_CodexPatchTracksFilesAndSendsStillHere(t *testing.T) {
	t.Parallel()
	tc := stillHereCaseNamed(t, "codex shell call")
	env, _ := setupStillHereCase(t, tc)
	env.WriteFile("patched.txt", "patched\n")
	tc.payload = func(id string) map[string]any {
		return map[string]any{"session_id": id, "turn_id": "t", "cwd": env.RepoDir, "tool_name": "apply_patch", "tool_use_id": "c2",
			"tool_input": map[string]any{"command": "*** Begin Patch\n*** Add File: patched.txt\n+patched\n*** End Patch\n"}}
	}

	runStillHereHook(t, env, tc)

	require.True(t, spawnedRecently(t, env, tc.sessionID))
	waitForRefusedHookSender(t, env)
	state, err := env.GetSessionState(tc.sessionID)
	require.NoError(t, err)
	require.Contains(t, state.FilesTouched, "patched.txt")
}

// A tool call with nothing due must leave session state as it was: the hook
// runs on every call, and Codex waits on it.
func TestSessionIntent_ToolCallNotDueChangesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range stillHereCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, server := setupStillHereCase(t, tc)
			state, err := env.GetSessionState(tc.sessionID)
			require.NoError(t, err)
			now := time.Now()
			state.SessionIntent.SeenAt = &now
			require.NoError(t, env.WriteSessionState(tc.sessionID, state))
			statePath := filepath.Join(env.RepoDir, ".git", "entire-sessions", tc.sessionID+".json")
			before, err := os.ReadFile(statePath)
			require.NoError(t, err)

			runStillHereHook(t, env, tc)

			after, err := os.ReadFile(statePath)
			require.NoError(t, err)
			require.True(t, bytes.Equal(before, after), "session state must not change")
			require.Empty(t, server.recordedPosts())
			if tc.hook != "post-tool-use" {
				// The session-intent hook runs on every tool call, so it
				// must not add a log line to the never-rotated log each time.
				logData, err := os.ReadFile(filepath.Join(env.RepoDir, ".entire", "logs", "entire.log"))
				if err == nil {
					require.NotContains(t, string(logData), "redaction configured")
				}
			}
		})
	}
}

// Tool calls start no sender where turn hooks would start none either.
func TestSessionIntent_ToolCallSendsNothing(t *testing.T) {
	t.Parallel()
	tc := stillHereCaseNamed(t, "claude read call")

	t.Run("setting off", func(t *testing.T) {
		t.Parallel()
		env, _ := setupStillHereCase(t, tc)
		env.PatchSettings(map[string]any{"disable_session_intent": true})
		runStillHereHook(t, env, tc)
		require.False(t, spawnedRecently(t, env, tc.sessionID))
	})

	t.Run("review session", func(t *testing.T) {
		t.Parallel()
		env, _ := setupStillHereCase(t, tc)
		state, err := env.GetSessionState(tc.sessionID)
		require.NoError(t, err)
		state.Kind = session.KindAgentReview
		require.NoError(t, env.WriteSessionState(tc.sessionID, state))
		runStillHereHook(t, env, tc)
		require.False(t, spawnedRecently(t, env, tc.sessionID))
	})

	t.Run("session ended", func(t *testing.T) {
		t.Parallel()
		env, _ := setupStillHereCase(t, tc)
		state, err := env.GetSessionState(tc.sessionID)
		require.NoError(t, err)
		ended := time.Now().Add(-time.Minute)
		state.SessionIntent.EndedAt = &ended
		state.SessionIntent.EndedSent = true
		require.NoError(t, env.WriteSessionState(tc.sessionID, state))
		runStillHereHook(t, env, tc)
		require.False(t, spawnedRecently(t, env, tc.sessionID))
	})

	t.Run("another agent's session", func(t *testing.T) {
		t.Parallel()
		env, _ := setupStillHereCase(t, tc)
		state, err := env.GetSessionState(tc.sessionID)
		require.NoError(t, err)
		state.AgentType = "Codex"
		require.NoError(t, env.WriteSessionState(tc.sessionID, state))
		runStillHereHook(t, env, tc)
		require.False(t, spawnedRecently(t, env, tc.sessionID))
	})

	t.Run("no session state", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		runStillHereHook(t, env, tc)
		_, err := os.Stat(filepath.Join(env.RepoDir, ".git", "entire-sessions", tc.sessionID+".json"))
		require.ErrorIs(t, err, os.ErrNotExist, "a tool call creates no session state")
	})
}

// A sender started before the session was stopped sends nothing once it reads
// the stopped state: no "still here" for a session that is gone.
func TestSessionIntent_SenderSendsNothingForStoppedSession(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	seedSentIntent(t, env, sessionID)
	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	ended := time.Now().Add(-time.Minute)
	state.Phase = session.PhaseEnded
	state.EndedAt = &ended
	require.NoError(t, env.WriteSessionState(sessionID, state))

	runSender(t, env, sessionID)

	require.Empty(t, server.recordedPosts())
}

// waitForRefusedHookSender waits for the detached sender a hook started to log
// its refusal (see newSessionIntentEnv), so it is no longer writing into the
// repository when the test's temp directories are removed.
func waitForRefusedHookSender(t *testing.T, env *TestEnv) {
	t.Helper()
	logPath := filepath.Join(env.RepoDir, ".entire", "logs", "entire.log")
	deadline := time.Now().Add(20 * time.Second)
	for {
		data, err := os.ReadFile(logPath)
		if err == nil && strings.Contains(string(data), "session intent send refused") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hook's detached sender logged no refusal; log:\n%s", data)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
