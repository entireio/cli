//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

func TestGitPushWithHooks_LegacyShadowBranch(t *testing.T) {
	t.Parallel()
	const shadow = "entire/abcdef1-123456"
	for _, tt := range []struct {
		name   string
		policy string
		args   []string
	}{
		{"all", "automatic", []string{"--all", "origin"}},
		{"mirror", "manual", []string{"--mirror", "origin"}},
		{"renamed destination", "automatic", []string{"origin", shadow + ":refs/heads/copy"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := NewFeatureBranchEnv(t)
			bareDir := env.SetupEmptyNamedBareRemote("origin")
			setCheckpointPushPolicy(t, env, tt.policy)
			testutil.RunGit(t, env.RepoDir, "branch", shadow)

			output, err := gitPushArgs(t, env, tt.args...)
			require.Error(t, err, "git push %v succeeded: %s", tt.args, output)
			require.Contains(t, output, shadow)
			require.Contains(t, output, "entire doctor")
			require.Empty(t, testutil.RunGit(t, bareDir, "for-each-ref"), "the whole push must stop")
		})
	}

	// A shadow branch published before the check existed survives local
	// cleanup as a remote-tracking ref, which a mirror to a new remote sends.
	t.Run("mirror with only a remote-tracking copy", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		bareDir := env.SetupEmptyNamedBareRemote("origin")
		setCheckpointPushPolicy(t, env, "automatic")
		testutil.RunGit(t, env.RepoDir, "update-ref", "refs/remotes/old/"+shadow, "HEAD")

		output, err := gitPushArgs(t, env, "--mirror", "origin")
		require.Error(t, err, "%s", output)
		require.Contains(t, output, "legacy shadow branch old/"+shadow)
		require.Empty(t, testutil.RunGit(t, bareDir, "for-each-ref"), "the whole push must stop")
	})

	t.Run("disabled repository and unsaved ref list", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		bareDir := env.SetupEmptyNamedBareRemote("origin")
		setCheckpointPushPolicy(t, env, "automatic")
		env.PatchSettings(map[string]any{"enabled": false})
		testutil.RunGit(t, env.RepoDir, "branch", shadow)
		output, err := gitPushArgs(t, env, "--all", "origin")
		require.Error(t, err, "%s", output)
		require.Contains(t, output, "legacy shadow branch")

		output, err = gitPushWithUnsavedRefList(t, env, "--mirror", "origin")
		require.Error(t, err, "%s", output)
		require.Contains(t, output, "TMPDIR")
		require.Contains(t, output, "legacy shadow branch "+shadow)
		require.Contains(t, output, "--no-verify")
		require.Empty(t, testutil.RunGit(t, bareDir, "for-each-ref"))
	})

	// A pre-push line from before the hook passed git's ref list cannot see
	// what the push sends, so every push stops while the branches exist.
	t.Run("old hook refuses", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		bareDir := env.SetupEmptyNamedBareRemote("origin")
		setCheckpointPushPolicy(t, env, "automatic")
		push := installOldPrePushHook(t, env)
		require.NotContains(t, push(), "legacy shadow branch")
		before := testutil.RunGit(t, bareDir, "for-each-ref")

		testutil.RunGit(t, env.RepoDir, "branch", shadow)
		env.WriteFile("more.go", "package more")
		env.GitAdd("more.go")
		env.GitCommit("More")
		for _, args := range [][]string{{"origin", "HEAD"}, {"--all", "origin"}} {
			// Not gitPushArgs: it installs the current hook over the old line.
			cmd := execx.NonInteractive(t.Context(), "git", append([]string{"push"}, args...)...)
			cmd.Dir = env.RepoDir
			cmd.Env = env.cliEnv()
			raw, err := cmd.CombinedOutput()
			output := string(raw)
			require.Error(t, err, "git push %v succeeded: %s", args, output)
			require.Equal(t, 1, strings.Count(output, "legacy shadow branch "+shadow), "%s", output)
			require.Contains(t, output, "entire enable")
			require.Contains(t, output, "entire doctor")
		}
		require.Equal(t, before, testutil.RunGit(t, bareDir, "for-each-ref"), "nothing must be sent")

		testutil.RunGit(t, env.RepoDir, "branch", "-D", shadow)
		require.NotContains(t, push(), "legacy shadow branch")
	})

	t.Run("ordinary push and remote deletion", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		bareDir := env.SetupEmptyNamedBareRemote("origin")
		testutil.RunGit(t, env.RepoDir, "branch", shadow)
		env.GitPushWithHooks("origin", "HEAD")
		remoteBranchMatchesHead(t, env, bareDir)
		require.False(t, env.BranchExistsOnRemote(bareDir, shadow))

		testutil.RunGit(t, bareDir, "branch", shadow, env.GetCurrentBranch())
		env.GitPushWithHooks("origin", ":refs/heads/"+shadow)
		require.False(t, env.BranchExistsOnRemote(bareDir, shadow))
	})
}

