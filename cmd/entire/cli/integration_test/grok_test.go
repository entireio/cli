//go:build integration

package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/execx"
)

// With global enable on, Grok's user-level hooks record a repository nobody
// enabled. Once the repository has its own hooks they step aside, but only when
// Grok runs those, which takes a trusted folder.
func TestGlobalEnable_Grok(t *testing.T) {
	t.Parallel()
	env := newNeverEnabledRepo(t)
	extra, _ := userTierEnv(t, `{"global_enable": true}`)
	home := t.TempDir()
	env.ExtraEnv = slices.Concat(extra, agentFreeEnv(), []string{"GROK_HOME=" + home, "GROK_FOLDER_TRUST="})

	env.RunCLI("version")
	hooks, err := os.ReadFile(filepath.Join(home, "hooks", "entire.json"))
	if err != nil || !strings.Contains(string(hooks), "hooks grok --scope=user/v1 stop") {
		t.Fatalf("entire version did not install user-level Grok hooks (err=%v):\n%s", err, hooks)
	}

	store := filepath.Join(home, "sessions", "group")
	turn := func(id, file string) {
		t.Helper()
		dir := filepath.Join(store, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		env.WriteFile(file, "x\n")
		path := filepath.Join(env.RepoDir, file)
		transcript := filepath.Join(dir, "updates.jsonl")
		lines := fmt.Sprintf(`{"timestamp":1,"params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"write %[2]s"}}}}
{"timestamp":2,"params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c","kind":"edit","status":"completed","content":[{"type":"diff","path":%[1]q,"oldText":"","newText":"x\n"}]}}}
`, path, file)
		if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		hook := func(verb, fields string) {
			t.Helper()
			cmd := execx.NonInteractive(t.Context(), getTestBinary(), "hooks", "grok", "--scope=user/v1", verb)
			cmd.Dir, cmd.Env = env.RepoDir, env.cliEnv()
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"sessionId":%q,"cwd":%q,"promptId":"p","transcriptPath":%q,%s}`,
				id, env.RepoDir, transcript, fields))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", verb, err, out)
			}
		}
		hook("user-prompt-submit", fmt.Sprintf(`"hookEventName":"user_prompt_submit","prompt":"write %s"`, file))
		hook("stop", `"hookEventName":"stop","reason":"end_turn"`)
	}
	recorded := func(id string) bool {
		t.Helper()
		state, err := env.GetSessionState(id)
		return err == nil && state != nil
	}

	turn("grok-global", "a.txt")
	if !recorded("grok-global") {
		t.Fatal("never-enabled repository not recorded")
	}
	env.GitCommitWithHooks("Add a.txt", "a.txt")
	if env.GetCheckpointIDFromCommitMessage(env.GetHeadHash()) == "" {
		t.Error("commit not linked to a checkpoint")
	}

	env.RunCLI("enable", "--agent", "grok", "--telemetry=false")
	turn("grok-untrusted", "b.txt")
	if !recorded("grok-untrusted") {
		t.Error("Grok skips the project's hooks in an untrusted folder, and the user-level ones stepped aside too")
	}

	trust := fmt.Sprintf("[folders.%q]\ntrusted = true\n", filepath.ToSlash(env.RepoDir))
	if err := os.WriteFile(filepath.Join(home, "trusted_folders.toml"), []byte(trust), 0o600); err != nil {
		t.Fatal(err)
	}
	turn("grok-trusted", "c.txt")
	if recorded("grok-trusted") {
		t.Error("user-level hook recorded a session the trusted project hooks record")
	}
}
