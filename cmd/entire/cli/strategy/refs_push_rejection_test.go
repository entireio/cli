package strategy

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const checkpointRejectReason = "push declined due to repository rule violations"
const checkpointUnblockURL = "https://github.com/example/checkpoints/security/secret-scanning/unblock-secret/2mQ8vR5xL9nT3bW7kP4sH6jY0cF1dZ"

// Like remote.TestPushWithOptions_ErrorCarriesRemoteRejectionReason, use a real
// bare remote's pre-receive hook, not a fake git executable.
// countFile, when set, records one line per receive-pack invocation so a caller
// can count attempts rather than infer them from elapsed time.
func installCheckpointRejectHook(t *testing.T, bareDir string, longOutput bool, countFile string) {
	t.Helper()
	message := "GITHUB PUSH PROTECTION: Amazon AWS Access Key ID; path: 0/full.jsonl:85; " + checkpointUnblockURL + "\n"
	if longOutput {
		message += strings.Repeat("additional repository policy detail\n", 200)
	}
	message += checkpointRejectReason
	hook := "#!/bin/sh\n"
	if countFile != "" {
		hook += "echo attempt >> '" + countFile + "'\n"
	}
	hook += "cat >&2 <<'REASON'\n" + message + "\nREASON\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(bareDir, "hooks", "pre-receive"), []byte(hook), 0o755))
}

func TestPushCheckpointRefWithRecovery_PreservesRejection(t *testing.T) {
	workDir, bareDir, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir) // CWD-based push/recovery; cannot run in parallel.
	installCheckpointRejectHook(t, bareDir, false, "")

	repo, err := gitrepo.OpenPath(workDir)
	require.NoError(t, err)
	defer repo.Close()
	ref, err := repo.Reference(refs[0], true)
	require.NoError(t, err)
	candidate := checkpointRefPush{
		token: checkpoint.PushQueueEntry{Ref: refs[0], Hash: ref.Hash()},
		name:  refs[0],
		hash:  ref.Hash(),
	}
	_, err = pushCheckpointRefWithRecovery(t.Context(), repo, refsPushDestination{target: bareDir}, candidate)
	require.ErrorContains(t, err, checkpointRejectReason)
	require.ErrorContains(t, err, checkpointUnblockURL)
	assert.NotContains(t, err.Error(), "sync diverged")
	assert.NotContains(t, err.Error(), "couldn't find remote ref", "confirmed rejection must skip recovery")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the original push error remains wrapped")
	assertRefsAbsentFromRemote(t, bareDir, refs, "blocked refs must not land")
}

func TestPushCheckpointRefWithRecovery_PreservesUnknownFailure(t *testing.T) {
	workDir, _, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir)

	// Unknown failures still attempt recovery and must preserve both causes.
	repo, err := gitrepo.OpenPath(workDir)
	require.NoError(t, err)
	defer repo.Close()
	ref, err := repo.Reference(refs[0], true)
	require.NoError(t, err)
	candidate := checkpointRefPush{
		token: checkpoint.PushQueueEntry{Ref: refs[0], Hash: ref.Hash()},
		name:  refs[0],
		hash:  ref.Hash(),
	}
	_, err = pushCheckpointRefWithRecovery(t.Context(), repo, refsPushDestination{target: filepath.Join(t.TempDir(), "missing.git")}, candidate)
	var recoveryErr *checkpointRefRecoveryError
	require.ErrorAs(t, err, &recoveryErr)
	require.ErrorIs(t, err, recoveryErr.pushErr)
	require.ErrorIs(t, err, recoveryErr.recoveryErr)
	require.ErrorContains(t, recoveryErr.pushErr, "git push")
	require.ErrorContains(t, recoveryErr.recoveryErr, "fetch failed")
	assert.NotContains(t, err.Error(), "sync diverged")
}

