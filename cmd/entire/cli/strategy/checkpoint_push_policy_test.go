package strategy

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func TestCheckpointPushOutcomes(t *testing.T) {
	t.Parallel()
	const (
		pushedRef  = plumbing.ReferenceName("refs/entire/checkpoints/aa/aa0000000001")
		waitingRef = plumbing.ReferenceName("refs/entire/checkpoints/bb/bb0000000001")
		absentRef  = plumbing.ReferenceName("refs/entire/checkpoints/cc/cc0000000001")
	)
	tip := plumbing.NewHash("1111111111111111111111111111111111111111")
	drainErr := errors.New("drain push queue: disk full")
	waiting := map[plumbing.ReferenceName]struct{}{pushedRef: {}, waitingRef: {}}
	targets := []CheckpointPushRequest{{Ref: pushedRef}, {Ref: waitingRef}, {Ref: absentRef}}

	tests := []struct {
		name     string
		result   checkpointFlushResult
		flushErr error
		want     []CheckpointPushStatus
	}{
		{
			name:   "a waiting ref the flush did not report left the queue meanwhile",
			result: checkpointFlushResult{pushed: []checkpointRefPush{{name: pushedRef, hash: tip}}},
			want:   []CheckpointPushStatus{CheckpointPushUploaded, CheckpointPushNotWaiting, CheckpointPushNotWaiting},
		},
		{
			name:     "a flush-wide error fails every waiting ref it did not report",
			result:   checkpointFlushResult{pushed: []checkpointRefPush{{name: pushedRef, hash: tip}}},
			flushErr: drainErr,
			want:     []CheckpointPushStatus{CheckpointPushUploaded, CheckpointPushFailed, CheckpointPushNotWaiting},
		},
		{
			name:     "a flush that failed before reporting anything",
			flushErr: drainErr,
			want:     []CheckpointPushStatus{CheckpointPushFailed, CheckpointPushFailed, CheckpointPushNotWaiting},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			outcomes := checkpointPushOutcomes(targets, waiting, nil, tt.result, tt.flushErr)
			got := make([]CheckpointPushStatus, 0, len(outcomes))
			for _, outcome := range outcomes {
				got = append(got, outcome.Status)
				if outcome.Status == CheckpointPushFailed {
					require.ErrorIs(t, outcome.Err, drainErr)
				}
			}
			require.Equal(t, tt.want, got)
		})
	}
}

// The OPF decision is made from the refs waiting when the command looked. A
// named ref queued after that must not be sent, or it would skip OPF.
func TestWaitingTargetSelection_LeavesOutRefsNotWaiting(t *testing.T) {
	t.Parallel()
	const (
		waitingRef = plumbing.ReferenceName("refs/entire/checkpoints/aa/aa0000000001")
		laterRef   = plumbing.ReferenceName("refs/entire/checkpoints/bb/bb0000000001")
	)
	pin := plumbing.NewHash("1111111111111111111111111111111111111111")
	waiting := map[plumbing.ReferenceName]struct{}{waitingRef: {}}

	selection, err := waitingTargetSelection([]CheckpointPushRequest{{Ref: waitingRef, Commit: pin}, {Ref: laterRef}}, waiting)
	require.NoError(t, err)

	got, ok := selection.pin(waitingRef)
	require.True(t, ok)
	require.Equal(t, pin, got)
	_, ok = selection.pin(laterRef)
	require.False(t, ok, "a ref that was not waiting is not sent")

	none, err := waitingTargetSelection([]CheckpointPushRequest{{Ref: laterRef}}, waiting)
	require.NoError(t, err)
	_, ok = none.pin(waitingRef)
	require.False(t, ok, "selecting nothing must not fall back to selecting every ref")
}

func TestWaitingTargetSelection_RefusesTwoCommitsForOneRef(t *testing.T) {
	t.Parallel()
	const ref = plumbing.ReferenceName("refs/entire/checkpoints/aa/aa0000000001")
	_, err := waitingTargetSelection([]CheckpointPushRequest{
		{Ref: ref, Commit: plumbing.NewHash("1111111111111111111111111111111111111111")},
		{Ref: ref, Commit: plumbing.NewHash("2222222222222222222222222222222222222222")},
	}, map[plumbing.ReferenceName]struct{}{ref: {}})
	require.Error(t, err)
}

