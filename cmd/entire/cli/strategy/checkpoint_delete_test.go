package strategy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/redact"
)

func TestClassifyRemoteDelete(t *testing.T) {
	t.Parallel()
	pushErr := errors.New("git push: exit status 1")
	tests := []struct {
		name       string
		output     string
		err        error
		want       DeleteOutcome
		wantReason string
	}{
		{name: "deleted", output: "-\t:refs/entire/checkpoints/f6/a1b2c3d4e5f6\t[deleted]\nDone\n", want: DeleteOutcomeDeleted},
		{name: "already gone", output: "error: unable to delete 'x': remote ref does not exist\n", err: pushErr, want: DeleteOutcomeAbsent},
		{name: "lease mismatch", output: "!\t:refs/x\t[rejected] (stale info)\n", err: pushErr, want: DeleteOutcomeFailed, wantReason: "changed since it was inspected"},
		{name: "hook rejection", output: "!\t:refs/x\t[remote rejected] (pre-receive hook declined)\n", err: pushErr, want: DeleteOutcomeFailed, wantReason: "rejected by the remote: pre-receive hook declined"},
		{name: "protected ref", output: "!\t:refs/x\t[remote rejected] (deletion of protected ref prohibited)\n", err: pushErr, want: DeleteOutcomeFailed, wantReason: "deletion of protected ref prohibited"},
		{name: "transport failure", output: "fatal: could not read from remote repository\n", err: pushErr, want: DeleteOutcomeFailed, wantReason: "exit status 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, reason := classifyRemoteDelete(tt.output, tt.err)
			assert.Equal(t, tt.want, got)
			if tt.wantReason != "" {
				assert.Contains(t, reason, tt.wantReason)
			}
		})
	}
}

// A remote on a case-insensitive filesystem can store a ULID's ref under an
// existing differently-cased shard directory; the probe must still find it.
func TestParseCheckpointLsRemote_MixedCaseShard(t *testing.T) {
	t.Parallel()
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A6B")
	out := []byte(strings.Join([]string{
		"1111111111111111111111111111111111111111\trefs/entire/checkpoints/6b/" + cid.String(),
		"2222222222222222222222222222222222222222\trefs/heads/entire/checkpoints/v1",
		"3333333333333333333333333333333333333333\trefs/entire/checkpoints/zz/" + cid.String(), // wrong shard
	}, "\n"))

	listing := parseCheckpointLsRemote(out, cid)
	assert.Equal(t, plumbing.ReferenceName("refs/entire/checkpoints/6b/"+cid.String()), listing.ref)
	assert.Equal(t, plumbing.NewHash("1111111111111111111111111111111111111111"), listing.refOID)
	assert.Equal(t, plumbing.NewHash("2222222222222222222222222222222222222222"), listing.v1Tip)
}

func TestDedupeDeleteTargets_MergesNamesByURL(t *testing.T) {
	t.Parallel()
	targets := dedupeDeleteTargets([]deleteTargetCandidate{
		{name: "upstream", url: "/repos/a.git"},
		{name: "origin", url: "/repos/b.git"},
		{name: "origin", url: "/repos/a.git"},
		{name: "upstream", url: "/repos/a.git"},
	})
	require.Len(t, targets, 2)
	assert.Equal(t, "/repos/a.git", targets[0].URL)
	assert.Equal(t, []string{"upstream", "origin"}, targets[0].Remotes)
	assert.Equal(t, []string{"origin"}, targets[1].Remotes)
}

// Deleting a checkpoint clears only the fields that would write its ID again,
// or name it as the previous checkpoint of the session's next one.
// Token offsets, usage and baselines must stay exactly as they were: resetting
// any of them makes the next checkpoint re-count tokens that surviving
// checkpoints already carry.
func TestClearDeletedCheckpointFromState_LeavesTokenFieldsUntouched(t *testing.T) {
	t.Parallel()
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	earlier := id.MustCheckpointID("0123456789ab")
	complete := true
	state := &SessionState{
		SessionID:                      "s1",
		LastCheckpointID:               cid,
		TurnCheckpointIDs:              []string{"ffffffffffff", cid.String()},
		CheckpointIDs:                  []id.CheckpointID{earlier, cid},
		CheckpointTranscriptStart:      42,
		TokenUsage:                     &types.TokenUsage{InputTokens: 10, OutputTokens: 20},
		CheckpointTokenUsage:           &types.TokenUsage{InputTokens: 1, OutputTokens: 2},
		SubagentTokensBaseline:         &types.TokenUsage{OutputTokens: 5},
		SubagentTokensBaselineComplete: &complete,
	}
	state.BeginCondensationAttempt(cid)
	before := snapshotState(t, state)

	assert.Equal(t, []string{"last_checkpoint_id", "condensation_attempt", "turn_checkpoint_ids", "checkpoint_ids"}, deleteStateFields(state, cid))
	require.True(t, clearDeletedCheckpointFromState(state, cid))

	assert.Empty(t, state.LastCheckpointID)
	assert.Nil(t, state.CondensationAttempt)
	assert.Equal(t, []string{"ffffffffffff"}, state.TurnCheckpointIDs)
	// The next checkpoint follows the one before the deleted one, not a
	// predecessor no reader will receive.
	assert.Equal(t, []id.CheckpointID{earlier}, state.CheckpointIDs)
	assert.Equal(t, earlier, state.PreviousCheckpointIDFor(id.MustCheckpointID("c0c0c0c0c0c0")))

	after := snapshotState(t, state)
	for _, cleared := range []string{"last_checkpoint_id", "condensation_attempt", "turn_checkpoint_ids", "checkpoint_ids"} {
		delete(before, cleared)
		delete(after, cleared)
	}
	assert.Equal(t, before, after, "only the checkpoint-ID fields may change")

	assert.False(t, clearDeletedCheckpointFromState(state, cid), "a second clear changes nothing")
}

