package cli

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// newDirtyTrackedRepo returns a repository with a.txt, b.txt and c.txt
// committed, then a.txt modified, b.txt deleted and u.txt untracked, and
// changes into it.
func newDirtyTrackedRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	releaseSharedRoots(t)
	t.Chdir(dir)
	testutil.InitRepo(t, dir)
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		testutil.WriteFile(t, dir, f, f+"\n")
	}
	testutil.GitAdd(t, dir, "a.txt", "b.txt", "c.txt")
	testutil.GitCommit(t, dir, "Add files")
	testutil.WriteFile(t, dir, "a.txt", "a, edited\n")
	require.NoError(t, os.Remove(filepath.Join(dir, "b.txt")))
	testutil.WriteFile(t, dir, "u.txt", "untracked\n")
	return dir
}

func TestStatusFilesForState_ListsDirtyTrackedFiles(t *testing.T) {
	// Not parallel: newDirtyTrackedRepo uses t.Chdir.
	newDirtyTrackedRepo(t)

	untracked, dirty, err := statusFilesForState(context.Background())
	require.NoError(t, err)
	slices.Sort(dirty)
	require.Equal(t, []string{"u.txt"}, untracked)
	require.Equal(t, []string{"a.txt", "b.txt"}, dirty)
}

// TestStatusClaim_LeavesOutUnchangedDirtyFiles pins direction 1 of #3011: a
// tracked file already dirty at prompt start is claimed only once its stat
// changes.
func TestStatusClaim_LeavesOutUnchangedDirtyFiles(t *testing.T) {
	// Not parallel: newDirtyTrackedRepo uses t.Chdir.
	dir := newDirtyTrackedRepo(t)
	ctx := context.Background()
	claim := statusClaim{repoRoot: dir, dirtyTracked: statDirtyTrackedFiles(ctx, []string{"a.txt", "b.txt"})}
	require.Equal(t, UntrackedFileStat{}, claim.dirtyTracked["b.txt"], "a deleted file gets the zero stat")

	modified, created, deleted := claim.narrow(ctx, []string{"a.txt"}, []string{"u.txt"}, []string{"b.txt"})
	require.Empty(t, modified, "a.txt was dirty before and is unchanged")
	require.Empty(t, deleted, "b.txt was deleted before and is still deleted")
	require.Equal(t, []string{"u.txt"}, created, "new files are not judged by the tracked baseline")

	testutil.WriteFile(t, dir, "a.txt", "a, edited again\n")
	testutil.WriteFile(t, dir, "b.txt", "b, restored with other content\n")
	testutil.WriteFile(t, dir, "c.txt", "c, newly dirty\n")
	modified, _, _ = claim.narrow(ctx, []string{"a.txt", "b.txt", "c.txt"}, nil, nil)
	require.Equal(t, []string{"a.txt", "b.txt", "c.txt"}, modified)
}

// TestStatusClaim_NoBaselineNarrowsNothing pins the fallback for state
// written before the baseline existed, or with no state at all: every file git
// status lists is kept, as before.
func TestStatusClaim_NoBaselineNarrowsNothing(t *testing.T) {
	t.Parallel()
	var noState *PrePromptState
	oldState := &PrePromptState{Timestamp: "not a time"}
	for _, claim := range []statusClaim{noState.statusClaim("", "s", nil, agentPaths{}), oldState.statusClaim("", "s", nil, agentPaths{})} {
		modified, created, deleted := claim.narrow(context.Background(), []string{"a.txt"}, []string{"n.txt"}, []string{"d.txt"})
		require.Equal(t, []string{"a.txt"}, modified)
		require.Equal(t, []string{"n.txt"}, created)
		require.Equal(t, []string{"d.txt"}, deleted)
	}
}

// releaseSharedRoots closes every shared root before the test's temporary
// directories are removed, as Windows cannot remove a directory while a
// handle to it is open. t.Cleanup runs in reverse order, so call it after
// t.TempDir. It closes them all, not only the test's directory, because git
// can report the worktree under a longer spelling than t.TempDir's (a short
// TEMP path such as C:\Users\RUNNER~1), which opens a second root on it. That
// is only safe in a test that is not parallel.
func releaseSharedRoots(t *testing.T) {
	t.Helper()
	t.Cleanup(osroot.ResetShared)
}