// pushOfCommit is a pre-push line sending commit under a new branch name.
func pushOfCommit(commit string) []PrePushRef {
	return []PrePushRef{{LocalRef: commit, LocalSHA: commit, RemoteRef: "refs/heads/copy", RemoteSHA: plumbing.ZeroHash.String()}}
}

func revParse(t *testing.T, dir, rev string) string {
	t.Helper()
	return strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", rev))
}

func enqueueInRepoAt(t *testing.T, dir string, refs ...plumbing.ReferenceName) {
	t.Helper()
	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	defer repo.Close()
	enqueueRefs(t, repo, refs)
}

func TestCheckOuterPushOfHeldCommits_RefusesCurrentVersionOnly(t *testing.T) {
	workDir, _, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir)
	enqueueInRepoAt(t, workDir, refs[0])
	older := revParse(t, workDir, refs[0].String())
	testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "newer checkpoint version")
	current := revParse(t, workDir, "HEAD")
	testutil.RunGit(t, workDir, "update-ref", refs[0].String(), current)

	err := checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(current), "test holds it")
	require.ErrorIs(t, err, ErrOuterPushCarriesHeldCheckpoints, "the current version is held")

	require.NoError(t, checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(older), "test holds it"),
		"an older version is not matched")
}

// holdOrphanCheckpoint points ref at a new root commit, the shape a checkpoint
// version has, queues it, and returns that commit.
func holdOrphanCheckpoint(t *testing.T, workDir string, ref plumbing.ReferenceName) string {
	t.Helper()
	tip := rootCommit(t, workDir, "held checkpoint")
	testutil.RunGit(t, workDir, "update-ref", ref.String(), tip)
	enqueueInRepoAt(t, workDir, ref)
	return tip
}

// rootCommit writes a parentless commit, so its history shares nothing with
// the working branch, as a checkpoint version's does not.
func rootCommit(t *testing.T, workDir, message string) string {
	t.Helper()
	emptyTree := strings.TrimSpace(testutil.RunGit(t, workDir, "hash-object", "-t", "tree", "-w", "--stdin"))
	return strings.TrimSpace(testutil.RunGit(t, workDir, "commit-tree", emptyTree, "-m", message))
}

func commitOnto(t *testing.T, workDir string, parents ...string) string {
	t.Helper()
	args := []string{"commit-tree", "HEAD^{tree}", "-m", "built on top"}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return strings.TrimSpace(testutil.RunGit(t, workDir, args...))
}

func pushOfBranch(local, remote string) PrePushRef {
	return PrePushRef{LocalRef: "refs/heads/feature", LocalSHA: local, RemoteRef: "refs/heads/feature", RemoteSHA: remote}
}