func snapshotState(t *testing.T, state *SessionState) map[string]any {
	t.Helper()
	data, err := json.Marshal(state)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

// deleteFixture is a work repo with one bare "origin" remote, CWD set to the
// work repo, on the given checkpoint backend.
type deleteFixture struct {
	workDir string
	bareDir string
}

func newDeleteFixture(t *testing.T, backend string) deleteFixture {
	t.Helper()
	workDir := t.TempDir()
	testutil.InitRepo(t, workDir)
	testutil.WriteFile(t, workDir, "README.md", "# test")
	testutil.GitAdd(t, workDir, "README.md")
	testutil.GitCommit(t, workDir, "init")
	bareDir := t.TempDir()
	testutil.RunGit(t, bareDir, "init", "--bare")
	testutil.RunGit(t, workDir, "remote", "add", "origin", bareDir)
	testutil.RunGit(t, workDir, "push", "--no-verify", "origin", "HEAD")

	t.Chdir(workDir)
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", backend)
	paths.ClearWorktreeRootCache()
	gitdir.ClearCache()
	return deleteFixture{workDir: workDir, bareDir: bareDir}
}

func (f deleteFixture) writeCheckpoint(t *testing.T, cid id.CheckpointID, sessionID string) {
	t.Helper()
	repo, err := gitrepo.OpenPath(f.workDir)
	require.NoError(t, err)
	defer repo.Close()
	stores, err := checkpoint.Open(t.Context(), repo, checkpoint.OpenOptions{})
	require.NoError(t, err)
	require.NoError(t, stores.Persistent.Write(t.Context(), checkpoint.Session{
		CheckpointID: cid,
		SessionID:    sessionID,
		Strategy:     "manual-commit",
		Agent:        "Claude Code",
		Transcript:   redact.AlreadyRedacted([]byte("transcript for " + sessionID + "\n")),
		Prompts:      []string{"do the thing"},
		AuthorName:   "Test",
		AuthorEmail:  "test@test.com",
		TokenUsage:   &types.TokenUsage{InputTokens: 100, OutputTokens: 7},
	}))
}

func (f deleteFixture) remoteRefs(t *testing.T) string {
	t.Helper()
	return testutil.RunGit(t, f.bareDir, "for-each-ref", "--format=%(refname)")
}

func saveDeleteState(t *testing.T, state *SessionState) {
	t.Helper()
	if state.StartedAt.IsZero() {
		state.StartedAt = time.Now()
	}
	require.NoError(t, SaveSessionState(context.Background(), state))
}

func TestCheckpointDelete_RefsBackend_PlanThenExecute(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	other := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A2C")
	f.writeCheckpoint(t, cid, "sess-1")
	f.writeCheckpoint(t, other, "sess-1")
	ref, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", ref.String()+":"+ref.String())
	saveDeleteState(t, &SessionState{SessionID: "sess-1", Phase: session.PhaseEnded, LastCheckpointID: cid})

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	assert.Equal(t, ref, plan.LocalRef)
	assert.False(t, plan.LocalV1)
	require.Len(t, plan.HolderTargets(), 1)
	assert.Equal(t, []string{"origin"}, plan.HolderTargets()[0].Remotes)
	require.Len(t, plan.Sessions, 1)
	assert.Equal(t, CheckpointDeleteSession{SessionID: "sess-1", Agent: "Claude Code", InputTokens: 100, OutputTokens: 7}, plan.Sessions[0])
	require.Len(t, plan.SessionStates, 1)
	assert.False(t, plan.SessionStates[0].Active, "an ended session is not active")
	require.Len(t, plan.OtherLocalCheckpoints, 1, "the other checkpoint of sess-1 is reported")
	assert.Equal(t, other, plan.OtherLocalCheckpoints[0].CheckpointID)

	// Planning wrote nothing.
	assert.Contains(t, testutil.RunGit(t, f.workDir, "for-each-ref", "--format=%(refname)"), ref.String())
	assert.Contains(t, f.remoteRefs(t), ref.String())
	st, err := LoadSessionState(t.Context(), "sess-1")
	require.NoError(t, err)
	assert.Equal(t, cid, st.LastCheckpointID)

	repo, err := gitrepo.OpenPath(f.workDir)
	require.NoError(t, err)
	defer repo.Close()
	queue, err := checkpoint.PushQueueForRepo(t.Context(), repo)
	require.NoError(t, err)
	require.NoError(t, queue.EnqueueEntry(checkpoint.PushQueueEntry{Ref: ref}))

	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: plan.HolderTargets()})
	require.NoError(t, err)
	assert.False(t, result.Failed())
	assert.Equal(t, DeleteOutcomeDeleted, result.LocalRef)
	require.Len(t, result.Targets, 1)
	assert.Equal(t, DeleteOutcomeDeleted, result.Targets[0].Ref)

	assert.NotContains(t, testutil.RunGit(t, f.workDir, "for-each-ref", "--format=%(refname)"), ref.String())
	assert.NotContains(t, f.remoteRefs(t), ref.String())
	queued, err := queue.Peek()
	require.NoError(t, err)
	assert.NotContains(t, queued, ref, "the deleted ref must leave the push queue")
	st, err = LoadSessionState(t.Context(), "sess-1")
	require.NoError(t, err)
	assert.Empty(t, st.LastCheckpointID)
	deleted, err := checkpoint.LoadDeletedCheckpoints(t.Context())
	require.NoError(t, err)
	assert.True(t, deleted.Contains(cid))
	otherRef, err := checkpoint.RefName(other)
	require.NoError(t, err)
	assert.Contains(t, testutil.RunGit(t, f.workDir, "for-each-ref", "--format=%(refname)"), otherRef.String(),
		"other checkpoints of the same session are only reported, never deleted")
}

