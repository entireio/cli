package strategy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/require"
)

// wholeCommitCreditFixture is a repo with a base commit and a side branch, CWD
// inside it, for commits made through git so HEAD's reflog records them.
func wholeCommitCreditFixture(t *testing.T) string {
	t.Helper()
	testutil.IsolateGitConfigEnv(t)
	dir := resolvedTempDir(t)
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "base.txt", "base\n")
	testutil.RunGit(t, dir, "add", "base.txt")
	testutil.RunGit(t, dir, "commit", "-q", "-m", "base")
	t.Chdir(dir)
	return dir
}

// wholeCommitCreditAtHead runs wholeCommitCreditFiles for HEAD as post-commit
// would, with the files the commit changed against its parent.
func wholeCommitCreditAtHead(t *testing.T, dir string) map[string]struct{} {
	t.Helper()
	repo, err := OpenRepository(t.Context())
	require.NoError(t, err)
	defer repo.Close()
	commit, err := repo.CommitObject(plumbing.NewHash(testutil.GetHeadHash(t, dir)))
	require.NoError(t, err)
	committed := filesChangedInCommit(t.Context(), dir, commit, nil, nil)
	return wholeCommitCreditFiles(withGitDir(t.Context()), dir, commit, committed, func() []string { return nil })
}

func commitFile(t *testing.T, dir, name string) {
	t.Helper()
	testutil.WriteFile(t, dir, name, name+"\n")
	testutil.RunGit(t, dir, "add", name)
	testutil.RunGit(t, dir, "commit", "-q", "-m", name)
}

// Not parallel: changes CWD.
func TestWholeCommitCreditFiles_AmendAndOrdinaryCommit(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	testutil.WriteFile(t, dir, "b.txt", "b\n")
	commitFile(t, dir, "a.txt")
	testutil.RunGit(t, dir, "add", "b.txt")
	testutil.RunGit(t, dir, "commit", "-q", "--amend", "--no-edit")
	require.Equal(t, map[string]struct{}{"b.txt": {}}, wholeCommitCreditAtHead(t, dir),
		"an amend credits only what it changed in the amended commit")

	commitFile(t, dir, "c.txt")
	require.Equal(t, map[string]struct{}{"c.txt": {}}, wholeCommitCreditAtHead(t, dir))
}

// Not parallel: changes CWD.
func TestWholeCommitCreditFiles_AmendKeepsPriorCheckpointFiles(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	commitFile(t, dir, "a.txt")
	testutil.WriteFile(t, dir, "b.txt", "b\n")
	testutil.RunGit(t, dir, "add", "b.txt")
	testutil.RunGit(t, dir, "commit", "-q", "--amend", "--no-edit")

	repo, err := OpenRepository(t.Context())
	require.NoError(t, err)
	defer repo.Close()
	commit, err := repo.CommitObject(plumbing.NewHash(testutil.GetHeadHash(t, dir)))
	require.NoError(t, err)
	committed := filesChangedInCommit(t.Context(), dir, commit, nil, nil)
	got := wholeCommitCreditFiles(withGitDir(t.Context()), dir, commit, committed, func() []string {
		return []string{"a.txt", "gone.txt"}
	})
	require.Equal(t, map[string]struct{}{"a.txt": {}, "b.txt": {}}, got,
		"the checkpoint's earlier files still in the commit stay credited")
}

// Not parallel: changes CWD.
func TestWholeCommitCreditFiles_CherryPickAndRevertEarnNothing(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	testutil.RunGit(t, dir, "checkout", "-q", "-b", "side")
	commitFile(t, dir, "picked.txt")
	testutil.RunGit(t, dir, "checkout", "-q", "-")
	testutil.RunGit(t, dir, "cherry-pick", "side")
	require.Nil(t, wholeCommitCreditAtHead(t, dir), "a cherry-pick carries another commit's work")

	testutil.RunGit(t, dir, "revert", "--no-edit", "HEAD")
	require.Nil(t, wholeCommitCreditAtHead(t, dir), "a revert undoes another commit's work")
}

