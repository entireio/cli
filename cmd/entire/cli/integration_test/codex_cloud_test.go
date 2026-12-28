//go:build integration

package integration

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Exercise the real CLI with synthetic Codex events. The bare Git remote
// supports refs/entire/*; no claim about a hosted proxy follows from this.
func TestCodexCloudCaptureAndDelivery(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.CheckpointStore = StoreGitRefs
	env.PatchSettings(gitRefsSettings)
	remote := env.SetupBareRemote()
	const id = "codex-cloud-round-trip"
	env.ExtraEnv = append(env.ExtraEnv, "CODEX_CAAS_SESSION_ID=sample-machine", "CODEX_ENVIRONMENT_ID=sample-env", "CODEX_SESSION_ID="+id)
	check := func(want string) {
		t.Helper()
		var report struct {
			Cloud struct {
				State string `json:"state"`
			} `json:"codex_cloud"`
			Backend string `json:"checkpoint_backend"`
		}
		out := env.RunCLI("status", "--json")
		require.NoError(t, json.Unmarshal([]byte(out), &report), out)
		require.Equal(t, want, report.Cloud.State, out)
		require.Equal(t, "git-refs", report.Backend)
		require.NotContains(t, out, "sample-machine")
	}
	check("unobserved")
	require.Contains(t, env.RunCLI("status"), "No session record for this Codex caller")
	rollout := filepath.Join(env.RepoDir, ".entire", "tmp", "cloud-rollout.jsonl")
	appendLines(t, rollout, `{"type":"session_meta","payload":{"id":"`+id+`","thread_source":"user"}}`)
	hook := codexHooker(t, env.RepoDir, id, rollout)
	const prompt = "Create the cloud delivery sample"
	hook("user-prompt-submit", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": prompt})
	check("active")
	env.WriteFile("sample.txt", "sample\n")
	applyPatchHook(hook, "call_sample", "*** Begin Patch\n*** Add File: sample.txt\n+sample\n*** End Patch\n")
	hook("stop", map[string]any{"hook_event_name": "Stop"})
	check("recorded")
	var current struct {
		Turns int `json:"turns"`
	}
	require.NoError(t, json.Unmarshal([]byte(env.RunCLI("session", "current", "--json")), &current))
	require.Equal(t, 1, current.Turns)
	env.GitCommitWithHooks("Add sample", "sample.txt")
	cp := env.GetLatestCheckpointIDFromHistory()
	require.NotEmpty(t, cp)
	require.Contains(t, env.RunCLI("status"), "Verify checkpoint delivery")
	env.GitPushWithHooks("origin", "HEAD")
	require.True(t, env.CheckpointExistsOnRemote(remote, cp))
	clone := env.CloneFrom(remote)
	clone.PatchSettings(gitRefsSettings)
	require.False(t, clone.CheckpointsPresentLocally())
	out := clone.RunCLI("checkpoint", "explain", "--checkpoint", cp)
	require.Contains(t, out, cp)
	require.Contains(t, out, prompt)
	require.Contains(t, out, id)
}

func TestCodexCloudManualPolicy(t *testing.T) {
	t.Parallel()
	env := newOutgoingEnv(t)
	env.ExtraEnv = append(env.ExtraEnv, "CODEX_CAAS_SESSION_ID=machine", "CODEX_ENVIRONMENT_ID=environment")
	remote := env.SetupBareRemote()
	setCheckpointPushPolicy(t, env, "manual")
	cp := createCheckpointedCommit(t, env, "Add sample", "example.txt", "sample", "Add sample")
	env.GitPushWithHooks("origin", "HEAD")
	require.Empty(t, remoteCheckpointIDs(t, remote))
	require.Contains(t, env.RunCLI("status"), "Verify checkpoint delivery")
	require.Contains(t, env.RunCLI("checkpoint", "list", "--outgoing", "--json"), cp)
}