func TestPrePushCheckpointRefs_RejectionDoesNotRewriteExistingRef(t *testing.T) {
	workDir, bareDir, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir)
	paths.ClearWorktreeRootCache()
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
	testutil.RunGit(t, workDir, "remote", "add", "origin", bareDir)
	repo, err := gitrepo.OpenPath(workDir)
	require.NoError(t, err)
	defer repo.Close()
	require.NoError(t, pushCheckpointRefsAtTips(t, repo, bareDir, refs[:1]))
	remoteTip := remoteRefHash(t, bareDir, refs[0])

	// Backfill a ref that already exists remotely. Pin the timestamp in the
	// past so replay's time.Now() deterministically changes the commit hash.
	t.Setenv("GIT_COMMITTER_DATE", "2000-01-01T00:00:00Z")
	testutil.WriteFile(t, workDir, "backfill.txt", "updated checkpoint content")
	testutil.GitAdd(t, workDir, "backfill.txt")
	tree := strings.TrimSpace(testutil.RunGit(t, workDir, "write-tree"))
	localTip := strings.TrimSpace(testutil.RunGit(t, workDir, "commit-tree", tree, "-p", "HEAD", "-m", "checkpoint backfill"))
	testutil.RunGit(t, workDir, "update-ref", refs[0].String(), localTip)
	installCheckpointRejectHook(t, bareDir, false, "")
	queue := enqueueRefs(t, repo, refs[:1])

	for range 2 {
		restore := captureStderr(t)
		err = NewManualCommitStrategy().PrePushFromGitHook(t.Context(), "origin")
		output := restore()
		require.NoError(t, err, "checkpoint rejection must not block the user's push")
		assert.Contains(t, output, checkpointRejectReason)
		localRef, refErr := repo.Reference(refs[0], true)
		require.NoError(t, refErr)
		assert.Equal(t, localTip, localRef.Hash().String(), "a remote policy rejection must not replay local commits")
		assert.Equal(t, remoteTip, remoteRefHash(t, bareDir, refs[0]))
		remaining, drainErr := queue.Drain()
		require.NoError(t, drainErr)
		assert.Equal(t, refs[:1], remaining, "blocked update must remain queued")
	}
}

func TestPrePushCheckpointRefs_RejectionIsFailSoftAndVisibleOnce(t *testing.T) {
	for _, longOutput := range []bool{false, true} {
		name := "short"
		if longOutput {
			name = "elided"
		}
		t.Run(name, func(t *testing.T) {
			workDir, bareDir, refs := setupRepoWithCheckpointRefs(t)
			t.Chdir(workDir) // Also captures process-global stderr.
			paths.ClearWorktreeRootCache()
			t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
			testutil.RunGit(t, workDir, "remote", "add", "origin", bareDir)
			installCheckpointRejectHook(t, bareDir, longOutput, "")
			repo, err := gitrepo.OpenPath(workDir)
			require.NoError(t, err)
			defer repo.Close()
			queue := enqueueRefs(t, repo, refs)

			restore := captureStderr(t)
			err = NewManualCommitStrategy().PrePushFromGitHook(t.Context(), "origin")
			output := restore()
			require.NoError(t, err, "checkpoint rejection must never block git push")
			assert.Equal(t, 1, strings.Count(output, checkpointRejectReason), output)
			assert.Contains(t, output, refs[0].String())
			assert.Contains(t, output, "Amazon AWS Access Key ID")
			assert.Contains(t, output, "0/full.jsonl:85")
			assert.Contains(t, output, checkpointUnblockURL)
			assert.Contains(t, output, "(showing one rejection):\nremote:", "label the single example separately from Git's output")
			assert.Contains(t, output, "\nremote:", "preserve the remote's line breaks")
			assert.NotContains(t, output, "git push: exit status", "terminal output should not include log error wrappers")
			assert.NotContains(t, output, "sync diverged")
			assert.NotContains(t, output, "couldn't find remote ref")
			assert.Less(t, len([]rune(output)), 3000, "reuse the remote layer's output cap")
			if longOutput {
				assert.Contains(t, output, "[…]")
			}
			remaining, err := queue.Drain()
			require.NoError(t, err)
			assert.ElementsMatch(t, refs, remaining)
			assertRefsAbsentFromRemote(t, bareDir, refs, "blocked refs must stay local")
		})
	}
}