// forgetSharedRoot closes the shared root opened on dir, a t.TempDir, before
// the directory is removed, for a parallel test that names the worktree only
// by dir.
func forgetSharedRoot(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() { osroot.Forget(dir) })
}

// caseInsensitiveDir reports whether dir's filesystem ignores case, the
// macOS and Windows default.
func caseInsensitiveDir(t *testing.T, dir string) bool {
	t.Helper()
	testutil.WriteFile(t, dir, "CaseProbe", "probe\n")
	defer func() { require.NoError(t, os.Remove(filepath.Join(dir, "CaseProbe"))) }()
	probe, err := os.Lstat(filepath.Join(dir, "CaseProbe"))
	require.NoError(t, err)
	folded, err := os.Lstat(filepath.Join(dir, "caseprobe"))
	return err == nil && os.SameFile(probe, folded)
}

// testNamedFiles is what narrow keeps during an overlap: the files the
// transcript names (namedThroughFilesystem).
type testNamedFiles map[string]struct{}

// newNamedFiles runs namedThroughFilesystem on dir, the worktree, for an
// agent that ran in dir and named transcript. A listed file absent from dir
// is a deletion, as git status would list it.
func newNamedFiles(dir string, transcript []string, lists ...[]string) testNamedFiles {
	var present, gone []string
	for _, files := range lists {
		for _, file := range files {
			if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(file))); err == nil {
				present = append(present, file)
			} else {
				gone = append(gone, file)
			}
		}
	}
	return namedFilesIn(dir, dir, transcript, present, gone)
}

// namedFilesIn runs namedThroughFilesystem on dir for an agent that ran in
// cwd. When it cannot tell, every listed file counts as named, as narrow
// then claims them all.
func namedFilesIn(dir, cwd string, transcript, present, gone []string) testNamedFiles {
	c := statusClaim{repoRoot: dir, agent: agentPaths{paths: transcript, cwd: cwd}}
	exact := make(map[string]struct{})
	for _, file := range normalizeToolUsePaths(transcript, cwd, dir) {
		exact[file] = struct{}{}
	}
	named, ok := c.namedThroughFilesystem(exact, present, nil, gone)
	if !ok {
		for _, file := range slices.Concat(present, gone) {
			named[file] = struct{}{}
		}
	}
	return named
}

func (n testNamedFiles) only(all []string) []string {
	return onlyNamed(all, n)
}

// TestNamedFiles_OtherCaseIsTheSameFileWindows pins the case rule for
// transcript names (#3011) where it matters, on a case-insensitive filesystem:
// a name in another case than git's opens the same file, so it counts as
// naming it. CI's Windows job runs it by its name. On a case-sensitive
// filesystem it checks that a name in another case that opens no file names
// nothing.
func TestNamedFiles_OtherCaseIsTheSameFileWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "README.md", "readme\n")
	testutil.WriteFile(t, dir, "src/App.go", "package src\n")
	modified := []string{"README.md", "src/App.go"}
	named := newNamedFiles(dir, []string{"readme.md", "SRC/app.go"}, modified)
	if caseInsensitiveDir(t, dir) {
		require.Equal(t, modified, named.only(modified), "kept in git's spelling")
	} else {
		require.Empty(t, named.only(modified), "readme.md and SRC/app.go are other files, absent here")
	}
}

// TestNamedFiles_DeletionNamedByAMissingFileWindows: a deleted file opens
// nothing, so no spelling of it can be matched on the filesystem. A listed
// deletion counts as named when some name the transcript gives, matching no
// listed file, opens nothing either: a deletion named in another case or
// Unicode form, or through a symlink to its directory, is kept. It
// over-claims the other deletions git status lists then, as main does. CI's
// Windows job runs it by its name.
func TestNamedFiles_DeletionNamedByAMissingFileWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "docs/Other.md", "keeps docs/\n")

	deleted := []string{"README.md", "docs/Guide.md", "café.txt"}
	require.Equal(t, deleted, newNamedFiles(dir, []string{"readme.md"}, deleted).only(deleted))
	require.Equal(t, deleted, newNamedFiles(dir, []string{"café.txt"}, deleted).only(deleted))

	// Every unmatched name opens a file: no deletion is named.
	testutil.WriteFile(t, dir, "notes.txt", "edited\n")
	require.Empty(t, newNamedFiles(dir, []string{"notes.txt"}, deleted).only(deleted))
	require.Empty(t, newNamedFiles(dir, nil, deleted).only(deleted))
}