func TestPlanCheckpointDelete_NotFound(t *testing.T) {
	newDeleteFixture(t, "git-refs")
	_, err := PlanCheckpointDelete(t.Context(), id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B"), CheckpointDeletePlanOptions{})
	require.ErrorIs(t, err, ErrCheckpointDeleteNotFound)
}

// A remote-only checkpoint (already gone locally) is still deletable; the
// lease comes from the probe.
func TestCheckpointDelete_RemoteOnly(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	ref, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", ref.String()+":"+ref.String())
	testutil.RunGit(t, f.workDir, "update-ref", "-d", ref.String())

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	assert.False(t, plan.HasLocalCopy())
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: plan.HolderTargets()})
	require.NoError(t, err)
	assert.Equal(t, DeleteOutcomeAbsent, result.LocalRef)
	assert.NotContains(t, f.remoteRefs(t), ref.String())
}

// A remote that rejects the delete is reported per target; the local copy is
// still gone (no restore) and nothing re-queues it.
func TestCheckpointDelete_RejectedTargetIsReported(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	ref, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", ref.String()+":"+ref.String())
	require.NoError(t, os.WriteFile(filepath.Join(f.bareDir, "hooks", "pre-receive"),
		[]byte("#!/bin/sh\necho 'checkpoint deletes are not allowed' >&2\nexit 1\n"), 0o755))

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: plan.HolderTargets()})
	require.NoError(t, err)
	assert.True(t, result.Failed())
	assert.Equal(t, DeleteOutcomeFailed, result.Targets[0].Ref)
	assert.Contains(t, result.Targets[0].Error, "rejected by the remote")
	assert.Equal(t, DeleteOutcomeDeleted, result.LocalRef, "the local delete is not rolled back")
	assert.Contains(t, f.remoteRefs(t), ref.String())
}

func TestCheckpointDelete_LocalOnlyLeavesRemote(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	ref, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", ref.String()+":"+ref.String())

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: plan.HolderTargets(), LocalOnly: true})
	require.NoError(t, err)
	assert.Empty(t, result.Targets)
	assert.Equal(t, DeleteOutcomeDeleted, result.LocalRef)
	assert.Contains(t, f.remoteRefs(t), ref.String())
}