func TestCheckpointRefRejectionReason_PreservesRemoteDetail(t *testing.T) {
	t.Parallel()
	// Synthetic token: even credential-shaped remote output must be preserved,
	// just as it would be displayed by a manual git push.
	token := "ghp_" + strings.Repeat("Ab12Cd34", 5)
	detail := "[remote rejected] hook declined; token=" + token
	assert.Equal(t, detail, checkpointRefRejectionReason(errors.New(detail)))
	assert.Equal(t, detail, checkpointRefRejectionReason(&checkpointRefRecoveryError{
		pushErr: errors.New(detail), recoveryErr: errors.New("fetch failed"),
	}))
}

func TestCheckpointRefRejectionReason_QuietWithoutRemoteRejection(t *testing.T) {
	t.Parallel()
	for _, detail := range []string{
		"! [rejected] refs/entire/checkpoints/AA/X (non-fast-forward)",
		"! [rejected] refs/entire/checkpoints/AA/X (fetch first)",
		"fatal: unable to access remote: Could not resolve host",
	} {
		t.Run(detail, func(t *testing.T) {
			t.Parallel()
			assert.Empty(t, checkpointRefRejectionReason(errors.New(detail)))
			assert.Empty(t, checkpointRefRejectionReason(&checkpointRefRecoveryError{
				pushErr: errors.New(detail), recoveryErr: errors.New("fetch failed"),
			}))
		})
	}
}

// A shallow boundary on the fetched history hides the merge base. Push recovery
// deepens that one ref and retries, so the push needs nothing from the user.
//
// Not parallel: t.Chdir, t.Setenv and process-global stderr.
func TestPrePushCheckpointRefs_ShallowHistoryHealsWithoutUserAction(t *testing.T) {
	workDir, bareDir, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir)
	paths.ClearWorktreeRootCache()
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
	testutil.RunGit(t, workDir, "remote", "add", "origin", bareDir)
	repo, err := gitrepo.OpenPath(workDir)
	require.NoError(t, err)
	defer repo.Close()
	ref := refs[0]
	require.NoError(t, pushCheckpointRefsAtTips(t, repo, bareDir, []plumbing.ReferenceName{ref}))
	base := strings.TrimSpace(testutil.RunGit(t, workDir, "rev-parse", ref.String()))

	// A teammate advances the ref twice. This clone saw the first update only
	// through a --depth=1 fetch, as an older CLI read did, so that commit is
	// grafted and hides base from the remote's history.
	teammateDir, teammate := cloneWithConfig(t, bareDir)
	teammate("fetch", "origin", ref.String()+":"+ref.String())
	advance := func(message string) {
		parent := strings.TrimSpace(testutil.RunGit(t, teammateDir, "rev-parse", ref.String()))
		next := strings.TrimSpace(testutil.RunGit(t, teammateDir, "commit-tree", parent+"^{tree}", "-p", parent, "-m", message))
		teammate("push", "origin", next+":"+ref.String())
		teammate("update-ref", ref.String(), next)
	}
	advance("teammate checkpoint 1")
	testutil.RunGit(t, workDir, "fetch", "--depth=1", bareDir, "+"+ref.String()+":refs/entire-depth-probe/tip")
	testutil.RunGit(t, workDir, "update-ref", "-d", "refs/entire-depth-probe/tip")
	advance("teammate checkpoint 2")
	remoteTip := remoteRefHash(t, bareDir, ref)

	localTip := strings.TrimSpace(testutil.RunGit(t, workDir, "commit-tree", base+"^{tree}", "-p", base, "-m", "local checkpoint"))
	testutil.RunGit(t, workDir, "update-ref", ref.String(), localTip)
	queue := enqueueRefs(t, repo, []plumbing.ReferenceName{ref})
	restore := captureStderr(t)
	err = NewManualCommitStrategy().PrePushFromGitHook(t.Context(), "origin")
	output := restore()

	require.NoError(t, err)
	assert.NotContains(t, output, "remains queued")
	landed := remoteRefHash(t, bareDir, ref)
	testutil.RunGit(t, workDir, "merge-base", "--is-ancestor", remoteTip, landed)
	assert.Equal(t, landed, strings.TrimSpace(testutil.RunGit(t, workDir, "rev-parse", ref.String())),
		"the local ref now matches the remote, with the teammate's commits kept")
	pending, err := queue.Peek()
	require.NoError(t, err)
	assert.Empty(t, pending, "the recovered ref leaves the queue")
}