// TestNamedFiles_OtherCaseIsAnotherFile pins the case-sensitive side: two
// files that differ only in case are two files, whether git status lists both
// or only the one the transcript does not name (the session restored its own).
// Only a spelling that opens the same file matches.
func TestNamedFiles_OtherCaseIsAnotherFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	if caseInsensitiveDir(t, dir) {
		t.Skip("needs a case-sensitive filesystem")
	}
	testutil.WriteFile(t, dir, "README.md", "edited by another session\n")
	testutil.WriteFile(t, dir, "readme.md", "restored\n")

	both := []string{"README.md", "readme.md"}
	require.Equal(t, []string{"readme.md"}, newNamedFiles(dir, []string{"readme.md"}, both).only(both))
	other := []string{"README.md"}
	require.Empty(t, newNamedFiles(dir, []string{"readme.md"}, other).only(other))
	require.Empty(t, newNamedFiles(dir, nil, both).only(both))

	// A spelling that opens the same file does count. A hard link stands in
	// for a case-insensitive filesystem, where both spellings open one file.
	require.NoError(t, os.Remove(filepath.Join(dir, "readme.md")))
	require.NoError(t, os.Link(filepath.Join(dir, "README.md"), filepath.Join(dir, "readme.md")))
	require.Equal(t, other, newNamedFiles(dir, []string{"readme.md"}, other).only(other))
}

// TestNamedFiles_UnicodeCaseFold covers a name in another case outside
// ASCII, ς for Σ. Where the filesystem does not fold the pair, a hard link
// stands in for one file under both names.
func TestNamedFiles_UnicodeCaseFold(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "Σ.txt", "sigma\n")
	if _, err := os.Lstat(filepath.Join(dir, "ς.txt")); err != nil {
		require.NoError(t, os.Link(filepath.Join(dir, "Σ.txt"), filepath.Join(dir, "ς.txt")))
	}
	listed := []string{"Σ.txt"}
	require.Equal(t, listed, newNamedFiles(dir, []string{"ς.txt"}, listed).only(listed))
}

// TestNamedFiles_ThroughDirectoryLink covers a transcript that names a file
// through a symlink to a directory in the worktree, alias -> real: git status
// lists the file under real/, which the transcript never spells. A link
// written as an absolute path matches too, as does one to the worktree root
// itself, and one to another directory names nothing there.
func TestNamedFiles_ThroughDirectoryLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "real/data.txt", "edited through alias\n")
	testutil.WriteFile(t, dir, "other/data.txt", "untouched\n")
	if err := os.Symlink("real", filepath.Join(dir, "alias")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "absolute")))
	require.NoError(t, os.Symlink("other", filepath.Join(dir, "elsewhere")))
	require.NoError(t, os.Symlink(".", filepath.Join(dir, "top")))
	testutil.WriteFile(t, dir, "notes.txt", "edited through top\n")

	modified := []string{"real/data.txt"}
	deleted := []string{"real/gone.txt"}
	named := newNamedFiles(dir, []string{"alias/data.txt", "alias/gone.txt"}, modified, deleted)
	require.Equal(t, modified, named.only(modified))
	require.Equal(t, deleted, named.only(deleted), "a deletion through the link")
	require.Equal(t, modified, newNamedFiles(dir, []string{"absolute/data.txt"}, modified).only(modified), "the root refuses an absolute link, so nothing is dropped")
	require.Empty(t, newNamedFiles(dir, []string{"elsewhere/data.txt"}, modified).only(modified))
	atRoot := []string{"notes.txt"}
	require.Equal(t, atRoot, newNamedFiles(dir, []string{"top/notes.txt"}, atRoot).only(atRoot), "a link to the root")
}

// TestNamedFiles_ThroughFileLink covers a transcript that names a symlink to
// a file, AGENTS.md -> CLAUDE.md: git status lists the file the write
// changed, CLAUDE.md, and the link itself not at all. A link to a file git
// status does not list names nothing there.
func TestNamedFiles_ThroughFileLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "CLAUDE.md", "edited through AGENTS.md\n")
	testutil.WriteFile(t, dir, "docs/other.md", "untouched\n")
	if err := os.Symlink("CLAUDE.md", filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join("..", "CLAUDE.md"), filepath.Join(dir, "docs", "CLAUDE.md")))
	require.NoError(t, os.Symlink("other.md", filepath.Join(dir, "docs", "link.md")))

	modified := []string{"CLAUDE.md"}
	require.Equal(t, modified, newNamedFiles(dir, []string{"AGENTS.md"}, modified).only(modified))
	require.Equal(t, modified, newNamedFiles(dir, []string{"docs/CLAUDE.md"}, modified).only(modified), "a link in another directory")
	require.Empty(t, newNamedFiles(dir, []string{"docs/link.md"}, modified).only(modified), "a link to a file git status does not list")
}

