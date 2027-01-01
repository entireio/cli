//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// Grok 2 names no transcript at turn start, can keep it in a directory whose
// name Entire cannot work out, and keeps usage in a file of its own. A commit
// Grok makes mid-turn still gets the transcript, the tokens and the model.
func TestGrok_AgentHostSession(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		t.Helper()
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		home := t.TempDir()
		env.ExtraEnv = slices.Concat(env.ExtraEnv, []string{"GROK_HOME=" + home, "GROK_AGENT_HOST_BACKEND=1"})
		const id, childID = "0ccbb1cc-ebb0-460f-b6b3-a64d34d20570", "5e7da794-9f06-4962-b133-db2762e56b28"
		host := filepath.Join(home, "agent-host")
		dir := filepath.Join(host, "projects", "shortened-3139fcc", "agent-transcripts", id)
		transcript := filepath.Join(dir, id+".jsonl")
		child := filepath.Join(dir, "subagents", childID, childID+".jsonl")
		write := func(path, content string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		}
		hook := func(verb, session, ref, fields string) {
			t.Helper()
			cmd := execx.NonInteractive(t.Context(), getTestBinary(), "hooks", "grok", verb)
			cmd.Dir, cmd.Env = env.RepoDir, env.cliEnv()
			if ref != "" {
				fields += fmt.Sprintf(`,"transcriptPath":%q`, ref)
			}
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"hookEventName":%q,"sessionId":%q,"cwd":%q,"promptId":"p"%s}`,
				strings.ReplaceAll(verb, "-", "_"), session, env.RepoDir, fields))
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s: %s", verb, out)
		}

		file := filepath.Join(env.RepoDir, "hello.txt")
		wrote := fmt.Sprintf(`{"role":"user","message":{"content":[{"type":"text","text":"<user_query>\nwrite hello\n</user_query>"}]}}
{"role":"assistant","message":{"content":[{"type":"tool_use","id":"c","name":"Write","input":{"path":%q,"contents":"hello\n"}}]}}
`, file)
		write(filepath.Join(host, "sessions", id, "grok-session-model"), "grok-4.7")
		hook("user-prompt-submit", id, "", `,"prompt":"write hello"`)

		// A subagent runs first and reports to its parent.
		hook("user-prompt-submit", childID, "", `,"prompt":"read it","subagentType":"general-purpose"`)
		write(child, `{"role":"user","message":{"content":[{"type":"text","text":"read it"}]}}`+"\n")
		hook("subagent-stop", childID, child, `,"subagentType":"general-purpose"`)
		parent, err := env.GetSessionState(id)
		require.NoError(t, err)
		require.Len(t, parent.TaskRecords, 1)
		require.Equal(t, "general-purpose", parent.TaskRecords[0].SubagentType)
		require.Equal(t, child, parent.TaskRecords[0].DeclaredTranscriptPath)

		env.WriteFile("hello.txt", "hello\n")
		write(transcript, wrote)
		hook("post-tool-use", id, transcript, fmt.Sprintf(`,"toolName":"write","toolUseId":"call-1-0\nfc_1_0","toolInput":{"file_path":%q}`, file))
		env.GitCommitWithHooksAsAgent("Add hello", "hello.txt")
		write(transcript, wrote+`{"role":"assistant","message":{"content":[{"type":"text","text":"All done."}]}}`+"\n")
		write(filepath.Join(host, "sessions", id, "usage.json"), `{"session":{"inputTokens":130,"cachedReadTokens":20,"outputTokens":9,"modelCalls":3},
"turns":[{"turnId":"usage:`+childID+`:1:0:2","inputTokens":30,"outputTokens":2,"modelCalls":1},
{"turnId":"p","inputTokens":100,"cachedReadTokens":20,"outputTokens":7,"modelCalls":2}]}`)
		hook("stop", id, transcript, `,"reason":"end_turn"`)
		hook("session-end", id, transcript, "")

		cp := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
		require.NotEmpty(t, cp)
		stored := func(name string) string {
			t.Helper()
			object := checkpointRefPrefix + cp[len(cp)-2:] + "/" + cp + ":" + name
			if backend == StoreGitBranch {
				object = paths.MetadataBranchName + ":" + cp[:2] + "/" + cp[2:] + "/" + name
			}
			return gitOutput(t, env.RepoDir, "show", object)
		}
		require.Contains(t, stored("0/full.jsonl"), "All done.")
		var meta checkpoint.Metadata
		require.NoError(t, json.Unmarshal([]byte(stored("0/metadata.json")), &meta))
		require.Equal(t, "Grok Build", string(meta.Agent))
		require.Equal(t, "grok-4.7", meta.Model)
		require.NotNil(t, meta.TokenUsage)
		require.Equal(t, 80, meta.TokenUsage.InputTokens)
		require.Equal(t, 20, meta.TokenUsage.CacheReadTokens)
		require.Equal(t, 7, meta.TokenUsage.OutputTokens)
		require.NotNil(t, meta.TokenUsage.SubagentTokens)
		require.Equal(t, 30, meta.TokenUsage.SubagentTokens.InputTokens)

		state, err := env.GetSessionState(id)
		require.NoError(t, err)
		require.Equal(t, transcript, state.TranscriptPath)
	})
}