// A commit whose history holds a waiting checkpoint's current version sends
// that version too, whether it was built on it or merged it in, unless the
// remote already has it under the ref being updated.
func TestCheckOuterPushOfHeldCommits_HistoryContainingHeldVersion(t *testing.T) {
	workDir, _, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir)
	held := holdOrphanCheckpoint(t, workDir, refs[0])
	head := revParse(t, workDir, "HEAD")
	unknown := strings.Repeat("e", len(head))
	builtOn := commitOnto(t, workDir, held)
	merged := commitOnto(t, workDir, head, held)

	tagOnTree := PrePushRef{LocalRef: "refs/tags/tree", LocalSHA: revParse(t, workDir, "HEAD^{tree}"), RemoteRef: "refs/tags/tree", RemoteSHA: plumbing.ZeroHash.String()}

	for _, tc := range []struct {
		name    string
		lines   []PrePushRef
		refused bool
	}{
		{"built on it", pushOfCommit(builtOn), true},
		{"merged in", []PrePushRef{pushOfBranch(merged, head)}, true},
		{"remote commit not here", []PrePushRef{pushOfBranch(builtOn, unknown)}, true},
		{"beside a tag on a tree", []PrePushRef{tagOnTree, pushOfBranch(builtOn, plumbing.ZeroHash.String())}, true},
		{"remote already has it", []PrePushRef{pushOfBranch(commitOnto(t, workDir, builtOn), builtOn)}, false},
		{"unrelated history", []PrePushRef{pushOfBranch(commitOnto(t, workDir, head), head)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkOuterPushOfHeldCommits(t.Context(), tc.lines, "test holds it")
			if tc.refused {
				require.ErrorIs(t, err, ErrOuterPushCarriesHeldCheckpoints)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCheckOuterPushOfHeldCommits_PackedRefs(t *testing.T) {
	workDir, _, refs := setupRepoWithCheckpointRefs(t)
	t.Chdir(workDir)
	enqueueInRepoAt(t, workDir, refs...)
	testutil.RunGit(t, workDir, "pack-refs", "--all")

	err := checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(revParse(t, workDir, refs[1].String())), "test holds it")
	require.ErrorIs(t, err, ErrOuterPushCarriesHeldCheckpoints)
}

// foldedShardShapes are the states a ref stored under the other spelling of
// its shard is checked in: loose and packed, on a queue looked up ref by ref
// and on one long enough to list the namespace.
var foldedShardShapes = []struct { //nolint:gochecknoglobals // shared test table
	name           string
	packed, listed bool
}{
	{"loose", false, false},
	{"packed", true, false},
	{"loose, listed queue", false, true},
	{"packed, listed queue", true, true},
}

// setupFoldedShardQueue queues a checkpoint whose ref is stored under the other
// spelling of its shard, and returns the queued name and the ref's tip.
func setupFoldedShardQueue(t *testing.T, workDir string, packed, listed bool) (queued plumbing.ReferenceName, tip string) {
	t.Helper()
	if listed {
		enqueueInRepoAt(t, workDir, createCheckpointRefs(t, workDir, checkpointRefListingMinQueue, revParse(t, workDir, "HEAD"))...)
	}
	testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "folded checkpoint")
	tip = revParse(t, workDir, "HEAD")
	_, queued = foldedShardFixture(t, workDir, tip)
	enqueueInRepoAt(t, workDir, queued)
	if packed {
		testutil.RunGit(t, workDir, "pack-refs", "--all")
	}
	return queued, tip
}

// A waiting checkpoint is held whichever spelling of its shard the ref is
// stored under, and still is once git packs the ref.
func TestCheckOuterPushOfHeldCommits_CaseFoldedShard(t *testing.T) {
	for _, shape := range foldedShardShapes {
		t.Run(shape.name, func(t *testing.T) {
			workDir, _, _ := setupRepoWithCheckpointRefs(t)
			t.Chdir(workDir)
			_, tip := setupFoldedShardQueue(t, workDir, shape.packed, shape.listed)

			err := checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(tip), "test holds it")

			require.ErrorIs(t, err, ErrOuterPushCarriesHeldCheckpoints)
		})
	}
}

// A checkpoint can hold a ref under each spelling of its shard at commits on
// different histories. Each is a version of the waiting checkpoint that a later
// push sends, so a push of either commit under another name is refused,
// whichever spelling is queued.
func TestCheckOuterPushOfHeldCommits_DivergedShardSpellings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queue  func(stored, canonical plumbing.ReferenceName) []plumbing.ReferenceName
		listed bool
		// loose leaves the later update a loose ref beside the packed entry
		// of the other spelling, the state an update on a case-insensitive
		// disk leaves behind until something packs it.
		loose bool
	}{
		{"both queued", func(s, c plumbing.ReferenceName) []plumbing.ReferenceName { return []plumbing.ReferenceName{s, c} }, false, false},
		{"canonical queued", func(_, c plumbing.ReferenceName) []plumbing.ReferenceName { return []plumbing.ReferenceName{c} }, false, false},
		{"other spelling queued", func(s, _ plumbing.ReferenceName) []plumbing.ReferenceName { return []plumbing.ReferenceName{s} }, false, false},
		{"both queued, listed queue", func(s, c plumbing.ReferenceName) []plumbing.ReferenceName { return []plumbing.ReferenceName{s, c} }, true, false},
		{"canonical loose, other spelling packed", func(s, c plumbing.ReferenceName) []plumbing.ReferenceName { return []plumbing.ReferenceName{s, c} }, false, true},
		{"canonical loose, other spelling packed, one queued", func(_, c plumbing.ReferenceName) []plumbing.ReferenceName { return []plumbing.ReferenceName{c} }, false, true},
		{"canonical loose, other spelling packed, listed queue", func(s, c plumbing.ReferenceName) []plumbing.ReferenceName { return []plumbing.ReferenceName{s, c} }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, _, _ := setupRepoWithCheckpointRefs(t)
			t.Chdir(workDir)
			base := revParse(t, workDir, "HEAD")
			if tc.listed {
				enqueueInRepoAt(t, workDir, createCheckpointRefs(t, workDir, checkpointRefListingMinQueue, base)...)
			}
			testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "one side")
			storedTip := revParse(t, workDir, "HEAD")
			stored, canonical := foldedShardFixture(t, workDir, storedTip)
			testutil.RunGit(t, workDir, "pack-refs", "--all")
			testutil.GitReset(t, workDir, base)
			testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "other side")
			canonicalTip := revParse(t, workDir, "HEAD")
			testutil.RunGit(t, workDir, "update-ref", canonical.String(), canonicalTip)
			if !tc.loose {
				testutil.RunGit(t, workDir, "pack-refs", "--all")
			}
			// for-each-ref, not rev-parse: on a case-insensitive disk a loose
			// ref answers a lookup under either spelling.
			require.Contains(t, testutil.RunGit(t, workDir, "for-each-ref", "--format=%(objectname) %(refname)", stored.String()),
				storedTip+" "+stored.String(), "the split must survive")
			enqueueInRepoAt(t, workDir, tc.queue(stored, canonical)...)

			for _, tip := range []string{canonicalTip, storedTip} {
				err := checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(tip), "test holds it")
				require.ErrorIs(t, err, ErrOuterPushCarriesHeldCheckpoints, "push of %s (canonical %s, stored %s)", tip, canonicalTip, storedTip)
			}
			require.NoError(t, checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(rootCommit(t, workDir, "unrelated")), "test holds it"),
				"a commit no spelling points at is not matched")
		})
	}
}

