package strategy

import (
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
	return wholeCommitCreditFiles(withGitDir(t.Context()), dir, commit, committed)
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
