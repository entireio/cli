//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// When a session's own agent commits mid-turn, the checkpoint credits every
// committed file to the session, including one that was already untracked
// when its first prompt started and so sits in its baseline. Other commits
// keep crediting only the files the session recorded.

const (
	baselineFile = "client.js" // written before the first prompt: baseline
	agentFile    = "app.js"    // written during the turn: recorded
)

// activeSessionWithBaselineFile starts a session whose turn writes agentFile
// after baselineFile was already in the worktree.
func activeSessionWithBaselineFile(t *testing.T, env *TestEnv) *Session {
	t.Helper()
	env.WriteFile(baselineFile, "console.log(1)\n")
	return activeSessionWriting(t, env, agentFile)
}

func activeSessionWriting(t *testing.T, env *TestEnv, file string) *Session {
	t.Helper()
	sess := env.NewSession()
	require.NoError(t, env.SimulateUserPromptSubmitWithTranscriptPath(sess.ID, sess.TranscriptPath))
	env.WriteFile(file, "written by "+sess.ID+"\n")
	sess.CreateTranscript("write "+file, []FileChange{{Path: file, Content: "written by " + sess.ID + "\n"}})
	return sess
}

// withoutOwner drops the session's recorded owner. The harness records the
// test binary, an ancestor of every commit hook, which would mark each
// commit as the session agent's own; without an owner nothing proves that.
func withoutOwner(t *testing.T, env *TestEnv, sessionID string) {
	t.Helper()
	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	state.Owner = nil
	require.NoError(t, env.WriteSessionState(sessionID, state))
}

// checkpointFilesOf returns the files_touched the HEAD commit's checkpoint
// records for sessionID, and whether the checkpoint holds that session.
func checkpointFilesOf(t *testing.T, env *TestEnv, sessionID string) ([]string, bool) {
	t.Helper()
	cpID := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
	require.NotEmpty(t, cpID, "the commit links a session")
	content, found := env.ReadFileFromBranch(paths.MetadataBranchName, CheckpointSummaryPath(cpID))
	require.True(t, found, "checkpoint summary must exist")
	var summary checkpoint.CheckpointSummary
	require.NoError(t, json.Unmarshal([]byte(content), &summary))
	for _, s := range summary.Sessions {
		raw, ok := env.ReadFileFromBranch(paths.MetadataBranchName, strings.TrimPrefix(s.Metadata, "/"))
		if !ok {
			continue
		}
		var meta checkpoint.Metadata
		require.NoError(t, json.Unmarshal([]byte(raw), &meta))
		if meta.SessionID == sessionID {
			return meta.FilesTouched, true
		}
	}
	return nil, false
}

func requireSessionFiles(t *testing.T, env *TestEnv, sessionID string, want ...string) {
	t.Helper()
	got, ok := checkpointFilesOf(t, env, sessionID)
	require.True(t, ok, "checkpoint must hold session %s", sessionID)
	require.ElementsMatch(t, want, got, "files_touched of session %s", sessionID)
}

func TestAgentCommitMidTurn_CreditsBaselineFile(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := activeSessionWithBaselineFile(t, env)
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+sess.ID)

	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "agent commit", "message")

	requireSessionFiles(t, env, sess.ID, agentFile, baselineFile)
}

// With no owner recorded, a claim on an ACTIVE session credits its agent's
// commit only where the platform cannot introspect processes (Windows). On a
// platform that can, an unrecorded owner is no evidence and earns nothing.
func TestAgentCommitMidTurn_ClaimWithoutOwner(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := activeSessionWithBaselineFile(t, env)
	withoutOwner(t, env, sess.ID)
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+sess.ID)

	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "agent commit", "message")

	if proclive.Supported() {
		requireSessionFiles(t, env, sess.ID, agentFile)
		return
	}
	requireSessionFiles(t, env, sess.ID, agentFile, baselineFile)
}

// A claim naming a session whose owner is proven dead (a stale variable)
// earns no credit.
func TestAgentCommitMidTurn_ClaimWithDeadOwnerKeepsRecordedFiles(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := activeSessionWithBaselineFile(t, env)
	state, err := env.GetSessionState(sess.ID)
	require.NoError(t, err)
	require.NotNil(t, state)
	if state.Owner == nil {
		t.Skip("process identity is not available")
	}
	state.Owner.Start = "reused" // same PID, another process: dead
	require.NoError(t, env.WriteSessionState(sess.ID, state))
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+sess.ID)

	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "agent commit", "message")

	requireSessionFiles(t, env, sess.ID, agentFile)
}

func TestAgentCommitMidTurn_OwnerInAncestryCreditsBaselineFile(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := activeSessionWithBaselineFile(t, env)
	// No caller-session variable (OpenCode 1 exports none): the recorded owner,
	// the test binary, is in the commit hook's ancestry.

	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "agent commit", "message")

	requireSessionFiles(t, env, sess.ID, agentFile, baselineFile)
}

func TestUserCommitAfterStop_KeepsRecordedFiles(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := activeSessionWithBaselineFile(t, env)
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))

	env.GitCommitWithHooks("user commit", agentFile, baselineFile)

	requireSessionFiles(t, env, sess.ID, agentFile)
}

func TestUserCommitDuringActiveTurn_KeepsRecordedFiles(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := activeSessionWithBaselineFile(t, env)
	withoutOwner(t, env, sess.ID)

	env.GitCommitWithHooks("user commit", agentFile, baselineFile)

	requireSessionFiles(t, env, sess.ID, agentFile)
}