// The outgoing list names a checkpoint by its queued ref and reports the tip
// of the ref it is stored under, loose or packed.
func TestListOutgoingCheckpoints_CaseFoldedShard(t *testing.T) {
	for _, shape := range foldedShardShapes {
		t.Run(shape.name, func(t *testing.T) {
			workDir, bareDir, _ := setupRepoWithCheckpointRefs(t)
			prepareGitRefsPrePush(t, workDir, bareDir)
			queued, tip := setupFoldedShardQueue(t, workDir, shape.packed, shape.listed)

			out, err := ListOutgoingCheckpoints(t.Context())
			require.NoError(t, err)

			require.Equal(t, OutgoingCheckpoint{
				CheckpointID: id.MustCheckpointID("0000000000ab"), Ref: queued, Commit: plumbing.NewHash(tip),
			}, out.Checkpoints[len(out.Checkpoints)-1])
			require.Zero(t, out.StaleQueueEntries)
		})
	}
}

func TestCheckOuterPushOfHeldCommits_SHA256Repository(t *testing.T) {
	workDir := t.TempDir()
	testutil.RunGit(t, workDir, "init", "--object-format=sha256")
	testutil.RunGit(t, workDir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
	tip := revParse(t, workDir, "HEAD")
	require.Len(t, tip, 64)
	ref := mustRefName(t, id.MustCheckpointID("000000000001"))
	testutil.RunGit(t, workDir, "update-ref", ref.String(), tip)
	t.Chdir(workDir)
	enqueueInRepoAt(t, workDir, ref)

	err := checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(tip), "test holds it")
	require.ErrorIs(t, err, ErrOuterPushCarriesHeldCheckpoints)
}

func TestListOutgoingCheckpoints_ReportsEachTip(t *testing.T) {
	for _, tc := range []struct {
		name   string
		packed bool
	}{
		{"loose", false},
		{"packed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, bareDir, refs := setupRepoWithCheckpointRefs(t)
			prepareGitRefsPrePush(t, workDir, bareDir)
			testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "newer checkpoint version")
			moved := revParse(t, workDir, "HEAD")
			testutil.RunGit(t, workDir, "update-ref", refs[1].String(), moved)
			stale := mustRefName(t, id.MustCheckpointID("ffffffffffff"))
			enqueueInRepoAt(t, workDir, refs[0], stale, refs[1])
			if tc.packed {
				testutil.RunGit(t, workDir, "pack-refs", "--all")
			}

			out, err := ListOutgoingCheckpoints(t.Context())
			require.NoError(t, err)

			require.Equal(t, []OutgoingCheckpoint{
				{CheckpointID: id.MustCheckpointID("000000000000"), Ref: refs[0], Commit: plumbing.NewHash(revParse(t, workDir, "HEAD~1"))},
				{CheckpointID: id.MustCheckpointID("000000000001"), Ref: refs[1], Commit: plumbing.NewHash(moved)},
			}, out.Checkpoints)
			require.Equal(t, 1, out.StaleQueueEntries)
		})
	}
}