// TestNamedFiles_ThroughFileLinkInOtherCase: on a case-insensitive
// filesystem, a write through AGENTS.md -> claude.md changes git's CLAUDE.md.
// A hard link stands in for such a filesystem here; without one, claude.md
// is another file and must not match.
func TestNamedFiles_ThroughFileLinkInOtherCase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "CLAUDE.md", "edited through AGENTS.md\n")
	if err := os.Symlink("claude.md", filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	modified := []string{"CLAUDE.md"}
	listed, err := os.Lstat(filepath.Join(dir, "CLAUDE.md"))
	require.NoError(t, err)
	if other, err := os.Lstat(filepath.Join(dir, "claude.md")); err != nil || !os.SameFile(listed, other) {
		testutil.WriteFile(t, dir, "claude.md", "another file\n")
		require.Empty(t, newNamedFiles(dir, []string{"AGENTS.md"}, modified).only(modified), "claude.md is another file")
		require.NoError(t, os.Remove(filepath.Join(dir, "claude.md")))
		if err := os.Link(filepath.Join(dir, "CLAUDE.md"), filepath.Join(dir, "claude.md")); err != nil {
			t.Skipf("cannot create a hard link here: %v", err)
		}
	}
	require.Equal(t, modified, newNamedFiles(dir, []string{"AGENTS.md"}, modified).only(modified))
}

// TestNamedFiles_ListedLinkClaimsOnlyItself: git status lists a new or
// retargeted AGENTS.md -> CLAUDE.md beside CLAUDE.md. A session whose
// transcript names AGENTS.md changed the link; it may have written CLAUDE.md
// through it, or another session may have, so it claims only the link.
func TestNamedFiles_ListedLinkClaimsOnlyItself(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "CLAUDE.md", "edited by another session\n")
	if err := os.Symlink("CLAUDE.md", filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	modified := []string{"AGENTS.md", "CLAUDE.md"}
	require.Equal(t, []string{"AGENTS.md"}, newNamedFiles(dir, []string{"AGENTS.md"}, modified).only(modified))
}

// TestNamedFiles_ListedLinkThroughDirectoryLink: the transcript names
// alias/AGENTS.md for alias -> real, and git status lists the link it
// resolves to, real/AGENTS.md -> CLAUDE.md, beside real/CLAUDE.md. The name
// opens the listed link, so it claims only the link.
func TestNamedFiles_ListedLinkThroughDirectoryLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "real/CLAUDE.md", "edited by another session\n")
	if err := os.Symlink("CLAUDE.md", filepath.Join(dir, "real", "AGENTS.md")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	require.NoError(t, os.Symlink("real", filepath.Join(dir, "alias")))
	modified := []string{"real/AGENTS.md", "real/CLAUDE.md"}
	require.Equal(t, []string{"real/AGENTS.md"}, newNamedFiles(dir, []string{"alias/AGENTS.md"}, modified).only(modified))
	require.Equal(t, []string{"real/AGENTS.md"}, newNamedFiles(dir, []string{"real/AGENTS.md", "alias/AGENTS.md"}, modified).only(modified),
		"the link is named already; the alias still stops at it")
}