// Not parallel: changes CWD.
func TestWholeCommitCreditFiles_SoftResetSquashEarnsNothing(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	commitFile(t, dir, "human.txt")
	commitFile(t, dir, "agent.txt")
	testutil.RunGit(t, dir, "reset", "-q", "--soft", "HEAD~2")
	testutil.RunGit(t, dir, "commit", "-q", "-m", "squash")
	require.Nil(t, wholeCommitCreditAtHead(t, dir), "a soft-reset squash carries the replaced commits' work")

	commitFile(t, dir, "human2.txt")
	testutil.RunGit(t, dir, "reset", "-q", "--soft", "HEAD~1")
	testutil.RunGit(t, dir, "commit", "-q", "--amend", "--no-edit")
	require.Nil(t, wholeCommitCreditAtHead(t, dir), "an amend folding a soft reset carries the dropped commit's work")

	testutil.WriteFile(t, dir, "unstaged.txt", "u\n")
	testutil.RunGit(t, dir, "add", "unstaged.txt")
	testutil.RunGit(t, dir, "reset", "-q")
	commitFile(t, dir, "after.txt")
	require.Equal(t, map[string]struct{}{"after.txt": {}}, wholeCommitCreditAtHead(t, dir),
		"a reset that did not move HEAD is not a squash")
}

// A cherry-pick that stopped on a conflict and was finished with a plain
// `git commit` is logged as "commit (cherry-pick)"; git has removed
// CHERRY_PICK_HEAD by post-commit, so the reflog is the only sign.
//
// Not parallel: changes CWD.
func TestWholeCommitCreditFiles_ConflictedCherryPickEarnsNothing(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	testutil.RunGit(t, dir, "checkout", "-q", "-b", "side")
	testutil.WriteFile(t, dir, "base.txt", "side\n")
	testutil.RunGit(t, dir, "commit", "-q", "-am", "side")
	testutil.RunGit(t, dir, "checkout", "-q", "-")
	testutil.WriteFile(t, dir, "base.txt", "main\n")
	testutil.RunGit(t, dir, "commit", "-q", "-am", "main")
	cmd := exec.CommandContext(t.Context(), "git", "cherry-pick", "side")
	cmd.Dir = dir
	require.Error(t, cmd.Run(), "the pick must stop on a conflict")
	testutil.WriteFile(t, dir, "base.txt", "resolved\n")
	testutil.RunGit(t, dir, "add", "base.txt")
	testutil.RunGit(t, dir, "commit", "-q", "--no-edit")
	require.Nil(t, wholeCommitCreditAtHead(t, dir), "a hand-finished cherry-pick carries another commit's work")
}

// An abandoned `git merge --squash` can leave SQUASH_MSG behind; a later commit
// of unrelated files is not a squash.
//
// Not parallel: changes CWD.
func TestInheritedMarker_IgnoresAStaleSquashMessage(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	ctx := withGitDir(t.Context())
	testutil.RunGit(t, dir, "checkout", "-q", "-b", "side")
	commitFile(t, dir, "squashed.txt")
	testutil.RunGit(t, dir, "checkout", "-q", "-")
	testutil.RunGit(t, dir, "merge", "-q", "--squash", "side")
	squashMsgPath := filepath.Join(dir, ".git", "SQUASH_MSG")
	squashMsg, err := os.ReadFile(squashMsgPath)
	require.NoError(t, err)
	testutil.RunGit(t, dir, "commit", "-q", "-m", "squash")
	// Left behind as an abandoned squash would leave it.
	require.NoError(t, os.WriteFile(squashMsgPath, squashMsg, 0o600))
	parent := testutil.GetHeadHash(t, dir)
	testutil.WriteFile(t, dir, "unrelated.txt", "x\n")
	testutil.RunGit(t, dir, "add", "unrelated.txt")
	recordInheritedTrailers(ctx, nil)
	_, _, squash := takeInheritedMarker(ctx, parent)
	require.False(t, squash, "a stale SQUASH_MSG does not make an unrelated commit a squash")
}

// A SQUASH_MSG naming commits this clone cannot resolve cannot be checked
// against the staged paths, so the commit counts as a squash: withholding
// credit is the safe side.
//
// Not parallel: changes CWD.
func TestInheritedMarker_UncheckableSquashCountsAsSquash(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	ctx := withGitDir(t.Context())
	parent := testutil.GetHeadHash(t, dir)
	squashMsg := "Squashed commit of the following:\n\ncommit " + strings.Repeat("ab", 20) + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "SQUASH_MSG"), []byte(squashMsg), 0o600))
	testutil.WriteFile(t, dir, "staged.txt", "x\n")
	testutil.RunGit(t, dir, "add", "staged.txt")
	recordInheritedTrailers(ctx, nil)
	_, _, squash := takeInheritedMarker(ctx, parent)
	require.True(t, squash, "a squash that cannot be checked withholds credit")
}