// createCheckpointRefs points n new checkpoint refs at target in one git
// update-ref transaction. Their IDs start past the refs
// setupRepoWithCheckpointRefs creates.
func createCheckpointRefs(t *testing.T, workDir string, n int, target string) []plumbing.ReferenceName {
	t.Helper()
	refs := make([]plumbing.ReferenceName, 0, n)
	var stdin strings.Builder
	for i := range n {
		ref := mustRefName(t, id.MustCheckpointID(fmt.Sprintf("%012x", 0x1000+i)))
		fmt.Fprintf(&stdin, "create %s %s\n", ref, target)
		refs = append(refs, ref)
	}
	cmd := exec.CommandContext(t.Context(), "git", "update-ref", "--stdin")
	cmd.Dir = workDir
	cmd.Env = testutil.GitIsolatedEnv()
	cmd.Stdin = strings.NewReader(stdin.String())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "update-ref --stdin: %s", out)
	return refs
}

// listedQueueShapes are the ref storage shapes a listed queue is checked on.
// The moved ref is the one whose newer version is written after the pack.
var listedQueueShapes = []struct { //nolint:gochecknoglobals // shared test table
	name                  string
	packBefore, packAfter bool
}{
	{"loose", false, false},
	{"loose over packed", true, false},
	{"packed", true, true},
}

// setupListedQueue queues enough refs to list the namespace. The last queued
// ref moves from older to current; every other ref stays at a root commit of
// its own, off the history older and current are on.
func setupListedQueue(t *testing.T, workDir string, packBefore, packAfter bool) (queued []plumbing.ReferenceName, older, current string) {
	t.Helper()
	queued = createCheckpointRefs(t, workDir, checkpointRefListingMinQueue, rootCommit(t, workDir, "other checkpoints"))
	moved := queued[len(queued)-1]
	testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "older checkpoint version")
	older = revParse(t, workDir, "HEAD")
	testutil.RunGit(t, workDir, "update-ref", moved.String(), older)
	if packBefore {
		testutil.RunGit(t, workDir, "pack-refs", "--all")
	}
	testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "newer checkpoint version")
	current = revParse(t, workDir, "HEAD")
	testutil.RunGit(t, workDir, "update-ref", moved.String(), current)
	if packAfter {
		testutil.RunGit(t, workDir, "pack-refs", "--all")
	}
	enqueueInRepoAt(t, workDir, queued...)
	return queued, older, current
}

func TestCheckOuterPushOfHeldCommits_ListedQueue(t *testing.T) {
	for _, shape := range listedQueueShapes {
		t.Run(shape.name, func(t *testing.T) {
			workDir, _, _ := setupRepoWithCheckpointRefs(t)
			t.Chdir(workDir)
			_, older, current := setupListedQueue(t, workDir, shape.packBefore, shape.packAfter)

			err := checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(current), "test holds it")
			require.ErrorIs(t, err, ErrOuterPushCarriesHeldCheckpoints, "the current version is held")

			require.NoError(t, checkOuterPushOfHeldCommits(t.Context(), pushOfCommit(older), "test holds it"),
				"an older version is not matched")
		})
	}
}