// The remote's v1 branch can be ahead of this clone, carrying a session another
// clone added under the same ID. The delete removes the whole subtree on the
// remote's own tip, and never pushes this clone's unpushed v1 commits.
func TestCheckpointDelete_V1RemoteAheadAndUnpushedLocalCommits(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1")
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", "entire/checkpoints/v1")

	// Another clone adds a second session under the same checkpoint.
	cloneDir := t.TempDir()
	testutil.RunGit(t, cloneDir, "clone", "--no-checkout", f.bareDir, ".")
	testutil.RunGit(t, cloneDir, "config", "user.email", "o@example.com")
	testutil.RunGit(t, cloneDir, "config", "user.name", "Other")
	testutil.RunGit(t, cloneDir, "fetch", "origin", "entire/checkpoints/v1:entire/checkpoints/v1")
	extraTree := addFileToBranchTree(t, cloneDir, "entire/checkpoints/v1", cid.Path()+"/1/full.jsonl", "other clone's session")
	extraCommit := strings.TrimSpace(testutil.RunGit(t, cloneDir, "commit-tree", extraTree, "-p", "entire/checkpoints/v1", "-m", "other clone"))
	testutil.RunGit(t, cloneDir, "push", "--no-verify", "origin", extraCommit+":refs/heads/entire/checkpoints/v1")

	// This clone has an unpushed, unrelated v1 commit.
	unpushed := id.MustCheckpointID("b2c3d4e5f6a1")
	f.writeCheckpoint(t, unpushed, "sess-2")

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	assert.True(t, plan.LocalV1)
	holders := plan.HolderTargets()
	require.Len(t, holders, 1)
	assert.Equal(t, V1CopyUnknown, holders[0].V1, "the remote tip is not local, so presence is verified at delete time")

	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: holders})
	require.NoError(t, err)
	require.False(t, result.Failed(), "%+v", result.Targets)
	assert.Equal(t, DeleteOutcomeDeleted, result.LocalV1)
	assert.Equal(t, DeleteOutcomeDeleted, result.Targets[0].V1)

	remoteTree := testutil.RunGit(t, f.bareDir, "ls-tree", "-r", "--name-only", "entire/checkpoints/v1")
	assert.NotContains(t, remoteTree, cid.Path()+"/", "the whole subtree, including the other clone's session, is gone")
	assert.NotContains(t, remoteTree, unpushed.Path()+"/", "unpushed local v1 commits must not be pushed by a delete")
	localTree := testutil.RunGit(t, f.workDir, "ls-tree", "-r", "--name-only", "entire/checkpoints/v1")
	assert.NotContains(t, localTree, cid.Path()+"/")
	assert.Contains(t, localTree, unpushed.Path()+"/")

	// The remote was ahead before the delete, so local and remote v1 differ by
	// more than the two removal commits: local v1 is left for the next push to
	// reconcile rather than silently rebuilt.
	remoteTip := strings.TrimSpace(testutil.RunGit(t, f.bareDir, "rev-parse", "entire/checkpoints/v1"))
	assert.NotEqual(t, remoteTip, strings.TrimSpace(testutil.RunGit(t, f.workDir, "rev-parse", "entire/checkpoints/v1")))
}

// addFileToBranchTree returns a tree hash: branch's tree plus one file.
func addFileToBranchTree(t *testing.T, dir, branch, path, content string) string {
	t.Helper()
	indexFile := filepath.Join(t.TempDir(), "index")
	env := append(testutil.GitIsolatedEnv(), "GIT_INDEX_FILE="+indexFile)
	run := func(stdin string, args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = env
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run("", "read-tree", branch)
	blob := run(content, "hash-object", "-w", "--stdin")
	run("", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path)
	return run("", "write-tree")
}

// On a git-branch primary, the next pre-push sends the local v1 branch to the
// sync remote. A delete that removes the local v1 copy but leaves that
// remote's copy would have the push remove it anyway, so it is refused before
// anything is written.
func TestCheckpointDelete_BranchPrimaryRefusesLocalV1RemovalThatWouldPropagate(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1")
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", "entire/checkpoints/v1")

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{LocalOnly: true})
	require.NoError(t, err)
	require.True(t, plan.LocalV1)
	require.Len(t, plan.Targets, 1)
	assert.True(t, plan.Targets[0].Reachable, "--local-only probes the v1 push destination, and only it")
	assert.Equal(t, V1CopyPresent, plan.Targets[0].V1)

	err = plan.CheckLocalV1Propagation(nil, SelectionLocalOnly)
	require.ErrorIs(t, err, ErrCheckpointDeleteV1WouldPropagate)
	assert.Contains(t, err.Error(), "run without --local-only")

	_, err = ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{LocalOnly: true})
	require.ErrorIs(t, err, ErrCheckpointDeleteV1WouldPropagate)
	assert.Contains(t, testutil.RunGit(t, f.workDir, "ls-tree", "-r", "--name-only", "entire/checkpoints/v1"), cid.Path()+"/",
		"a refused delete writes nothing")
	deleted, err := checkpoint.LoadDeletedCheckpoints(t.Context())
	require.NoError(t, err)
	assert.False(t, deleted.Contains(cid), "a refused delete records nothing")

	// Selecting the sync remote too is allowed.
	full, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	require.NoError(t, full.CheckLocalV1Propagation(full.HolderTargets(), SelectionAllHolders))
	err = full.CheckLocalV1Propagation(nil, SelectionRemoteFlag)
	require.ErrorIs(t, err, ErrCheckpointDeleteV1WouldPropagate, "a selection that leaves the sync remote out is refused like --local-only")
	assert.Contains(t, err.Error(), "add --remote origin")
	err = full.CheckLocalV1Propagation(nil, SelectionPrompt)
	require.ErrorIs(t, err, ErrCheckpointDeleteV1WouldPropagate)
	assert.Contains(t, err.Error(), "select origin too")
}

// --local-only never contacts a remote: targets are listed, unchecked.
func TestPlanCheckpointDelete_LocalOnlySkipsTheProbe(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	testutil.RunGit(t, f.workDir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing"))

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{LocalOnly: true})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Targets)
	for _, target := range plan.Targets {
		assert.True(t, target.NotChecked)
		assert.False(t, target.Reachable)
		assert.Empty(t, target.ProbeError, "an unchecked target was never probed")
	}
	assert.Empty(t, plan.Warnings, "nothing was unreachable, because nothing was contacted")
}