// git removes SQUASH_MSG before post-commit runs, so prepare-commit-msg
// records the squash for post-commit's linkedTrailersOf.
//
// Not parallel: changes CWD.
func TestInheritedMarker_RecordsASquash(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	parent := testutil.GetHeadHash(t, dir)
	ctx := withGitDir(t.Context())

	recordInheritedTrailers(ctx, nil)
	_, _, squash := takeInheritedMarker(ctx, parent)
	require.False(t, squash)

	testutil.RunGit(t, dir, "checkout", "-q", "-b", "side")
	commitFile(t, dir, "squashed.txt")
	testutil.RunGit(t, dir, "checkout", "-q", "-")
	testutil.RunGit(t, dir, "merge", "-q", "--squash", "side")
	recordInheritedTrailers(ctx, nil)
	inherited, _, squash := takeInheritedMarker(ctx, parent)
	require.True(t, squash, "a squash with no inherited trailers is still recorded")
	require.Empty(t, inherited)
}

func TestCommitProvenance_CreditWithheldKeepsLinkWithoutCredit(t *testing.T) {
	t.Parallel()
	p := commitProvenance{agentMade: map[string]bool{"s": true}, foreign: map[string]bool{"f": true}, creditWithheld: true}
	require.Equal(t, originAgentShared, p.origin("s"), "a squash or inherited trailers withhold whole-commit credit")
	require.Equal(t, originForeign, p.origin("f"))
}

// A reset is found past earlier commits and past entries that leave HEAD in
// place, and only a commit that re-commits a path it dropped loses credit.
//
// Not parallel: changes CWD.
func TestWholeCommitCreditFiles_ResetFlows(t *testing.T) {
	t.Run("reset HEAD~2 then two commits", func(t *testing.T) {
		dir := wholeCommitCreditFixture(t)
		commitFile(t, dir, "human.txt")
		commitFile(t, dir, "dropped.txt")
		testutil.RunGit(t, dir, "reset", "-q", "HEAD~2")
		commitFile(t, dir, "fresh.txt")
		require.Equal(t, map[string]struct{}{"fresh.txt": {}}, wholeCommitCreditAtHead(t, dir),
			"a commit of none of the dropped paths keeps credit")
		testutil.RunGit(t, dir, "add", "dropped.txt")
		testutil.RunGit(t, dir, "commit", "-q", "-m", "redo")
		require.Nil(t, wholeCommitCreditAtHead(t, dir), "a later commit of a dropped path earns nothing")
	})
	t.Run("soft reset then stash round trip", func(t *testing.T) {
		dir := wholeCommitCreditFixture(t)
		commitFile(t, dir, "human.txt")
		testutil.RunGit(t, dir, "reset", "-q", "--soft", "HEAD~1")
		testutil.RunGit(t, dir, "stash", "-q")
		testutil.RunGit(t, dir, "stash", "pop", "-q")
		testutil.RunGit(t, dir, "add", "human.txt")
		testutil.RunGit(t, dir, "commit", "-q", "-m", "squash")
		require.Nil(t, wholeCommitCreditAtHead(t, dir))
	})
	t.Run("soft reset then new branch", func(t *testing.T) {
		dir := wholeCommitCreditFixture(t)
		commitFile(t, dir, "human.txt")
		testutil.RunGit(t, dir, "reset", "-q", "--soft", "HEAD~1")
		testutil.RunGit(t, dir, "checkout", "-q", "-b", "x")
		testutil.RunGit(t, dir, "commit", "-q", "-m", "squash")
		require.Nil(t, wholeCommitCreditAtHead(t, dir))
	})
	t.Run("hard reset then a new file", func(t *testing.T) {
		dir := wholeCommitCreditFixture(t)
		commitFile(t, dir, "human.txt")
		testutil.RunGit(t, dir, "reset", "-q", "--hard", "HEAD~1")
		commitFile(t, dir, "new.txt")
		require.Equal(t, map[string]struct{}{"new.txt": {}}, wholeCommitCreditAtHead(t, dir))
	})
}

// Not parallel: changes CWD.
func TestWholeCommitCreditFiles_UnrecordedOrUnknownActionEarnsNothing(t *testing.T) {
	dir := wholeCommitCreditFixture(t)
	testutil.WriteFile(t, dir, "tool.txt", "t\n")
	testutil.RunGit(t, dir, "add", "tool.txt")
	cmd := exec.CommandContext(t.Context(), "git", "commit", "-q", "-m", "tool")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_REFLOG_ACTION=commit-custom-tool")
	require.NoError(t, cmd.Run())
	require.Nil(t, wholeCommitCreditAtHead(t, dir), "an unknown reflog action is not a commit")

	require.NoError(t, os.RemoveAll(filepath.Join(dir, ".git", "logs")))
	testutil.RunGit(t, dir, "config", "core.logAllRefUpdates", "false")
	commitFile(t, dir, "nolog.txt")
	require.Nil(t, wholeCommitCreditAtHead(t, dir), "a commit HEAD's reflog does not record earns nothing")
}