func TestListOutgoingCheckpoints_ListedQueue(t *testing.T) {
	for _, shape := range listedQueueShapes {
		t.Run(shape.name, func(t *testing.T) {
			workDir, bareDir, _ := setupRepoWithCheckpointRefs(t)
			prepareGitRefsPrePush(t, workDir, bareDir)
			queued, _, _ := setupListedQueue(t, workDir, shape.packBefore, shape.packAfter)
			stale := mustRefName(t, id.MustCheckpointID("ffffffffffff"))
			enqueueInRepoAt(t, workDir, stale)

			out, err := ListOutgoingCheckpoints(t.Context())
			require.NoError(t, err)

			want := make([]OutgoingCheckpoint, 0, len(queued))
			for _, ref := range queued {
				cid, ok := checkpoint.ParseRef(ref)
				require.True(t, ok)
				want = append(want, OutgoingCheckpoint{CheckpointID: cid, Ref: ref, Commit: plumbing.NewHash(revParse(t, workDir, ref.String()))})
			}
			require.Equal(t, want, out.Checkpoints)
			require.Equal(t, 1, out.StaleQueueEntries)
		})
	}
}

// Refs no listing names still get a tip lookup: a case-folded shard resolves
// to the ref stored under its other spelling, and an unparsable ref stays
// outgoing with no known tip.
func TestListOutgoingCheckpoints_UnlistedRefs(t *testing.T) {
	workDir, bareDir, _ := setupRepoWithCheckpointRefs(t)
	prepareGitRefsPrePush(t, workDir, bareDir)
	tip := revParse(t, workDir, "HEAD")
	testutil.RunGit(t, workDir, "update-ref", checkpoint.CheckpointRefPrefix+"AB/0000000000ab", tip)
	folded := mustRefName(t, id.MustCheckpointID("0000000000ab"))
	garbage := mustRefName(t, id.MustCheckpointID("eeeeeeeeeee2"))
	writeRefFile(t, workDir, garbage, "not a hash\n")
	enqueueInRepoAt(t, workDir, folded, garbage)

	out, err := ListOutgoingCheckpoints(t.Context())
	require.NoError(t, err)

	require.Equal(t, []OutgoingCheckpoint{
		{CheckpointID: id.MustCheckpointID("0000000000ab"), Ref: folded, Commit: plumbing.NewHash(tip)},
		{CheckpointID: id.MustCheckpointID("eeeeeeeeeee2"), Ref: garbage},
	}, out.Checkpoints)
}

// One checkpoint queued under both spellings of its shard is one outgoing
// checkpoint: the push sends it once, so the list and the count must agree.
func TestListOutgoingCheckpoints_BothShardSpellingsQueuedListOnce(t *testing.T) {
	workDir, bareDir, _ := setupRepoWithCheckpointRefs(t)
	prepareGitRefsPrePush(t, workDir, bareDir)
	tip := revParse(t, workDir, "HEAD")
	stored, queued := foldedShardFixture(t, workDir, tip)
	testutil.RunGit(t, workDir, "pack-refs", "--all")
	enqueueInRepoAt(t, workDir, queued, stored)

	out, err := ListOutgoingCheckpoints(t.Context())
	require.NoError(t, err)

	require.Equal(t, []OutgoingCheckpoint{
		{CheckpointID: id.MustCheckpointID("0000000000ab"), Ref: queued, Commit: plumbing.NewHash(tip)},
	}, out.Checkpoints)
}

// A pre-push sends one ref per checkpoint, so a checkpoint whose two spellings
// diverged is listed once, as the ref the push sends: the one reads resolve to.
func TestListOutgoingCheckpoints_DivergedShardSpellingsListOnce(t *testing.T) {
	workDir, bareDir, _ := setupRepoWithCheckpointRefs(t)
	prepareGitRefsPrePush(t, workDir, bareDir)
	base := revParse(t, workDir, "HEAD")
	testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "one side")
	stored, queued := foldedShardFixture(t, workDir, revParse(t, workDir, "HEAD"))
	testutil.RunGit(t, workDir, "pack-refs", "--all")
	testutil.GitReset(t, workDir, base)
	testutil.RunGit(t, workDir, "commit", "--allow-empty", "-m", "other side")
	canonicalTip := revParse(t, workDir, "HEAD")
	testutil.RunGit(t, workDir, "update-ref", queued.String(), canonicalTip)
	testutil.RunGit(t, workDir, "pack-refs", "--all")
	enqueueInRepoAt(t, workDir, stored, queued)

	out, err := ListOutgoingCheckpoints(t.Context())
	require.NoError(t, err)

	require.Equal(t, []OutgoingCheckpoint{
		{CheckpointID: id.MustCheckpointID("0000000000ab"), Ref: queued, Commit: plumbing.NewHash(canonicalTip)},
	}, out.Checkpoints)
}