// A running session blocks a delete only through a field it could write the
// ID back from. Its checkpoint history cannot, so an older checkpoint of a
// running session is listed for clearing without needing --force.
func TestPlanCheckpointDelete_HistoryAloneDoesNotBlock(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-old")
	saveDeleteState(t, &SessionState{SessionID: "sess-old", Phase: session.PhaseActive, CheckpointIDs: []id.CheckpointID{cid}})
	saveDeleteState(t, &SessionState{SessionID: "sess-last", Phase: session.PhaseActive, LastCheckpointID: cid, CheckpointIDs: []id.CheckpointID{cid}})

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{LocalOnly: true})
	require.NoError(t, err)
	states := map[string]CheckpointDeleteState{}
	for _, s := range plan.SessionStates {
		states[s.SessionID] = s
	}
	require.Len(t, states, 2)
	assert.Equal(t, []string{"checkpoint_ids"}, states["sess-old"].Fields)
	assert.False(t, states["sess-old"].Active, "a running session holding the ID only in its history does not block")
	assert.Equal(t, []string{"last_checkpoint_id", "checkpoint_ids"}, states["sess-last"].Fields)
	assert.True(t, states["sess-last"].Active, "a running session that could restore the trailer blocks")
	require.Len(t, plan.ActiveStates(), 1)
}

// The same repository reached under two spellings (push URL and fetch URL)
// shows up as two targets; the second lease fails with "stale info" because
// the first already deleted the ref. That is success, not a failure.
func TestDeleteRemoteRef_StaleLeaseOnAbsentRefIsAbsent(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	ref, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	staleOID := plumbing.NewHash("1111111111111111111111111111111111111111")

	outcome, reason := deleteRemoteRef(t.Context(), f.workDir, f.bareDir, cid, ref, staleOID)
	assert.Equal(t, DeleteOutcomeAbsent, outcome, reason)

	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", ref.String()+":"+ref.String())
	outcome, reason = deleteRemoteRef(t.Context(), f.workDir, f.bareDir, cid, ref, staleOID)
	assert.Equal(t, DeleteOutcomeFailed, outcome, "a copy that changed since the probe is still a failure")
	assert.Contains(t, reason, "changed since it was inspected")
	assert.Contains(t, f.remoteRefs(t), ref.String())
}

// A delete that fails before removing any copy takes the ID off the deleted
// list again, so hooks do not strip a checkpoint that still exists.
func TestExecuteCheckpointDelete_UnrecordsWhenNothingWasDeleted(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	plan.LocalRefOID = plumbing.NewHash("1111111111111111111111111111111111111111") // the ref moved since planning

	_, err = ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{LocalOnly: true})
	require.Error(t, err)
	deleted, err := checkpoint.LoadDeletedCheckpoints(t.Context())
	require.NoError(t, err)
	assert.False(t, deleted.Contains(cid))
	assert.Contains(t, testutil.RunGit(t, f.workDir, "for-each-ref", "--format=%(refname)"), plan.LocalRef.String())
}

// A git-branch mirror writes ULID checkpoints onto the local v1 branch too;
// the delete removes that copy as well.
func TestCheckpointDelete_RefsPrimaryWithBranchMirrorRemovesV1Copy(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	t.Setenv("ENTIRE_CHECKPOINTS_MIRRORS", "git-branch")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	require.Contains(t, testutil.RunGit(t, f.workDir, "ls-tree", "-r", "--name-only", "entire/checkpoints/v1"), cid.Path()+"/",
		"fixture: the mirror holds a copy")

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{LocalOnly: true})
	require.NoError(t, err)
	assert.True(t, plan.LocalV1)
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{LocalOnly: true})
	require.NoError(t, err)
	assert.Equal(t, DeleteOutcomeDeleted, result.LocalRef)
	assert.Equal(t, DeleteOutcomeDeleted, result.LocalV1)
	assert.NotContains(t, testutil.RunGit(t, f.workDir, "ls-tree", "-r", "--name-only", "entire/checkpoints/v1"), cid.Path()+"/")
}

// StatesCleared lists only the states the delete actually changed.
func TestExecuteCheckpointDelete_StatesClearedOnlyListsChangedStates(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	saveDeleteState(t, &SessionState{SessionID: "sess-1", Phase: session.PhaseEnded, LastCheckpointID: cid})

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{LocalOnly: true})
	require.NoError(t, err)
	require.Len(t, plan.SessionStates, 1)
	// The session moved on between planning and the delete.
	saveDeleteState(t, &SessionState{SessionID: "sess-1", Phase: session.PhaseEnded})

	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{LocalOnly: true})
	require.NoError(t, err)
	assert.Empty(t, result.StatesCleared)
}

// The sync remote could not be probed: the delete cannot know whether the next
// push would remove a copy there, so it refuses, and says to retry.
func TestCheckLocalV1Propagation_UnreachableSyncRemote(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1")
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", "entire/checkpoints/v1")
	testutil.RunGit(t, f.workDir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing"))

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	err = plan.CheckLocalV1Propagation(plan.HolderTargets(), SelectionAllHolders)
	require.ErrorIs(t, err, ErrCheckpointDeleteV1WouldPropagate)
	assert.Contains(t, err.Error(), "could not be reached")
	assert.Contains(t, err.Error(), "retry when origin is reachable")
	assert.NotContains(t, err.Error(), "--local-only")
}

// --local-only probes only the sync remote; a checkpoint that never reached it
// is not refused.
func TestCheckpointDelete_LocalOnlyAllowedWhenSyncRemoteHasNoV1Copy(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1") // never pushed

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{LocalOnly: true})
	require.NoError(t, err)
	require.NoError(t, plan.CheckLocalV1Propagation(nil, SelectionLocalOnly))
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{LocalOnly: true})
	require.NoError(t, err)
	assert.Equal(t, DeleteOutcomeDeleted, result.LocalV1)
}

