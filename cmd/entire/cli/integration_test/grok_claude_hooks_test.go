//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Grok Build runs the hooks in Claude Code's settings too. A Grok turn sent to
// them is not recorded as a Claude Code session, wherever in the repository
// Grok was started.
func TestClaudeHooks_IgnoreGrokTurn(t *testing.T) {
	t.Parallel()
	for _, start := range []string{".", "sub"} {
		t.Run(start, func(t *testing.T) {
			t.Parallel()
			env := NewFeatureBranchEnv(t)
			cwd := filepath.Join(env.RepoDir, start)
			require.NoError(t, os.MkdirAll(cwd, 0o750))
			runner := NewHookRunner(cwd, env.ClaudeProjectDir, t)

			const id = "01a2c3f7-1042-7683-88c8-2b65edf62297"
			send := func(verb, event string) {
				t.Helper()
				payload, err := json.Marshal(map[string]string{
					"hookEventName": event, "sessionId": id, "session_id": id, "cwd": cwd, "prompt": "make a file",
				})
				require.NoError(t, err)
				require.NoError(t, runner.runHookInRepoDir(verb, payload))
			}
			send("session-start", "session_start")
			send("user-prompt-submit", "user_prompt_submit")
			send("stop", "stop")

			state, err := env.GetSessionState(id)
			require.NoError(t, err)
			require.Nil(t, state)
		})
	}
}

// A Grok that spelled the event as Claude Code does is still told apart by
// GROK_SESSION_ID: the session it names is Grok's, and a Claude Code session
// started from inside Grok, which inherits the variable, is still recorded.
func TestClaudeHooks_IgnoreGrokSessionFromEnv(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	runner := NewHookRunner(env.RepoDir, env.ClaudeProjectDir, t)

	const grokID = "01a2c3f7-1042-7683-88c8-2b65edf62297"
	const claudeID = "5b1f0c7e-8a49-4d0f-9d55-3f0a6a4f3c21"
	send := func(id string) {
		t.Helper()
		payload, err := json.Marshal(map[string]string{
			"hookEventName": "UserPromptSubmit", "session_id": id, "cwd": env.RepoDir, "prompt": "make a file",
		})
		require.NoError(t, err)
		require.NoError(t, runner.runHookInRepoDirWithExtraEnv("user-prompt-submit", payload, []string{"GROK_SESSION_ID=" + grokID}))
	}
	send(grokID)
	send(claudeID)

	state, err := env.GetSessionState(grokID)
	require.NoError(t, err)
	require.Nil(t, state)
	state, err = env.GetSessionState(claudeID)
	require.NoError(t, err)
	require.NotNil(t, state)
}