func TestAgentMergeCommitMidTurn_KeepsRecordedFiles(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	featureBranch := env.GetCurrentBranch()
	env.GitCheckoutNewBranch("side")
	env.WriteFile("side.txt", "from the side branch\n")
	env.GitAdd("side.txt")
	env.GitCommit("side work")
	env.GitCheckoutBranch(featureBranch)

	sess := activeSessionWithBaselineFile(t, env)
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+sess.ID)

	testutil.RunGit(t, env.RepoDir, "-c", "core.hooksPath="+t.TempDir(), "merge", "--no-ff", "--no-commit", "side")
	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "merge side", "message")
	require.Equal(t, 2, env.GetBranchTipParentCount(featureBranch), "HEAD must be a merge commit")

	requireSessionFiles(t, env, sess.ID, agentFile)
}

// gitCommitWithHooksAsAgentCLI commits with real git (go-git cannot conclude
// a merge, and writes no reflog, which whole-commit credit reads), running the hooks as an agent's
// `git commit` would. source is prepare-commit-msg's source argument(s), and
// gitArgs are extra `git commit` flags such as --amend. git's own hooks are
// pointed at an empty directory: --no-verify still fires prepare-commit-msg,
// post-commit and post-rewrite, which would run the `entire` on PATH.
func gitCommitWithHooksAsAgentCLI(t *testing.T, env *TestEnv, message string, source string, gitArgs ...string) {
	t.Helper()
	msgFile := env.commitMsgFile()
	require.NoError(t, os.WriteFile(msgFile, []byte(message), 0o644))
	prep := env.prepareCommitMsgCmd(false, append([]string{msgFile}, strings.Fields(source)...)...)
	prep.Env = append(prep.Env, gitNoEditorEnv)
	out, err := prep.CombinedOutput()
	require.NoError(t, err, "prepare-commit-msg: %s", out)
	testutil.RunGit(t, env.RepoDir, append([]string{"-c", "core.hooksPath=" + t.TempDir(), "commit", "--no-verify", "-F", msgFile}, gitArgs...)...)
	post := exec.CommandContext(t.Context(), getTestBinary(), "hooks", "git", "post-commit")
	post.Dir = env.RepoDir
	post.Env = env.gitHookEnv()
	out, err = post.CombinedOutput()
	require.NoError(t, err, "post-commit: %s", out)
}

// A `git merge --squash` the agent commits carries the squashed commits' work,
// so it keeps the recorded ∩ committed rule: the baseline file is not credited.
func TestAgentSquashMidTurn_KeepsRecordedFiles(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	featureBranch := env.GetCurrentBranch()
	env.GitCheckoutNewBranch("side")
	env.WriteFile("side.txt", "from the side branch\n")
	env.GitAdd("side.txt")
	env.GitCommit("side work")
	env.GitCheckoutBranch(featureBranch)

	sess := activeSessionWithBaselineFile(t, env)
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+sess.ID)

	testutil.RunGit(t, env.RepoDir, "-c", "core.hooksPath="+t.TempDir(), "merge", "--squash", "side")
	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "squash side", "squash")

	requireSessionFiles(t, env, sess.ID, agentFile)
}

// An amend rewrites the same checkpoint, so the files the session's commit
// already credited stay alongside those the amend adds.
func TestAgentAmendMidTurn_KeepsEarlierCreditedFiles(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := activeSessionWithBaselineFile(t, env)
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+sess.ID)

	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "agent commit", "message")
	requireSessionFiles(t, env, sess.ID, agentFile, baselineFile)

	env.WriteFile("amend.js", "amended\n")
	env.GitAdd("amend.js")
	gitCommitWithHooksAsAgentCLI(t, env, env.GetCommitMessage(env.GetHeadHash()), "commit", "--amend")

	requireSessionFiles(t, env, sess.ID, agentFile, baselineFile, "amend.js")
}

func TestAgentCommitMidTurn_ConcurrentSessionNotCredited(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	committer := activeSessionWithBaselineFile(t, env)
	bystander := activeSessionWriting(t, env, "bystander.txt")
	withoutOwner(t, env, bystander.ID)
	env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+committer.ID)

	env.GitAdd(agentFile, baselineFile)
	gitCommitWithHooksAsAgentCLI(t, env, "agent commit", "message")

	requireSessionFiles(t, env, committer.ID, agentFile, baselineFile)
	got, ok := checkpointFilesOf(t, env, bystander.ID)
	require.True(t, ok, "the ACTIVE bystander condenses into the commit")
	require.Empty(t, got, "a concurrent session that did not commit is not credited")
}

func TestAgentCommitMidTurn_NestedAgentsBothCredited(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	outer := activeSessionWithBaselineFile(t, env)
	inner := activeSessionWriting(t, env, "inner.txt")
	// codex exec run by Claude: the commit runs under both agents.
	env.ExtraEnv = append(env.ExtraEnv,
		"CLAUDE_CODE_SESSION_ID="+outer.ID,
		"CODEX_SESSION_ID="+inner.ID,
	)

	env.GitAdd(agentFile, baselineFile, "inner.txt")
	gitCommitWithHooksAsAgentCLI(t, env, "nested agent commit", "message")

	requireSessionFiles(t, env, outer.ID, agentFile, baselineFile, "inner.txt")
	requireSessionFiles(t, env, inner.ID, agentFile, baselineFile, "inner.txt")
}
