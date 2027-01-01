package strategy

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/worktreedir"

	"github.com/stretchr/testify/require"
)

// trackedCaseRepo returns a repository that tracks README.md and src/App.go,
// and its worktree root.
func trackedCaseRepo(t *testing.T) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	// Close the shared root opened on dir before it is removed: Windows
	// cannot remove a directory while a handle to it is open. t.Cleanup runs
	// in reverse order, so this runs before the removal TempDir registered.
	// Forgetting only dir keeps it safe for parallel tests.
	t.Cleanup(func() { osroot.Forget(dir) })
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "README.md", "readme\n")
	testutil.WriteFile(t, dir, "src/App.go", "package src\n")
	testutil.GitAdd(t, dir, "README.md", "src/App.go")
	testutil.GitCommit(t, dir, "Add files")
	worktree, err := worktreedir.OpenAt(dir)
	require.NoError(t, err)
	return dir, worktree
}

// TestTrackedSpellings_CaseInsensitiveFilesystemWindows checks the rewrite
// where it applies, on a case-insensitive filesystem: CI's Windows job runs
// it by its name. On a case-sensitive one it checks that nothing changes.
func TestTrackedSpellings_CaseInsensitiveFilesystemWindows(t *testing.T) {
	t.Parallel()
	dir, _ := trackedCaseRepo(t)
	files := []string{"readme.md", "SRC/app.go", "README.md", "new.txt"}
	got := TrackedSpellings(context.Background(), dir, files)
	if worktreedir.NewCaseProbe(dir).IgnoresCase(".") {
		require.Equal(t, []string{"README.md", "src/App.go", "new.txt"}, got,
			"spelled as git spells them, the duplicate dropped; an untracked name is kept")
	} else {
		require.Equal(t, files, got, "readme.md and SRC/app.go are other files here")
	}
}

// ignoresCaseIn stands in for a worktree where the directory it names finds
// its entries ignoring case and the others respect case.
type ignoresCaseIn string

func (dir ignoresCaseIn) IgnoresCase(d string) bool {
	return d == string(dir)
}

func (dir ignoresCaseIn) SameEntry(file, spelling string) bool {
	return path.Dir(file) == string(dir) && path.Dir(spelling) == string(dir) && strings.EqualFold(file, spelling)
}

// TestAnyDirectoryIgnoresCase checks that each directory on a path counts,
// not only the one holding the file: SRC/App.go in a root that ignores case
// opens src/App.go even when src/ respects case, as Windows allows.
func TestAnyDirectoryIgnoresCase(t *testing.T) {
	t.Parallel()
	require.True(t, anyDirectoryIgnoresCase(ignoresCaseIn("."), []string{"SRC/App.go"}), "the root ignores case")
	require.True(t, anyDirectoryIgnoresCase(ignoresCaseIn("src"), []string{"README.md", "src/a/b.go"}), "an ancestor of b.go ignores case")
	require.False(t, anyDirectoryIgnoresCase(ignoresCaseIn("src"), []string{"README.md", "docs/a.md"}), "no directory on these paths ignores case")
	require.False(t, anyDirectoryIgnoresCase(ignoresCaseIn("."), nil))
}