// TestNamedFiles_OutsideTheWorktree: every probe goes through the worktree
// root. A name outside the worktree names nothing, even one that leads into
// it through a link. A name the root refuses, here through a link with an
// absolute target, or an agent directory outside the worktree as spelled,
// cannot be checked, so every listed file is kept, as main keeps them.
func TestNamedFiles_OutsideTheWorktree(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "real/data.txt", "edited\n")
	testutil.WriteFile(t, dir, "other.txt", "another session's\n")
	if err := os.Symlink(filepath.Join(dir, "real", "data.txt"), filepath.Join(outside, "into.txt")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	modified := []string{"other.txt", "real/data.txt"}
	require.Empty(t, newNamedFiles(dir, []string{filepath.Join(outside, "into.txt")}, modified).only(modified), "a link outside the worktree")
	require.Empty(t, newNamedFiles(dir, []string{"../" + filepath.Base(outside) + "/into.txt"}, modified).only(modified), "a relative name that leaves the worktree")

	require.NoError(t, os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "absolute")))
	require.Equal(t, modified, newNamedFiles(dir, []string{"absolute/data.txt"}, modified).only(modified), "a link with an absolute target")
	require.Equal(t, modified, namedFilesIn(dir, outside, []string{"data.txt"}, modified, nil).only(modified), "an agent directory outside the worktree")
	require.Equal(t, []string{"real/data.txt"}, namedFilesIn(dir, filepath.Join(dir, "real"), []string{"data.txt"}, modified, nil).only(modified), "a subdirectory")
}

// TestNamedFiles_ListedLinkInOtherCase: on a case-insensitive filesystem
// the transcript's agents.md is git's listed AGENTS.md -> CLAUDE.md, so it
// claims only the link. A hard link to the symlink stands in for such a
// filesystem here.
func TestNamedFiles_ListedLinkInOtherCase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "CLAUDE.md", "edited by another session\n")
	if err := os.Symlink("CLAUDE.md", filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "agents.md")); err != nil {
		if err := os.Link(filepath.Join(dir, "AGENTS.md"), filepath.Join(dir, "agents.md")); err != nil {
			t.Skipf("cannot create a hard link here: %v", err)
		}
	}
	if info, err := os.Lstat(filepath.Join(dir, "agents.md")); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Skip("a hard link here does not keep the symlink")
	}
	modified := []string{"AGENTS.md", "CLAUDE.md"}
	require.Equal(t, []string{"AGENTS.md"}, newNamedFiles(dir, []string{"agents.md"}, modified).only(modified))
}

// TestNamedFiles_OtherNormalizationForm covers a transcript that spells a
// name decomposed (café.txt) where git status lists it composed
// (café.txt), as git does on macOS, whose filesystem opens both as one
// file. A hard link stands in for such a filesystem here; without one, the
// two spellings are two files and must not match.
func TestNamedFiles_OtherNormalizationForm(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	composed, decomposed := "café.txt", "café.txt"
	testutil.WriteFile(t, dir, composed, "edited\n")
	modified := []string{composed}
	listed, err := os.Lstat(filepath.Join(dir, composed))
	require.NoError(t, err)
	if named, err := os.Lstat(filepath.Join(dir, decomposed)); err == nil && os.SameFile(listed, named) {
		require.Equal(t, modified, newNamedFiles(dir, []string{decomposed}, modified).only(modified), "this filesystem ignores normalization")
		return
	}
	require.Empty(t, newNamedFiles(dir, []string{decomposed}, modified).only(modified), "the decomposed spelling opens no file")
	if err := os.Link(filepath.Join(dir, composed), filepath.Join(dir, decomposed)); err != nil {
		t.Skipf("cannot create a hard link here: %v", err)
	}
	require.Equal(t, modified, newNamedFiles(dir, []string{decomposed}, modified).only(modified), "both spellings open one file")
	testutil.WriteFile(t, dir, "otheré.txt", "another file\n")
	testutil.WriteFile(t, dir, "otheré.txt", "another file\n")
	other := []string{"otheré.txt"}
	require.Empty(t, newNamedFiles(dir, []string{"otheré.txt"}, other).only(other), "two files")
}

// TestNamedFiles_LexicalSpelling covers a transcript that names a file with
// components git status never shows, such as ./notes.txt. A ".." after a
// symlink to a directory leaves the link's target, not the link's own
// directory; the name matches both the file the filesystem opens and the one
// its lexical cleaning gives, as main claims that one too.
func TestNamedFiles_LexicalSpelling(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forgetSharedRoot(t, dir)
	testutil.WriteFile(t, dir, "notes.txt", "edited\n")
	testutil.WriteFile(t, dir, "src/app.go", "package src\n")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src", "lib"), 0o755))
	modified := []string{"notes.txt", "src/app.go"}
	named := newNamedFiles(dir, []string{"./notes.txt", "src/./lib/../app.go"}, modified)
	require.Equal(t, modified, named.only(modified))

	testutil.WriteFile(t, dir, "file.txt", "the root's\n")
	testutil.WriteFile(t, dir, "real/file.txt", "real's\n")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "real", "sub"), 0o755))
	if err := os.Symlink(filepath.Join("real", "sub"), filepath.Join(dir, "alias")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	both := []string{"file.txt", "real/file.txt"}
	want := both // alias/.. is real/; the lexical file.txt is kept too
	if runtime.GOOS == "windows" {
		want = []string{"file.txt"} // Windows takes .. before the link
	}
	require.Equal(t, want, newNamedFiles(dir, []string{"alias/../file.txt"}, both).only(both))
}