// git pushes the v1 branch to every pushurl of the sync remote; each one is a
// destination the local removal would reach.
func TestCheckLocalV1Propagation_EveryPushURL(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	second := t.TempDir()
	testutil.RunGit(t, second, "init", "--bare")
	testutil.RunGit(t, f.workDir, "remote", "set-url", "--add", "--push", "origin", f.bareDir)
	testutil.RunGit(t, f.workDir, "remote", "set-url", "--add", "--push", "origin", second)
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1")
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", "entire/checkpoints/v1")

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{f.bareDir, second}, plan.V1PushURLs)
	require.NoError(t, plan.CheckLocalV1Propagation(plan.HolderTargets(), SelectionAllHolders))

	var onlyFirst []CheckpointDeleteTarget
	for _, target := range plan.HolderTargets() {
		if target.URL == f.bareDir {
			onlyFirst = append(onlyFirst, target)
		}
	}
	err = plan.CheckLocalV1Propagation(onlyFirst, SelectionPrompt)
	require.ErrorIs(t, err, ErrCheckpointDeleteV1WouldPropagate)
	assert.Contains(t, err.Error(), second)
}

// A misconfigured checkpoint_push_remote elects nothing, but pre-push still
// sends v1 to the dedicated checkpoint_remote URL; the delete must know that.
func TestResolveDeleteTargets_DedicatedStoreWithoutElectedRemote(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	testutil.RunGit(t, f.workDir, "remote", "set-url", "origin", "git@github.com:org/app.git")
	require.NoError(t, os.MkdirAll(filepath.Join(f.workDir, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.workDir, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_push_remote": "nope", "checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`), 0o644))

	plan := &CheckpointDeletePlan{CheckpointID: id.MustCheckpointID("a1b2c3d4e5f6")}
	targets := resolveDeleteTargets(t.Context(), f.workDir, plan)
	require.Len(t, plan.V1PushURLs, 1)
	assert.Contains(t, plan.V1PushURLs[0], "org/checkpoints")
	assert.True(t, slices.ContainsFunc(targets, func(target CheckpointDeleteTarget) bool { return target.URL == plan.V1PushURLs[0] }),
		"the destination is a selectable target")
}

func TestClassifyRemoteV1_UnfetchedTipIsUnknown(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	repo, err := gitrepo.OpenPath(f.workDir)
	require.NoError(t, err)
	defer repo.Close()
	ulid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	unfetched := plumbing.NewHash("1111111111111111111111111111111111111111")

	assert.Equal(t, V1CopyUnknown, classifyRemoteV1(repo, ulid, unfetched))
}

// A git-refs clone still removes a ULID copy that another clone (or this one
// under an earlier backend) pushed to the remote v1 branch.
func TestCheckpointDelete_RefsPrimaryRemovesRemoteV1CopyPushedElsewhere(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")

	otherDir := t.TempDir()
	testutil.InitRepo(t, otherDir)
	tree := addFileToBranchTree(t, otherDir, "--empty", cid.Path()+"/0/full.jsonl", "other clone's session")
	commit := strings.TrimSpace(testutil.RunGit(t, otherDir, "commit-tree", tree, "-m", "other clone"))
	testutil.RunGit(t, otherDir, "push", "--no-verify", f.bareDir, commit+":refs/heads/entire/checkpoints/v1")

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	holders := plan.HolderTargets()
	require.Len(t, holders, 1)
	assert.Equal(t, V1CopyUnknown, holders[0].V1)

	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: holders})
	require.NoError(t, err)
	require.False(t, result.Failed(), "%+v", result.Targets)
	assert.Equal(t, DeleteOutcomeDeleted, result.Targets[0].V1)
	assert.NotContains(t, testutil.RunGit(t, f.bareDir, "ls-tree", "-r", "--name-only", "entire/checkpoints/v1"), cid.Path()+"/")
}

// A retry that fails before deleting anything must not take the ID off the
// list an earlier run put it on.
func TestExecuteCheckpointDelete_KeepsAnEarlierRunsRecord(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	recordDeleted(t, cid)

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	plan.LocalRefOID = plumbing.NewHash("1111111111111111111111111111111111111111")
	_, err = ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{LocalOnly: true})
	require.Error(t, err)

	deleted, err := checkpoint.LoadDeletedCheckpoints(t.Context())
	require.NoError(t, err)
	assert.True(t, deleted.Contains(cid))
}

// Remote-only, and the only remote refuses: nothing was removed, so nothing
// stays recorded.
func TestExecuteCheckpointDelete_UnrecordsWhenEveryRemoteFailed(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	ref, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", ref.String()+":"+ref.String())
	testutil.RunGit(t, f.workDir, "update-ref", "-d", ref.String())
	require.NoError(t, os.WriteFile(filepath.Join(f.bareDir, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o755))

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: plan.HolderTargets()})
	require.NoError(t, err)
	require.True(t, result.Failed())

	deleted, err := checkpoint.LoadDeletedCheckpoints(t.Context())
	require.NoError(t, err)
	assert.False(t, deleted.Contains(cid))
}

// With OPF enabled, the pre-push rewrite refuses a local v1 that diverged from
// the remote. After a delete that reached the remote (with an unpushed local
// checkpoint in between), the rewrite must still go through.
func TestCheckpointDelete_OPFRewriteAfterRemoteV1Delete(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1")
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", "entire/checkpoints/v1")
	f.writeCheckpoint(t, id.MustCheckpointID("b2c3d4e5f6a1"), "sess-2") // unpushed

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: plan.HolderTargets()})
	require.NoError(t, err)
	require.False(t, result.Failed())

	configureFakeOPF(t, &fakeOPFForRewrite{})
	repo, err := gitrepo.OpenPath(f.workDir)
	require.NoError(t, err)
	defer repo.Close()
	_, err = RewriteUnpushedV1WithOPF(t.Context(), repo, "origin")
	var diverged *V1DivergedError
	require.NotErrorAs(t, err, &diverged, "local v1 must not diverge from the remote after a delete")
}

// A remote whose v1 was force-rewritten has diverged from this clone before
// the delete. Rebuilding local v1 on the pushed removal would hide that from
// OPF's pre-push check, so the delete leaves local v1 alone and the check still
// refuses.
func TestCheckpointDelete_ForceRewrittenRemoteV1StaysDiverged(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1")
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", "entire/checkpoints/v1")
	// Rewrite the tip: same content, different commit, on the same parent.
	// The branches still share history, so only the pair check stops a rebuild.
	tree := strings.TrimSpace(testutil.RunGit(t, f.bareDir, "rev-parse", "entire/checkpoints/v1^{tree}"))
	parent := strings.TrimSpace(testutil.RunGit(t, f.bareDir, "rev-parse", "entire/checkpoints/v1^"))
	rewritten := strings.TrimSpace(testutil.RunGit(t, f.bareDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit-tree", tree, "-p", parent, "-m", "rewritten history"))
	testutil.RunGit(t, f.bareDir, "update-ref", "refs/heads/entire/checkpoints/v1", rewritten)

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: plan.HolderTargets()})
	require.NoError(t, err)
	require.False(t, result.Failed(), "%+v", result.Targets)
	require.Equal(t, DeleteOutcomeDeleted, result.Targets[0].V1)

	configureFakeOPF(t, &fakeOPFForRewrite{})
	repo, err := gitrepo.OpenPath(f.workDir)
	require.NoError(t, err)
	defer repo.Close()
	_, err = RewriteUnpushedV1WithOPF(t.Context(), repo, "origin")
	var diverged *V1DivergedError
	require.ErrorAs(t, err, &diverged, "a divergence the delete did not cause must still be refused")
}

// Losing the compare-and-swap leaves local v1 where a concurrent writer put it
// and deletes nothing: the pushed commit is not this rebuild's to clean up.
func TestAdoptRemoteV1Removal_LostRaceKeepsObjects(t *testing.T) {
	f := newDeleteFixture(t, "git-branch")
	cid := id.MustCheckpointID("a1b2c3d4e5f6")
	f.writeCheckpoint(t, cid, "sess-1")
	repo, err := gitrepo.OpenPath(f.workDir)
	require.NoError(t, err)
	defer repo.Close()
	base := refTip(repo, v1BranchRef)
	localRemoval, err := buildCheckpointRemovalCommit(t.Context(), repo, base, cid)
	require.NoError(t, err)
	removalTree := strings.TrimSpace(testutil.RunGit(t, f.workDir, "rev-parse", localRemoval.String()+"^{tree}"))
	pushed := plumbing.NewHash(strings.TrimSpace(testutil.RunGit(t, f.workDir, "commit-tree", removalTree, "-p", base.String(), "-m", "remote removal")))
	// A concurrent writer moved local v1 past the removal.
	concurrent := strings.TrimSpace(testutil.RunGit(t, f.workDir, "commit-tree", removalTree, "-p", localRemoval.String(), "-m", "concurrent"))
	testutil.RunGit(t, f.workDir, "update-ref", "refs/heads/entire/checkpoints/v1", concurrent)

	err = adoptRemoteV1Removal(t.Context(), repo, cid, localRemoval, localRemoval, pushed)
	require.Error(t, err, "the ref moved since the snapshot")
	assert.Equal(t, concurrent, strings.TrimSpace(testutil.RunGit(t, f.workDir, "rev-parse", "entire/checkpoints/v1")))
	testutil.RunGit(t, f.workDir, "cat-file", "-e", pushed.String())
}

// A failure that is not a definitive rejection (here a transport error) may
// have removed the copy anyway, so the ID stays recorded.
func TestExecuteCheckpointDelete_KeepsRecordWhenAFailureIsAmbiguous(t *testing.T) {
	f := newDeleteFixture(t, "git-refs")
	cid := id.MustCheckpointID("01K6ZQ2M8E3V7R5T9Y4X6W2A1B")
	f.writeCheckpoint(t, cid, "sess-1")
	ref, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	testutil.RunGit(t, f.workDir, "push", "--no-verify", "origin", ref.String()+":"+ref.String())
	testutil.RunGit(t, f.workDir, "update-ref", "-d", ref.String())

	plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{})
	require.NoError(t, err)
	targets := plan.HolderTargets()
	require.Len(t, targets, 1)
	targets[0].URL = filepath.Join(t.TempDir(), "gone") // the connection fails mid-delete
	result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{Targets: targets})
	require.NoError(t, err)
	require.True(t, result.Failed())

	deleted, err := checkpoint.LoadDeletedCheckpoints(t.Context())
	require.NoError(t, err)
	assert.True(t, deleted.Contains(cid), "an ambiguous failure keeps the record")
}

// A checkpoint can hold a ref under each spelling of its shard. A delete
// removes both, or the one left behind is read and pushed as the checkpoint.
func TestCheckpointDelete_RemovesBothShardSpellings(t *testing.T) {
	cid := id.MustCheckpointID("01M2DCHJCHTR9T9MZTSB7WV76B")
	canonical, err := checkpoint.RefName(cid)
	require.NoError(t, err)
	folded, ok := checkpoint.FoldedRefName(cid)
	require.True(t, ok)
	// A legacy checkpoint whose shard is the lowercase spelling of cid's.
	legacy := plumbing.ReferenceName(checkpoint.CheckpointRefPrefix + "6b/0da4f302686b")

	for _, tc := range []struct {
		name  string
		split func(t *testing.T, dir, earlier, later string)
	}{
		{"both packed", func(t *testing.T, dir, earlier, later string) {
			t.Helper()
			testutil.RunGit(t, dir, "update-ref", canonical.String(), later)
			testutil.RunGit(t, dir, "pack-refs", "--all")
			testutil.RunGit(t, dir, "update-ref", folded.String(), earlier)
			testutil.RunGit(t, dir, "pack-refs", "--all")
		}},
		// How the split forms on a case-insensitive filesystem: the canonical
		// ref is packed, a legacy ref recreates the shard directory in
		// lowercase, and the next update lands there as a loose file. While it
		// is loose, the packed name resolves to it too. On a case-sensitive
		// filesystem this leaves one ref, which the delete must still remove.
		{"one packed, one loose", func(t *testing.T, dir, earlier, later string) {
			t.Helper()
			testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
			testutil.RunGit(t, dir, "pack-refs", "--all")
			testutil.RunGit(t, dir, "update-ref", legacy.String(), earlier)
			testutil.RunGit(t, dir, "update-ref", canonical.String(), later, earlier)
		}},
		// Both spellings at one commit, one packed and one loose. On a
		// case-insensitive filesystem deleting the packed name passes its check
		// against the loose file and removes both, so the second delete finds
		// nothing left.
		{"one packed, one loose, same commit", func(t *testing.T, dir, earlier, _ string) {
			t.Helper()
			testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
			testutil.RunGit(t, dir, "pack-refs", "--all")
			testutil.RunGit(t, dir, "update-ref", legacy.String(), earlier)
			testutil.RunGit(t, dir, "update-ref", folded.String(), earlier)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeleteFixture(t, "git-refs")
			testutil.RunGit(t, f.workDir, "config", "core.ignorecase", "true")
			// With core.ignorecase=true the store writes the lowercase shard.
			f.writeCheckpoint(t, cid, "sess-1")
			earlier := revParse(t, f.workDir, folded.String())
			f.writeCheckpoint(t, cid, "sess-2")
			later := revParse(t, f.workDir, folded.String())
			testutil.RunGit(t, f.workDir, "update-ref", "-d", folded.String())
			tc.split(t, f.workDir, earlier, later)
			enqueueInRepoAt(t, f.workDir, canonical, folded)

			plan, err := PlanCheckpointDelete(t.Context(), cid, CheckpointDeletePlanOptions{LocalOnly: true})
			require.NoError(t, err)
			result, err := ExecuteCheckpointDelete(t.Context(), plan, CheckpointDeleteOptions{LocalOnly: true})
			require.NoError(t, err)
			assert.Equal(t, DeleteOutcomeDeleted, result.LocalRef)

			repo, err := gitrepo.OpenPath(f.workDir)
			require.NoError(t, err)
			defer repo.Close()
			exists, err := checkpoint.LocalRefExists(repo, cid)
			require.NoError(t, err)
			left := testutil.RunGit(t, f.workDir, "for-each-ref", "--format=%(refname)", checkpoint.CheckpointRefPrefix)
			assert.False(t, exists, "no ref of the checkpoint may survive:\n%s", left)
			assert.NotContains(t, left, cid.String())
			assert.Empty(t, queuedRefs(t, repo), "both spellings leave the push queue")
		})
	}
}