// TestTrackedSpelling covers the rule itself, independent of the filesystem.
// A hard link stands in for a case-insensitive filesystem, where both
// spellings open one file, and ignoresCaseIn for a directory that finds its
// entries ignoring case (worktreedir's tests cover the probe itself).
func TestTrackedSpelling(t *testing.T) {
	t.Parallel()
	dir, worktree := trackedCaseRepo(t)
	cases := worktreedir.NewCaseProbe(dir)
	if cases.IgnoresCase(".") {
		t.Skip("needs a case-sensitive filesystem to tell the cases apart")
	}
	folding := ignoresCaseIn(".")
	tracked := []string{"README.md"}

	require.Equal(t, "README.md", trackedSpelling(worktree, cases, dir, "README.md", tracked), "already git's spelling")
	require.Equal(t, "notes.txt", trackedSpelling(worktree, cases, dir, "notes.txt", nil), "not tracked in any case")
	require.Equal(t, "readme.md", trackedSpelling(worktree, cases, dir, "readme.md", tracked), "the root respects case")

	testutil.WriteFile(t, dir, "readme.md", "another file\n")
	require.Equal(t, "readme.md", trackedSpelling(worktree, folding, dir, "readme.md", tracked), "another file")

	require.NoError(t, os.Remove(filepath.Join(dir, "readme.md")))
	require.NoError(t, os.Link(filepath.Join(dir, "README.md"), filepath.Join(dir, "readme.md")))
	require.Equal(t, "README.md", trackedSpelling(worktree, folding, dir, "readme.md", tracked),
		"opens the same file where the root ignores case")
	require.Equal(t, "readme.md", trackedSpelling(worktree, folding, dir, "readme.md", []string{"README.md", "Readme.md"}),
		"git tracks two spellings, as with a staged case-only rename: either can be committed")
	require.Equal(t, "readme.md", trackedSpelling(worktree, cases, dir, "readme.md", tracked),
		"where the root respects case, a hard link is another entry, which git tracks apart")

	// A deletion has nothing left to open, so the directory decides. The
	// root respects case: readme.md was another file.
	require.NoError(t, os.Remove(filepath.Join(dir, "readme.md")))
	require.NoError(t, os.Remove(filepath.Join(dir, "README.md")))
	require.Equal(t, "readme.md", trackedSpelling(worktree, cases, dir, "readme.md", tracked), "the root respects case")

	// Where src/ finds its entries ignoring case, src/app.go names git's
	// deleted src/App.go.
	require.NoError(t, os.Remove(filepath.Join(dir, "src", "App.go")))
	app := []string{"src/App.go"}
	require.Equal(t, "src/app.go", trackedSpelling(worktree, cases, dir, "src/app.go", app), "src/ respects case here")
	inSrc := ignoresCaseIn("src")
	require.Equal(t, "src/App.go", trackedSpelling(worktree, inSrc, dir, "src/app.go", app), "deleted under git's spelling")
	require.Equal(t, "src/app.go", trackedSpelling(worktree, inSrc, dir, "src/app.go", []string{"src/App.go", "src/APP.go"}),
		"ambiguous: git tracks two spellings")
	require.Equal(t, "Src/app.go", trackedSpelling(worktree, inSrc, dir, "Src/app.go", app), "the root respects case")
	testutil.WriteFile(t, dir, "src/App.go", "back\n")
	require.Equal(t, "src/app.go", trackedSpelling(worktree, inSrc, dir, "src/app.go", app),
		"git's spelling still opens a file, so src/app.go is another one")
}

// TestFilterTrackableFiles_KeepsGitsSpellingWindows checks the transcript
// route a commit hook takes before the first turn end: a path respelled as
// git spells it is kept in that spelling, not dropped for differing from the
// transcript's. CI's Windows job runs it by its name.
func TestFilterTrackableFiles_KeepsGitsSpellingWindows(t *testing.T) {
	t.Parallel()
	dir, _ := trackedCaseRepo(t)
	got := filterTrackableFiles(context.Background(), dir, []string{"readme.md", "notes.txt"})
	if worktreedir.NewCaseProbe(dir).IgnoresCase(".") {
		require.Equal(t, []string{"README.md", "notes.txt"}, got)
	} else {
		require.Equal(t, []string{"readme.md", "notes.txt"}, got, "readme.md is another file here")
	}
}

// TestFilterTrackableFiles_SpellsAsTheCommitIndexWindows covers a commit git
// prepares in a temporary index: README.md is staged as renamed to
// readme.md, and a path-limited commit of README.md keeps README.md in the
// index the hook sees. git tracks both spellings, so the transcript's
// README.md keeps its spelling, the one the commit's staged paths have. CI's
// Windows job runs it by its name.
func TestFilterTrackableFiles_KeepsTheSpellingDuringAStagedCaseRenameWindows(t *testing.T) {
	// Not parallel: t.Chdir and t.Setenv.
	dir, _ := trackedCaseRepo(t)
	// The worktree root git reports can be another spelling of dir (a short
	// TEMP path on Windows), which opens a second shared root on it.
	t.Cleanup(osroot.ResetShared)
	index, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	require.NoError(t, err)
	commitIndex := filepath.Join(t.TempDir(), "next-index.lock")
	require.NoError(t, os.WriteFile(commitIndex, index, 0o644))
	testutil.RunGit(t, dir, "mv", "-f", "README.md", "readme.md")
	t.Chdir(dir)
	ctx := context.Background()
	root, err := paths.WorktreeRoot(ctx)
	require.NoError(t, err)
	t.Setenv("GIT_INDEX_FILE", commitIndex)

	require.Equal(t, []string{"README.md"}, filterTrackableFiles(ctx, root, []string{"README.md"}))
}

// copyIndex returns a copy of dir's index as it is now, to stand in for the
// index a commit hook names in GIT_INDEX_FILE.
func copyIndex(t *testing.T, dir string) string {
	t.Helper()
	index, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	require.NoError(t, err)
	copied := filepath.Join(t.TempDir(), "index")
	require.NoError(t, os.WriteFile(copied, index, 0o644))
	return copied
}