// TestGitPushWithHooks_SyncsCheckpointsToRemote is the seed of test A1: a plain
// `git push` of a feature branch, running the installed pre-push hook exactly as
// git runs it (realistic stdin refspecs, remote name/URL argv), lands the
// committed checkpoints on the bare remote WITHOUT any explicit RunPrePush or
// PushCheckpointRefs. It runs under both checkpoint backends via ForEachBackend,
// validating the whole I-1/I-2 enabler stack: env injection selects the store,
// the real hook drains it, and the backend-aware assertion finds the result.
func TestGitPushWithHooks_SyncsCheckpointsToRemote(t *testing.T) {
	t.Parallel()

	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend

		bareDir := env.SetupBareRemote()

		checkpointID := createCheckpointedCommit(t, env, "Add auth module", "auth.go", "package auth", "Add auth module")
		if checkpointID == "" {
			t.Fatal("should have a checkpoint ID after condensation")
		}

		// Sanity: checkpoint exists locally under the selected backend.
		if !env.CheckpointsPresentLocally() {
			t.Fatalf("[%s] checkpoint should exist locally after condensation", backend)
		}

		// Plain push through the real hook — no explicit checkpoint push.
		env.GitPushWithHooks("origin", "HEAD")

		if !env.CheckpointsPresentOnRemote(bareDir) {
			t.Fatalf("[%s] checkpoints should be on remote after `git push` via the real pre-push hook", backend)
		}
		if !env.CheckpointExistsOnRemote(bareDir, checkpointID) {
			t.Fatalf("[%s] checkpoint %s should be on remote after `git push` via the real pre-push hook", backend, checkpointID)
		}
	})
}

// TestGitPushWithHooks_DefersCheckpointsUntilFirstUserBranchExists ensures the
// user's own branch — not Entire metadata — is the first ref on a fresh remote.
//
// On the git-branch backend, entire/checkpoints/v1 is a real branch a forge
// could pick as the repository default, so its push is deferred until the
// user's branch has landed. On the git-refs backend, checkpoints live under
// refs/entire/*, which a forge cannot select as a default branch, so there is
// no hazard and they publish on the first push.
func TestGitPushWithHooks_DefersCheckpointsUntilFirstUserBranchExists(t *testing.T) {
	t.Parallel()

	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend

		bareDir := env.SetupEmptyNamedBareRemote("origin")
		branch := env.GetCurrentBranch()
		checkpointID := createCheckpointedCommit(t, env, "Add auth module", "auth.go", "package auth", "Add auth module")
		if checkpointID == "" {
			t.Fatal("should have a checkpoint ID after condensation")
		}

		// The first push must land the user's branch on the empty remote.
		env.GitPushWithHooks("origin", "HEAD")
		if !env.BranchExistsOnRemote(bareDir, branch) {
			t.Fatalf("[%s] first user branch %q should be on remote", backend, branch)
		}

		if backend == StoreGitRefs {
			// refs/entire/* can't become a default branch → no deferral.
			if !env.CheckpointExistsOnRemote(bareDir, checkpointID) {
				t.Fatalf("[git-refs] checkpoint %s should publish on the first push (no default-branch hazard)", checkpointID)
			}
			return
		}

		// git-branch: the v1 branch must be withheld until the user branch exists.
		if env.CheckpointsPresentOnRemote(bareDir) {
			t.Fatalf("[git-branch] checkpoints must be deferred until after the first user branch push")
		}

		// The first push created a remote-tracking ref, so a later push publishes.
		env.WriteFile("later.go", "package later")
		env.GitAdd("later.go")
		env.GitCommit("Later user commit")
		env.GitPushWithHooks("origin", "HEAD")
		if !env.CheckpointExistsOnRemote(bareDir, checkpointID) {
			t.Fatalf("[git-branch] deferred checkpoint %s should be published on a later push", checkpointID)
		}
	})
}
