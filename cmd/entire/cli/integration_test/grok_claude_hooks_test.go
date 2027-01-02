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