// TestFilterTrackableFiles_ReadsTheCommitsIndexWindows: a commit prepared in
// the user's own GIT_INDEX_FILE, which stages readme.md in place of
// README.md, while the worktree's index still tracks README.md. The commit
// spells it readme.md, as the transcript does, so the commit hook keeps that
// spelling. CI's Windows job runs it by its name.
func TestFilterTrackableFiles_ReadsTheCommitsIndexWindows(t *testing.T) {
	// Not parallel: t.Chdir and t.Setenv.
	dir, _ := trackedCaseRepo(t)
	t.Cleanup(osroot.ResetShared)
	blob := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "HEAD:README.md"))
	testutil.RunGit(t, dir, "rm", "-q", "--cached", "README.md")
	testutil.RunGit(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",readme.md")
	commitIndex := copyIndex(t, dir)
	testutil.RunGit(t, dir, "reset", "-q")
	t.Chdir(dir)
	ctx := context.Background()
	root, err := paths.WorktreeRoot(ctx)
	require.NoError(t, err)
	t.Setenv("GIT_INDEX_FILE", commitIndex)

	require.Equal(t, []string{"readme.md"}, filterTrackableFiles(ctx, root, []string{"readme.md"}))
}

// TestFilterTrackableFiles_RespellsAPathLimitedCommitsFileWindows: after git
// rm --cached README.md, the file stays on disk and the worktree's index no
// longer tracks it, but git commit -- README.md stages it again in the index
// the hook sees. The commit spells it README.md, so the commit hook spells the
// transcript's readme.md so. CI's Windows job runs it by its name.
func TestFilterTrackableFiles_RespellsAPathLimitedCommitsFileWindows(t *testing.T) {
	// Not parallel: t.Chdir and t.Setenv.
	dir, _ := trackedCaseRepo(t)
	t.Cleanup(osroot.ResetShared)
	commitIndex := copyIndex(t, dir)
	testutil.RunGit(t, dir, "rm", "-q", "--cached", "README.md")
	ignoresCase := worktreedir.NewCaseProbe(dir).IgnoresCase(".")
	t.Chdir(dir)
	ctx := context.Background()
	root, err := paths.WorktreeRoot(ctx)
	require.NoError(t, err)
	t.Setenv("GIT_INDEX_FILE", commitIndex)

	got := filterTrackableFiles(ctx, root, []string{"readme.md"})
	if ignoresCase {
		require.Equal(t, []string{"README.md"}, got, "spelled as the commit's index spells it")
	} else {
		require.Equal(t, []string{"readme.md"}, got, "readme.md is another file here")
	}
}

// TestCommitIndexFor: a hook's GIT_INDEX_FILE is read only for the hook's
// own worktree, not for a session whose home is another one.
func TestCommitIndexFor(t *testing.T) {
	// Not parallel: t.Chdir and t.Setenv.
	dir, _ := trackedCaseRepo(t)
	other, _ := trackedCaseRepo(t)
	t.Cleanup(osroot.ResetShared)
	t.Chdir(dir)
	ctx := context.Background()
	t.Setenv("GIT_INDEX_FILE", "")
	require.Equal(t, gitrepo.OwnIndex, commitIndexFor(ctx, dir), "no hook names an index")
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "index.lock"))
	require.Equal(t, gitrepo.HookIndex, commitIndexFor(ctx, dir), "the hook's worktree")
	require.Equal(t, gitrepo.OwnIndex, commitIndexFor(ctx, other), "another worktree")
}

// TestTrackedSpelling_RefusesSymlinkedDirectories: os.Root follows a symlink
// among a path's directories, so through a symlinked src/ the agent's
// SRC/App.go and git's src/App.go would open one file. git does not commit
// through a symlinked directory, so neither is rewritten, a deletion included.
func TestTrackedSpelling_RefusesSymlinkedDirectories(t *testing.T) {
	t.Parallel()
	dir, worktree := trackedCaseRepo(t)
	if worktreedir.NewCaseProbe(dir).IgnoresCase(".") {
		t.Skip("needs a case-sensitive filesystem for SRC and src to be two links")
	}
	require.NoError(t, os.Rename(filepath.Join(dir, "src"), filepath.Join(dir, "real")))
	for _, link := range []string{"src", "SRC"} {
		if err := os.Symlink("real", filepath.Join(dir, link)); err != nil {
			t.Skipf("cannot create symlinks here: %v", err)
		}
	}
	var folding foldsCase
	require.Equal(t, "SRC/App.go", trackedSpelling(worktree, folding, dir, "SRC/App.go", []string{"src/App.go"}),
		"both spellings pass through a symlinked directory")
	require.Equal(t, "SRC/Gone.go", trackedSpelling(worktree, folding, dir, "SRC/Gone.go", []string{"src/Gone.go"}),
		"a deletion beneath a symlinked directory")
}

