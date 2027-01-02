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

// Grok writes a turn's usage only after its last hook of the turn, so a commit
// Grok made has none when the turn ends. It is added to that commit's
// checkpoint at the session's next hook, and each turn is counted once.
func TestGrok_LateUsageReachesTheTurnsCheckpoint(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		t.Helper()
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		home := t.TempDir()
		env.ExtraEnv = slices.Concat(env.ExtraEnv, []string{"GROK_HOME=" + home})
		const id = "grok-late-usage"
		dir := filepath.Join(home, "sessions", "group", id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		transcript := filepath.Join(dir, "updates.jsonl")
		write := func(update string) {
			t.Helper()
			f, err := os.OpenFile(transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = fmt.Fprintf(f, `{"timestamp":1,"params":{"update":%s}}`+"\n", update)
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}
		hook := func(verb, event, fields string) {
			t.Helper()
			cmd := execx.NonInteractive(t.Context(), getTestBinary(), "hooks", "grok", verb)
			cmd.Dir, cmd.Env = env.RepoDir, env.cliEnv()
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"hookEventName":%q,"sessionId":%q,"cwd":%q,"promptId":"p","transcriptPath":%q%s}`,
				event, id, env.RepoDir, transcript, fields))
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s: %s", verb, out)
		}
		start := func(file string) {
			t.Helper()
			hook("user-prompt-submit", "user_prompt_submit", fmt.Sprintf(`,"prompt":"write %s"`, file))
			write(fmt.Sprintf(`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"write %s"}}`, file))
			env.WriteFile(file, file+"\n")
			write(fmt.Sprintf(`{"sessionUpdate":"tool_call_update","toolCallId":%q,"kind":"edit","status":"completed","content":[{"type":"diff","path":%q,"oldText":"","newText":%q}]}`,
				file, filepath.Join(env.RepoDir, file), file+"\n"))
		}
		end := func(input int) {
			t.Helper()
			hook("stop", "stop", `,"reason":"end_turn"`)
			write(fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer %d"}}`, input))
			write(fmt.Sprintf(`{"sessionUpdate":"turn_completed","usage":{"inputTokens":%d,"outputTokens":1,"modelCalls":1}}`, input))
		}
		commit := func(file string) string {
			t.Helper()
			env.GitCommitWithHooksAsAgent("Add "+file, file)
			cp := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
			require.NotEmpty(t, cp)
			return cp
		}
		stored := func(cp, name string) string {
			t.Helper()
			object := checkpointRefPrefix + cp[len(cp)-2:] + "/" + cp + ":" + name
			if backend == StoreGitBranch {
				object = paths.MetadataBranchName + ":" + cp[:2] + "/" + cp[2:] + "/" + name
			}
			return gitOutput(t, env.RepoDir, "show", object)
		}
		// input returns a checkpoint's stored input tokens, which its summary
		// and its session agree on; -1 when it has none.
		input := func(cp string) int {
			t.Helper()
			var summary checkpoint.CheckpointSummary
			var meta checkpoint.Metadata
			require.NoError(t, json.Unmarshal([]byte(stored(cp, "metadata.json")), &summary))
			require.NoError(t, json.Unmarshal([]byte(stored(cp, "0/metadata.json")), &meta))
			require.Equal(t, meta.TokenUsage, summary.TokenUsage)
			require.Contains(t, stored(cp, "0/full.jsonl"), "write ", "transcript kept")
			if meta.TokenUsage == nil {
				return -1
			}
			return meta.TokenUsage.InputTokens
		}

		// Grok commits twice in one turn: the usage is the last commit's.
		start("a.txt")
		first := commit("a.txt")
		env.WriteFile("b.txt", "b\n")
		write(fmt.Sprintf(`{"sessionUpdate":"tool_call_update","toolCallId":"b","kind":"edit","status":"completed","content":[{"type":"diff","path":%q,"oldText":"","newText":"b\n"}]}`,
			filepath.Join(env.RepoDir, "b.txt")))
		second := commit("b.txt")
		end(100)
		require.Equal(t, -1, input(second), "Grok has not written it yet")
		require.NotContains(t, stored(second, "0/full.jsonl"), "answer 100", "nor its answer")

		// An undone turn stays in the checkpoints it committed.
		write(`{"sessionUpdate":"rewind_marker","target_prompt_index":0}`)

		// The next turn adds it, and that turn's own goes to its own commit.
		start("c.txt")
		require.Equal(t, -1, input(first))
		require.Equal(t, 100, input(second))
		for _, cp := range []string{first, second} {
			require.Contains(t, stored(cp, "0/full.jsonl"), "answer 100")
			require.NotContains(t, stored(cp, "0/full.jsonl"), "rewind_marker")
		}
		third := commit("c.txt")
		end(20)

		// A turn whose work the user commits afterwards is counted there.
		start("d.txt")
		end(3)
		env.GitCommitWithHooks("Add d.txt", "d.txt")
		fourth := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
		require.Equal(t, 20, input(third))
		require.Equal(t, 3, input(fourth))

		// A checkpoint that is gone cannot take its turn's usage, so the next
		// checkpoint does, once.
		before := gitOutput(t, env.RepoDir, "for-each-ref", "--format=%(objectname)", "refs/heads/"+paths.MetadataBranchName)
		start("lost.txt")
		lost := commit("lost.txt")
		if backend == StoreGitBranch {
			gitOutput(t, env.RepoDir, "update-ref", "refs/heads/"+paths.MetadataBranchName, strings.TrimSpace(before))
		} else {
			gitOutput(t, env.RepoDir, "update-ref", "-d", checkpointRefPrefix+lost[len(lost)-2:]+"/"+lost)
		}
		end(50)
		start("next.txt")
		next := commit("next.txt")
		require.Equal(t, 50, input(next))
		end(5)

		// Nothing follows the last turn but the user amending its commit and the
		// session's end, sent twice.
		start("e.txt")
		require.Equal(t, 55, input(next))
		fifth := commit("e.txt")
		end(7)
		env.WriteFile("e.txt", "amended\n")
		env.GitCommitAmendWithHooks("Add e.txt", "e.txt")
		require.Equal(t, fifth, env.GetCheckpointIDFromCommitMessage(env.GetHeadHash()))
		hook("session-end", "session_end", "")
		hook("session-end", "session_end", "")
		require.Equal(t, 7, input(fifth))
		require.Contains(t, stored(fifth, "0/full.jsonl"), "answer 7")
		require.Equal(t, []int{100, 20, 3}, []int{input(second), input(third), input(fourth)})
	})
}
