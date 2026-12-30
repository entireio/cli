//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/stretchr/testify/require"
)

// TestCodexClient_RecordedThroughHooks drives the real Codex hooks from turn
// start through condensation and checks the client stored in the checkpoint's
// session metadata. Codex names its client through the rollout's
// session_meta.originator, so T3CODE_THREAD_ID is never consulted for Codex,
// on turn events or on session start and end: a Codex CLI started from a
// terminal inside T3 Code inherits that variable without being a T3 session.
func TestCodexClient_RecordedThroughHooks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		originator string
		threadEnv  bool
		want       string
	}{
		{name: "T3 Code originator", originator: "T3 Code", want: agent.ClientT3Code},
		{name: "Codex CLI originator inside a T3 terminal", originator: "codex_cli_rs", threadEnv: true, want: ""},
		{name: "no originator, T3 environment", threadEnv: true, want: ""},
		{name: "no originator, no environment", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := NewFeatureBranchEnv(t)

			sessionID := "codex-client"
			rolloutPath := filepath.Join(env.RepoDir, ".entire", "tmp", "codex-rollout.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(rolloutPath), 0o750))
			originator := ""
			if tt.originator != "" {
				originator = `,"originator":"` + tt.originator + `"`
			}
			rollout := `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"` + sessionID + `","thread_source":"user"` + originator + `}}` + "\n" +
				`{"timestamp":"2026-01-01T00:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"add feature.txt"}]}}` + "\n"
			require.NoError(t, os.WriteFile(rolloutPath, []byte(rollout), 0o600))

			runner := NewCodexHookRunner(env.RepoDir, t)
			if tt.threadEnv {
				runner.ExtraEnv = []string{agent.EnvT3CodeThreadID + "=thread-1"}
			}
			hook := func(name string, extra map[string]any) {
				t.Helper()
				in := map[string]any{
					"session_id":      sessionID,
					"transcript_path": rolloutPath,
					"cwd":             env.RepoDir,
					"model":           "gpt-5",
					"permission_mode": "default",
				}
				for k, v := range extra {
					in[k] = v
				}
				b, err := json.Marshal(in)
				require.NoError(t, err)
				require.NoError(t, runner.runCodexHook(name, b))
			}

			// A resumed session fires session-start before any turn; it must not
			// let the environment decide the client.
			hook("session-start", map[string]any{"hook_event_name": "SessionStart", "source": "resume"})
			hook("user-prompt-submit", map[string]any{"prompt": "add feature.txt", "hook_event_name": "UserPromptSubmit"})
			state, err := env.GetSessionState(sessionID)
			require.NoError(t, err)
			require.Equal(t, tt.want, state.Client, "client after turn start")

			env.WriteFile("feature.txt", "hi\n")
			applyPatchHook(hook, "call_1", "*** Begin Patch\n*** Add File: feature.txt\n+hi\n*** End Patch\n")
			hook("stop", map[string]any{"hook_event_name": "Stop"})
			hook("session-end", map[string]any{"hook_event_name": "SessionEnd"})

			env.GitCommitWithHooksAsAgent("Add feature", "feature.txt")
			checkpointID := env.TryGetLatestCheckpointID()
			require.NotEmpty(t, checkpointID, "expected a checkpoint for the committed turn")
			raw, ok := env.ReadFileFromBranch(paths.MetadataBranchName, SessionMetadataPath(checkpointID))
			require.True(t, ok, "session metadata not found")
			var meta struct {
				Client string `json:"client"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &meta))
			require.Equal(t, tt.want, meta.Client, "client in checkpoint session metadata")
		})
	}
}