// TestAgentAbsPath: a relative name is placed under the agent's directory,
// or the repository root, without cleaning; an absolute or rooted one is
// left as is.
func TestAgentAbsPath(t *testing.T) {
	t.Parallel()
	sep := string(filepath.Separator)
	root := filepath.Join(t.TempDir(), "repo")
	sub := filepath.Join(root, "sub")
	require.Equal(t, sub+sep+"a.txt", agentAbsPath("a.txt", sub, root))
	require.Equal(t, root+sep+"a.txt", agentAbsPath("a.txt", "", root))
	require.Equal(t, sub+sep+"link/../a.txt", agentAbsPath("link/../a.txt", sub, root), "not cleaned")
	require.Equal(t, filepath.VolumeName(sub)+sep+"a.txt", agentAbsPath(sep+"a.txt", sub, root), "rooted, with the cwd's drive on Windows")
	abs := filepath.Join(root, "b.txt")
	require.Equal(t, abs, agentAbsPath(abs, sub, root))
	require.Equal(t, sep+"a.txt", agentAbsPath("a.txt", sep, root), "a cwd ending in a separator")
}

func TestParseCaptureTime(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	require.True(t, parseCaptureTime(now.Format(time.RFC3339Nano)).Equal(now))
	require.True(t, parseCaptureTime(now.Format(time.RFC3339)).Equal(now.Truncate(time.Second)), "state written before nanoseconds were recorded")
	require.True(t, parseCaptureTime("").IsZero())
}

// TestStatusClaim_DirtyTrackedBaselineWindows is selected by CI's Windows job
// through its name. There a file's stat is only its size and modification
// time, so the dirty-file baseline must still read the nested paths git status
// reports with forward slashes, leave unchanged files out, and catch a
// same-size edit by its modification time alone.
func TestStatusClaim_DirtyTrackedBaselineWindows(t *testing.T) {
	// Not parallel: uses t.Chdir.
	dir := t.TempDir()
	releaseSharedRoots(t)
	t.Chdir(dir)
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "src/app/main.txt", "v1\n")
	testutil.WriteFile(t, dir, "gone.txt", "gone\n")
	testutil.GitAdd(t, dir, "src/app/main.txt", "gone.txt")
	testutil.GitCommit(t, dir, "Add files")
	testutil.WriteFile(t, dir, "src/app/main.txt", "v2\n")
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.txt")))

	ctx := context.Background()
	_, dirty, err := statusFilesForState(ctx)
	require.NoError(t, err)
	slices.Sort(dirty)
	require.Equal(t, []string{"gone.txt", "src/app/main.txt"}, dirty)

	claim := statusClaim{repoRoot: dir, dirtyTracked: statDirtyTrackedFiles(ctx, dirty)}
	before, ok := claim.dirtyTracked["src/app/main.txt"]
	require.True(t, ok, "the nested file was statted")
	require.NotZero(t, before.ModTime)
	modified, _, deleted := claim.narrow(ctx, []string{"src/app/main.txt"}, nil, []string{"gone.txt"})
	require.Empty(t, modified, "src/app/main.txt is unchanged since the baseline")
	require.Empty(t, deleted, "gone.txt is still deleted")

	// The same size as before: only the modification time can tell. An agent's
	// edit lands well after its prompt starts, so move it past any clock tick.
	testutil.WriteFile(t, dir, "src/app/main.txt", "v3\n")
	later := time.Unix(0, before.ModTime).Add(2 * time.Second)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "src", "app", "main.txt"), later, later))
	modified, _, _ = claim.narrow(ctx, []string{"src/app/main.txt"}, nil, nil)
	require.Equal(t, []string{"src/app/main.txt"}, modified)
}

