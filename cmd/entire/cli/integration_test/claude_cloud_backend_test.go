//go:build integration

package integration

import (
	"regexp"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// newClaudeCloudRepo returns a repository whose committed settings pin
// git-refs, pushed to a bare remote, with every CLI call running in a Claude
// Code cloud session.
func newClaudeCloudRepo(t *testing.T) (env *TestEnv, bareDir string) {
	t.Helper()
	env = NewTestEnv(t)
	testutil.InitRepo(t, env.RepoDir)
	env.WriteFile("README.md", "# cloud repo\n")
	gitOutput(t, env.RepoDir, "add", "README.md")
	gitOutput(t, env.RepoDir, "commit", "-m", "initial commit")
	env.InitEntire()
	env.PatchSettings(gitRefsSettings)
	bareDir = env.SetupBareRemote()
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_REMOTE=true")
	return env, bareDir
}

var gitRefsSettings = map[string]any{"checkpoints": map[string]any{"primary": map[string]any{"type": "git-refs"}}}

// commitCloudCheckpoint runs one agent turn that writes file, commits it and
// returns the checkpoint ID the commit links.
func commitCloudCheckpoint(t *testing.T, env *TestEnv, file, prompt string) string {
	t.Helper()
	sess := env.NewSession()
	if err := env.SimulateUserPromptSubmitWithPromptAndTranscriptPath(sess.ID, prompt, sess.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit failed: %v", err)
	}
	const content = "package main\n\nfunc main() {}\n"
	env.WriteFile(file, content)
	sess.CreateTranscript(prompt, []FileChange{{Path: file, Content: content}})
	if err := env.SimulateStop(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("stop hook failed: %v", err)
	}
	env.GitCommitWithHooks("Add "+file, file)
	cpID := env.GetLatestCheckpointIDFromHistory()
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(cpID) {
		t.Fatalf("checkpoint ID %q: want a 12-hex ID for the v1 branch", cpID)
	}
	return cpID
}

// TestClaudeCloud_GitRefsRepoPushesV1Branch: Claude Code cloud's GitHub
// proxy rejects pushes to refs/entire/*. In a cloud session, a repository
// whose committed settings pin git-refs mints a hex checkpoint ID, condenses
// it onto entire/checkpoints/v1 and pushes that branch. A later process
// outside the cloud is back on git-refs and still reads the checkpoint
// through the branch fallback.
func TestClaudeCloud_GitRefsRepoPushesV1Branch(t *testing.T) {
	t.Parallel()

	env, bareDir := newClaudeCloudRepo(t)
	prompt := "Create a file"
	cpID := commitCloudCheckpoint(t, env, "main.go", prompt)

	if refs := gitOutput(t, env.RepoDir, "for-each-ref", "refs/entire/checkpoints"); refs != "" {
		t.Fatalf("no per-checkpoint ref expected in a cloud session, got:\n%s", refs)
	}
	if !env.BranchExists(paths.MetadataBranchName) {
		t.Fatalf("expected the checkpoint on %s", paths.MetadataBranchName)
	}
	if status := env.RunCLI("status"); !regexp.MustCompile(`git-branch \(Claude Code cloud session`).MatchString(status) {
		t.Fatalf("status should name the cloud session as the backend source, got:\n%s", status)
	}

	env.RunPrePush("origin")
	if !env.BranchExistsOnRemote(bareDir, paths.MetadataBranchName) {
		t.Fatalf("pre-push should push %s in a cloud session", paths.MetadataBranchName)
	}
	if refs := gitOutput(t, bareDir, "for-each-ref", "refs/entire/checkpoints"); refs != "" {
		t.Fatalf("no per-checkpoint ref expected on the remote, got:\n%s", refs)
	}

	// Outside the cloud the repository is on git-refs again; the hex
	// checkpoint resolves from the branch.
	env.ExtraEnv = nil
	if status := env.RunCLI("status"); !regexp.MustCompile(`git-refs \(`).MatchString(status) {
		t.Fatalf("status outside the cloud should show git-refs, got:\n%s", status)
	}
	explain := env.RunCLI("checkpoint", "explain", "--checkpoint", cpID)
	if !strings.Contains(explain, cpID) || !strings.Contains(explain, prompt) {
		t.Fatalf("explain outside the cloud should show checkpoint %s and its prompt, got:\n%s", cpID, explain)
	}
}

// TestClaudeCloud_ExplainFetchesV1ForACloudCheckpoint: a second git-refs clone
// whose copy of v1 predates a cloud session's push pulls only the code branch.
// The cloud checkpoint has a hex ID and exists only on v1, so it has no ref to
// fetch; explain must refresh v1 rather than report it not found.
func TestClaudeCloud_ExplainFetchesV1ForACloudCheckpoint(t *testing.T) {
	t.Parallel()

	env, bareDir := newClaudeCloudRepo(t)
	commitCloudCheckpoint(t, env, "first.go", "First cloud turn")
	env.RunPrePush("origin")
	gitOutput(t, env.RepoDir, "push", "--no-verify", "origin", "HEAD")

	clone := env.CloneFrom(bareDir)
	clone.PatchSettings(gitRefsSettings)
	stale := gitOutput(t, clone.RepoDir, "rev-parse", "refs/remotes/origin/"+paths.MetadataBranchName)

	prompt := "Second cloud turn"
	cpID := commitCloudCheckpoint(t, env, "second.go", prompt)
	env.RunPrePush("origin")
	gitOutput(t, env.RepoDir, "push", "--no-verify", "origin", "HEAD")

	gitOutput(t, clone.RepoDir, "pull", "--ff-only", "origin", env.GetCurrentBranch())
	if got := gitOutput(t, clone.RepoDir, "rev-parse", "refs/remotes/origin/"+paths.MetadataBranchName); got != stale {
		t.Fatalf("pulling the code branch moved the clone's %s; the test needs it stale", paths.MetadataBranchName)
	}

	explain := clone.RunCLI("checkpoint", "explain", "--checkpoint", cpID)
	if !strings.Contains(explain, cpID) || !strings.Contains(explain, prompt) {
		t.Fatalf("explain in the second clone should show checkpoint %s and its prompt, got:\n%s", cpID, explain)
	}
}