// When only the local history is cut off, deepening the remote ref cannot reveal
// the merge base. Recovery refusing is quiet by default (a diverged ref is a
// non-fast-forward, not a remote rejection), so the warning is the user's only
// signal that this ref will fail on every push.
//
// Not parallel: t.Chdir, t.Setenv and process-global stderr.
func TestPrePushCheckpointRefs_LocalOnlyShallowHistoryWarnsAndStaysQueued(t *testing.T) {
	workDir, bareDir, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir)
	paths.ClearWorktreeRootCache()
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
	testutil.RunGit(t, workDir, "remote", "add", "origin", bareDir)
	repo, err := gitrepo.OpenPath(workDir)
	require.NoError(t, err)
	defer repo.Close()
	ref := refs[0]
	require.NoError(t, pushCheckpointRefsAtTips(t, repo, bareDir, []plumbing.ReferenceName{ref}))

	// A teammate builds side commit S and remote commit R on the shared base,
	// publishing S under another ref. This clone builds on a --depth=1 copy of
	// S, so its history stops at S's graft, and no fetch of ref can reveal
	// base on the local side.
	teammateDir, teammate := cloneWithConfig(t, bareDir)
	teammate("fetch", "origin", ref.String()+":"+ref.String())
	base := strings.TrimSpace(testutil.RunGit(t, teammateDir, "rev-parse", ref.String()))
	commitOn := func(parent, message string) string {
		return strings.TrimSpace(testutil.RunGit(t, teammateDir, "commit-tree", parent+"^{tree}", "-p", parent, "-m", message))
	}
	side := commitOn(base, "teammate side checkpoint")
	teammate("push", "origin", side+":refs/heads/side")
	teammate("push", "origin", commitOn(base, "teammate checkpoint")+":"+ref.String())
	remoteTip := remoteRefHash(t, bareDir, ref)

	testutil.RunGit(t, workDir, "fetch", "--depth=1", bareDir, "+refs/heads/side:refs/entire-depth-probe/side")
	testutil.RunGit(t, workDir, "update-ref", "-d", "refs/entire-depth-probe/side")
	localTip := strings.TrimSpace(testutil.RunGit(t, workDir, "commit-tree", side+"^{tree}", "-p", side, "-m", "local checkpoint"))
	testutil.RunGit(t, workDir, "update-ref", ref.String(), localTip)
	queue := enqueueRefs(t, repo, []plumbing.ReferenceName{ref})

	restore := captureStderr(t)
	err = NewManualCommitStrategy().PrePushFromGitHook(t.Context(), "origin")
	output := restore()

	require.NoError(t, err, "a refused checkpoint ref must never block git push")
	assert.Contains(t, output, "checkpoint ref "+ref.String()+" remains queued")
	assert.Contains(t, output, errShallowHidesMergeBase.Error())
	assert.Contains(t, output, "(from origin)")
	// A hand-run fetch skips Entire's token header and SSH handling, and a URL
	// can carry credentials, so the warning names neither.
	assert.NotContains(t, output, "git fetch")
	assert.NotContains(t, output, bareDir)
	assert.Equal(t, localTip, strings.TrimSpace(testutil.RunGit(t, workDir, "rev-parse", ref.String())), "refusal must not rewrite the local ref")
	assert.Equal(t, remoteTip, remoteRefHash(t, bareDir, ref), "refusal must not touch the remote")
	pending, err := queue.Peek()
	require.NoError(t, err)
	assert.Equal(t, []plumbing.ReferenceName{ref}, pending, "the refused ref stays queued")
}