// A repeat of the running turn's turn-start (a second install firing for the
// same prompt) can arrive after the agent has already edited a file. It leaves
// the turn's prompt-start snapshot alone: replaced, the edit would read as
// dirty before the prompt, and turn end would leave it out of the turn.
func TestHandleLifecycleTurnStart_RepeatKeepsTheSnapshot(t *testing.T) {
	// Not parallel: newDirtyTrackedRepo uses t.Chdir.
	dir := newDirtyTrackedRepo(t)
	ctx := context.Background()
	ag := newMockAgent()
	start := &agent.Event{
		Type: agent.TurnStart, SessionID: "repeat-snapshot", Prompt: "edit c.txt", TurnID: "turn-1", Timestamp: time.Now(),
	}
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, start))
	before, err := LoadPrePromptState(ctx, start.SessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotContains(t, before.DirtyTrackedFileStats, "c.txt")

	require.NotContains(t, before.UntrackedFiles, "added.txt")

	testutil.WriteFile(t, dir, "c.txt", "c, edited by the agent\n")
	testutil.WriteFile(t, dir, "added.txt", "made by the agent\n")
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, start))

	after, err := LoadPrePromptState(ctx, start.SessionID)
	require.NoError(t, err)
	require.Equal(t, before, after, "the repeat replaced the prompt-start snapshot")
}

// A prompt that arrives while the session's last turn never ended (the user
// interrupted it and the agent sent no Stop) keeps that turn's dirty-file
// baseline: a file the unfinished turn changed must read as changed at the
// next turn end, not as dirty before the new prompt.
func TestHandleLifecycleTurnStart_InterruptedTurnKeepsItsEdits(t *testing.T) {
	// Not parallel: newDirtyTrackedRepo uses t.Chdir.
	dir := newDirtyTrackedRepo(t)
	ctx := context.Background()
	ag := newMockAgent()
	first := &agent.Event{
		Type: agent.TurnStart, SessionID: "interrupted", Prompt: "edit c.txt", TurnID: "turn-1", Timestamp: time.Now(),
	}
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, first))
	before, err := LoadPrePromptState(ctx, first.SessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.Contains(t, before.DirtyTrackedFileStats, "a.txt")
	require.NotContains(t, before.DirtyTrackedFileStats, "c.txt")

	// Shell edits, one to a file already dirty, then an interrupt: no turn end.
	testutil.WriteFile(t, dir, "c.txt", "c, edited by the agent\n")
	testutil.WriteFile(t, dir, "a.txt", "a, edited again by the agent\n")
	second := &agent.Event{
		Type: agent.TurnStart, SessionID: first.SessionID, Prompt: "now something else", TurnID: "turn-2", Timestamp: time.Now(),
	}
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, second))

	after, err := LoadPrePromptState(ctx, first.SessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.True(t, after.AfterUnfinishedTurn)
	require.NotContains(t, after.DirtyTrackedFileStats, "c.txt", "the interrupted turn's edit reads as dirty before the new prompt")
	require.NotContains(t, after.DirtyTrackedFileStats, "a.txt", "nor its edit to a file already dirty")
	require.Equal(t, before.DirtyTrackedFileStats["b.txt"], after.DirtyTrackedFileStats["b.txt"], "a file unchanged since before the interrupted turn stays out")

	// The next turn end claims both edits, and not the deletion from before.
	// It skips the overlap rule: the edits are the interrupted turn's, which
	// this transcript position no longer names.
	claim := after.statusClaim(dir, first.SessionID, nil, agentPaths{})
	require.True(t, claim.capturedAt.IsZero())
	modified, _, deleted := claim.narrow(ctx, []string{"a.txt", "c.txt"}, nil, []string{"b.txt"})
	require.Equal(t, []string{"a.txt", "c.txt"}, modified)
	require.Empty(t, deleted)

	// With no snapshot left from the unfinished turn, nothing is left out.
	none := &PrePromptState{DirtyTrackedFileStats: after.DirtyTrackedFileStats}
	none.followUnfinishedTurn(nil)
	require.Empty(t, none.DirtyTrackedFileStats)
}