// foldsCase stands in for a worktree where every directory finds its entries
// ignoring case.
type foldsCase struct{}

func (foldsCase) IgnoresCase(string) bool { return true }

func (foldsCase) SameEntry(file, spelling string) bool { return strings.EqualFold(file, spelling) }

// TestFilterTrackableChanges_KeepsACaseRenamesDeletionWindows covers a
// staged case-only rename of README.md to readme.md. git status reports
// README.md deleted, and on a case-insensitive filesystem README.md still
// opens readme.md. The deletion is of HEAD's README.md, the spelling under
// which a session recorded editing it, so it keeps that spelling. CI's
// Windows job runs it by its name.
func TestFilterTrackableChanges_KeepsACaseRenamesDeletionWindows(t *testing.T) {
	t.Parallel()
	dir, _ := trackedCaseRepo(t)
	testutil.RunGit(t, dir, "mv", "-f", "README.md", "readme.md")
	modified, added, deleted := FilterTrackableChanges(context.Background(), dir, nil, []string{"readme.md"}, []string{"README.md"})
	require.Empty(t, modified)
	require.Equal(t, []string{"readme.md"}, added)
	require.Equal(t, []string{"README.md"}, deleted)
}

// TestTrackedSpellings_KeepsTheAgentsSpellingDuringAStagedCaseRenameWindows:
// with a case-only rename of README.md to readme.md staged, the next commit
// can carry either spelling, so neither is rewritten to the other. CI's
// Windows job runs it by its name.
func TestTrackedSpellings_KeepsTheAgentsSpellingDuringAStagedCaseRenameWindows(t *testing.T) {
	t.Parallel()
	dir, _ := trackedCaseRepo(t)
	testutil.RunGit(t, dir, "mv", "-f", "README.md", "readme.md")
	files := []string{"README.md", "Readme.md", "SRC/app.go"}
	got := TrackedSpellings(context.Background(), dir, files)
	if worktreedir.NewCaseProbe(dir).IgnoresCase(".") {
		require.Equal(t, []string{"README.md", "Readme.md", "src/App.go"}, got,
			"the renamed file keeps the agent's spellings; src/App.go has one spelling")
	} else {
		require.Equal(t, files, got)
	}
}

// TestTrackedSpellings_RespellsAStagedDeletionWindows: git rm removed
// README.md from the index and the worktree, and HEAD still spells it so. A
// session that reports deleting readme.md names that file where the
// filesystem ignores case. CI's Windows job runs it by its name.
func TestTrackedSpellings_RespellsAStagedDeletionWindows(t *testing.T) {
	t.Parallel()
	dir, _ := trackedCaseRepo(t)
	testutil.RunGit(t, dir, "rm", "-q", "README.md")
	got := TrackedSpellings(context.Background(), dir, []string{"readme.md"})
	if worktreedir.NewCaseProbe(dir).IgnoresCase(".") {
		require.Equal(t, []string{"README.md"}, got, "spelled as HEAD spells the deleted file")
	} else {
		require.Equal(t, []string{"readme.md"}, got, "readme.md was another file here")
	}
}

// A file written in another case after its deletion was staged is a new,
// untracked file, not the one HEAD tracks: git rm README.md, then readme.md.
// It keeps the agent's spelling, or committing the deletion would take the
// new file out of the session.
func TestTrackedSpellings_KeepsAFileWrittenAfterAStagedDeletionWindows(t *testing.T) {
	t.Parallel()
	dir, _ := trackedCaseRepo(t)
	testutil.RunGit(t, dir, "rm", "-q", "README.md")
	testutil.WriteFile(t, dir, "readme.md", "a new file\n")
	got := TrackedSpellings(context.Background(), dir, []string{"readme.md"})
	require.Equal(t, []string{"readme.md"}, got, "the index no longer tracks README.md")
}

// On a case-sensitive filesystem FilterTrackableChanges keeps both
// spellings: they are two files.
func TestFilterTrackableChanges_KeepsSpellingsOnCaseSensitiveFilesystem(t *testing.T) {
	t.Parallel()
	dir, _ := trackedCaseRepo(t)
	if worktreedir.NewCaseProbe(dir).IgnoresCase(".") {
		t.Skip("TestTrackedSpellings_CaseInsensitiveFilesystemWindows covers a case-insensitive filesystem")
	}
	testutil.WriteFile(t, dir, "readme.md", "another file\n")
	modified, added, deleted := FilterTrackableChanges(context.Background(), dir, []string{"README.md"}, []string{"readme.md"}, nil)
	require.Equal(t, []string{"README.md"}, modified)
	require.Equal(t, []string{"readme.md"}, added, "a separate file on a case-sensitive filesystem")
	require.Empty(t, deleted)
}