// A prompt-start snapshot still on disk when the next prompt arrives marks
// an unfinished turn even though the session lock reports no turn running, as
// after the session ended and was resumed: only a turn end removes it. A
// snapshot left by a turn end whose cleanup failed reads the same way, which
// makes that next turn claim as main does (no overlap check).
func TestHandleLifecycleTurnStart_LeftoverSnapshotMarksAnUnfinishedTurn(t *testing.T) {
	// Not parallel: newDirtyTrackedRepo uses t.Chdir.
	dir := newDirtyTrackedRepo(t)
	ctx := context.Background()
	ag := newMockAgent()
	first := &agent.Event{
		Type: agent.TurnStart, SessionID: "resumed", Prompt: "edit c.txt", TurnID: "turn-1", Timestamp: time.Now(),
	}
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, first))
	before, err := LoadPrePromptState(ctx, first.SessionID)
	require.NoError(t, err)
	require.NotNil(t, before)

	// A shell edit, then the turn stops running with its snapshot left on disk.
	testutil.WriteFile(t, dir, "c.txt", "c, edited by the agent\n")
	require.NoError(t, strategy.MutateSessionState(ctx, first.SessionID, func(state *strategy.SessionState) error {
		state.Phase = session.PhaseIdle
		return nil
	}))
	second := &agent.Event{
		Type: agent.TurnStart, SessionID: first.SessionID, Prompt: "now something else", TurnID: "turn-2", Timestamp: time.Now(),
	}
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, second))

	after, err := LoadPrePromptState(ctx, first.SessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.True(t, after.AfterUnfinishedTurn)
	require.NotContains(t, after.DirtyTrackedFileStats, "c.txt", "the unfinished turn's edit reads as dirty before the new prompt")
	require.Equal(t, before.DirtyTrackedFileStats["a.txt"], after.DirtyTrackedFileStats["a.txt"], "a file unchanged since before the unfinished turn stays out")

	// With no snapshot left, the next prompt is an ordinary one.
	require.NoError(t, CleanupPrePromptState(ctx, first.SessionID))
	require.NoError(t, strategy.MutateSessionState(ctx, first.SessionID, func(state *strategy.SessionState) error {
		state.Phase = session.PhaseIdle
		return nil
	}))
	third := &agent.Event{
		Type: agent.TurnStart, SessionID: first.SessionID, Prompt: "and another thing", TurnID: "turn-3", Timestamp: time.Now(),
	}
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, third))
	ordinary, err := LoadPrePromptState(ctx, first.SessionID)
	require.NoError(t, err)
	require.NotNil(t, ordinary)
	require.False(t, ordinary.AfterUnfinishedTurn)
	require.Contains(t, ordinary.DirtyTrackedFileStats, "c.txt")
}

// TestPrePromptState_FollowUnfinishedTurn: the baseline after an unfinished
// turn keeps a file only when the turn's own snapshot recorded it with the
// same stat. A deletion has the zero stat, so a clean file the unfinished
// turn deleted must not pass for one deleted before it.
func TestPrePromptState_FollowUnfinishedTurn(t *testing.T) {
	t.Parallel()
	edited := UntrackedFileStat{Size: 3, ModTime: 1}
	previous := &PrePromptState{DirtyTrackedFileStats: map[string]UntrackedFileStat{
		"dirty.txt":       edited,
		"deleted.txt":     {},
		"edited-again.go": edited,
	}}
	s := &PrePromptState{DirtyTrackedFileStats: map[string]UntrackedFileStat{
		"dirty.txt":       edited,
		"deleted.txt":     {},
		"edited-again.go": {Size: 4, ModTime: 2},
		"deleted-now.txt": {},
		"edited-now.txt":  edited,
	}}
	s.followUnfinishedTurn(previous)
	require.True(t, s.AfterUnfinishedTurn)
	require.Equal(t, map[string]UntrackedFileStat{"dirty.txt": edited, "deleted.txt": {}}, s.DirtyTrackedFileStats)
}

// TestAgentAbsPath_MSYSWindows: an MSYS spelling (/c/repo/...) and one
// without a drive letter (/repo/...) are opened on the right drive, so the
// filesystem check can compare them with git's files.
func TestAgentAbsPath_MSYSWindows(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != windowsGOOS {
		t.Skip("drive letters are Windows paths")
	}
	root := t.TempDir()
	slashed := filepath.ToSlash(root)
	msys := "/" + strings.ToLower(slashed[:1]) + slashed[2:] + "/readme.md"
	driveless := slashed[2:] + "/readme.md"
	for _, name := range []string{msys, driveless} {
		got := agentAbsPath(name, filepath.Join(root, "sub"), root)
		require.True(t, strings.EqualFold(filepath.Clean(got), filepath.Join(root, "readme.md")), "%s placed as %s", name, got)
	}
}
