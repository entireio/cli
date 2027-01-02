package gitrepo

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// TestStatusWithBudget_BreachAbandonsWalkPromptly pins the zombie-hook
// regression (a stray `git init` in $HOME made the status walk grind for
// hours in an orphaned hook process): a walk that outlives its budget must
// surface ErrStatusBudgetExceeded as soon as the budget expires — not block
// until the walk finishes — and every later walk in the same process must
// short-circuit without re-entering the worktree.
func TestStatusWithBudget_BreachAbandonsWalkPromptly(t *testing.T) {
	// Not parallel: mutates the process-global breach latch.
	t.Cleanup(func() { statusBudgetBreached.Store(false) })

	walkRelease := make(chan struct{})
	defer close(walkRelease)
	blockedWalk := func() (git.Status, error) {
		<-walkRelease // a walk that grinds far past the budget
		return git.Status{}, nil
	}

	start := time.Now()
	_, err := statusWithBudget(context.Background(), "/pathological/root", 20*time.Millisecond, blockedWalk)
	require.ErrorIs(t, err, ErrStatusBudgetExceeded)
	require.Less(t, time.Since(start), 10*time.Second, "breach must surface at the budget, not when the walk ends")
	require.Contains(t, err.Error(), "/pathological/root")

	// Second walk in the same process must not start at all: re-entering the
	// same pathological worktree would keep the hook process alive past the
	// agent's timeout — the zombie the budget exists to prevent.
	walkStarted := false
	_, err = statusWithBudget(context.Background(), "/pathological/root", time.Minute, func() (git.Status, error) {
		walkStarted = true
		return git.Status{}, nil
	})
	require.ErrorIs(t, err, ErrStatusBudgetExceeded)
	require.False(t, walkStarted)
}

// TestStatusWithBudget_CancellationArmsLatchAndCarriesSentinel pins the
// fail-open guarantee against cancellation: a walk abandoned because the
// context died must degrade exactly like a timer breach — callers match on
// ErrStatusBudgetExceeded, and the latch must stop this process from
// re-entering the abandoned walk — while cancellation stays visible in the
// error chain.
func TestStatusWithBudget_CancellationArmsLatchAndCarriesSentinel(t *testing.T) {
	// Not parallel: mutates the process-global breach latch.
	t.Cleanup(func() { statusBudgetBreached.Store(false) })

	walkRelease := make(chan struct{})
	defer close(walkRelease)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := statusWithBudget(ctx, "/pathological/root", time.Minute, func() (git.Status, error) {
		<-walkRelease
		return git.Status{}, nil
	})
	require.ErrorIs(t, err, ErrStatusBudgetExceeded)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, statusBudgetBreached.Load(), "cancellation must arm the latch like a timer breach")
}

// TestStatusWithBudget_BreachWarnsWithRepoRoot pins the observability half of
// the incident: the original failure was completely silent, so the breach
// Warn must name the repo root (plus elapsed/budget) for doctor/logs
// investigation to find which repository degraded capture.
func TestStatusWithBudget_BreachWarnsWithRepoRoot(t *testing.T) {
	// Not parallel: swaps slog's process-wide default logger and mutates the
	// breach latch.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() {
		slog.SetDefault(prevLogger)
		statusBudgetBreached.Store(false)
	})

	walkRelease := make(chan struct{})
	defer close(walkRelease)
	_, err := statusWithBudget(context.Background(), "/pathological/root", 20*time.Millisecond, func() (git.Status, error) {
		<-walkRelease
		return git.Status{}, nil
	})
	require.ErrorIs(t, err, ErrStatusBudgetExceeded)

	logged := logBuf.String()
	require.Contains(t, logged, `"repo_root":"/pathological/root"`)
	require.Contains(t, logged, "capture degraded")
	require.Contains(t, logged, "budget")
}

// TestStatus_SkipsNestedCheckouts pins the repository-boundary rule: untracked
// files inside a nested git checkout belong to that checkout, not to this one.
// git's own status never descends into a directory containing a .git entry;
// go-git's walk does, so Status filters what the walk over-reports. Tracked
// entries survive the filter wherever they sit, matching git.
func TestStatus_SkipsNestedCheckouts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	initRepoWithFile(t, dir, "tracked.txt", "initial")

	// Commit a file under vendor/lib BEFORE it becomes a nested checkout, so
	// the filter can be shown to keep tracked entries inside such a directory.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "vendor", "lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor", "lib", "kept.txt"), []byte("v1"), 0o600))
	commitAll(t, dir, "add vendor/lib/kept.txt")

	// vendor/lib becomes a nested clone: .git DIRECTORY plus untracked files,
	// one shallow and one deep.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "vendor", "lib", ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor", "lib", "inner.go"), []byte("x"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "vendor", "lib", "src", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor", "lib", "src", "deep", "leaf.go"), []byte("x"), 0o600))

	// worktrees/agent-1 is a linked worktree: .git is a FILE pointing at the
	// real gitdir elsewhere.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "worktrees", "agent-1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "worktrees", "agent-1", ".git"), []byte("gitdir: /elsewhere/.git/worktrees/agent-1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "worktrees", "agent-1", "task.md"), []byte("x"), 0o600))

	// This repository's own new files: at the root and in a plain subdirectory.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("x"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "feature.go"), []byte("x"), 0o600))

	// Modify the tracked file that now sits inside the nested checkout.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor", "lib", "kept.txt"), []byte("v2"), 0o600))

	repo, err := OpenPath(dir)
	require.NoError(t, err)
	defer repo.Close()

	status, err := Status(context.Background(), repo)
	require.NoError(t, err)

	// Own untracked files are reported.
	require.Contains(t, status, "new.txt")
	require.Contains(t, status, "src/feature.go")

	// Untracked files inside nested checkouts are not, whether the boundary is
	// a .git directory or a .git file, at any depth.
	require.NotContains(t, status, "vendor/lib/inner.go")
	require.NotContains(t, status, "vendor/lib/src/deep/leaf.go")
	require.NotContains(t, status, "worktrees/agent-1/task.md")

	// Tracked entries survive the filter even inside a nested checkout.
	require.Contains(t, status, "vendor/lib/kept.txt")
	require.Equal(t, git.Modified, status["vendor/lib/kept.txt"].Worktree)
}

// TestStatus_HonorsInfoExclude pins that paths ignored only through
// $GIT_COMMON_DIR/info/exclude are not reported as untracked. go-git's walk
// cannot read that file itself, so without Status supplying the patterns a
// directory hidden there is walked in full and every file in it is recorded as
// a new file. Tracked entries are reported wherever they sit, matching git.
func TestStatus_HonorsInfoExclude(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	initRepoWithFile(t, dir, "tracked.txt", "initial")
	writeStatusFile(t, dir, "scratch/kept.txt", "v1")
	commitAll(t, dir, "add scratch/kept.txt")

	writeStatusFile(t, dir, ".git/info/exclude", "# local excludes\n\nscratch/\n*.log\n")
	writeStatusFile(t, dir, "scratch/a.txt", "x")
	writeStatusFile(t, dir, "scratch/deep/b.txt", "x")
	writeStatusFile(t, dir, "debug.log", "x")
	writeStatusFile(t, dir, "visible.txt", "x")
	writeStatusFile(t, dir, "scratch/kept.txt", "v2")

	status := statusOf(t, dir)

	require.Contains(t, status, "visible.txt")
	require.NotContains(t, status, "scratch/a.txt")
	require.NotContains(t, status, "scratch/deep/b.txt")
	require.NotContains(t, status, "debug.log")
	require.Contains(t, status, "scratch/kept.txt")
	require.Equal(t, git.Modified, status["scratch/kept.txt"].Worktree)
	require.Equal(t, gitUntracked(t, dir), untrackedPaths(status))
}

// TestStatus_RootGitignoreOutranksInfoExclude pins git's precedence between
// the two files: a rule in the root .gitignore decides over one in
// info/exclude, in both directions.
func TestStatus_RootGitignoreOutranksInfoExclude(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	initRepoWithFile(t, dir, "tracked.txt", "initial")
	writeStatusFile(t, dir, ".git/info/exclude", "*.log\n!keep.tmp\n")
	writeStatusFile(t, dir, ".gitignore", "!keep.log\n*.tmp\n")
	for _, name := range []string{"keep.log", "other.log", "keep.tmp", "other.tmp"} {
		writeStatusFile(t, dir, name, "x")
	}

	status := statusOf(t, dir)

	require.Contains(t, status, "keep.log", ".gitignore re-includes what info/exclude excludes")
	require.NotContains(t, status, "other.log")
	require.NotContains(t, status, "keep.tmp", "info/exclude cannot re-include what .gitignore excludes")
	require.NotContains(t, status, "other.tmp")
	require.Equal(t, gitUntracked(t, dir), untrackedPaths(status))
}

// TestStatus_HonorsInfoExcludeInLinkedWorktree pins where the file is read
// from: a linked worktree has no info/exclude of its own and uses the one in
// the common git directory.
func TestStatus_HonorsInfoExcludeInLinkedWorktree(t *testing.T) {
	t.Parallel()

	mainDir := t.TempDir()
	initRepoWithFile(t, mainDir, "tracked.txt", "initial")
	writeStatusFile(t, mainDir, ".git/info/exclude", "scratch/\n")
	linked := filepath.Join(t.TempDir(), "linked")
	gitenv.Run(t, mainDir, "worktree", "add", "-b", "linked", linked)

	writeStatusFile(t, linked, "scratch/a.txt", "x")
	writeStatusFile(t, linked, "visible.txt", "x")

	status := statusOf(t, linked)

	require.Contains(t, status, "visible.txt")
	require.NotContains(t, status, "scratch/a.txt")
	require.Equal(t, gitUntracked(t, linked), untrackedPaths(status))
}

// TestStatus_UnreadableInfoExcludeStillReports pins the failure direction: when
// info/exclude cannot be read, Status reports what it would without the rules
// instead of failing or hiding files.
func TestStatus_UnreadableInfoExcludeStillReports(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	initRepoWithFile(t, dir, "tracked.txt", "initial")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git", "info", "exclude"), 0o755))
	writeStatusFile(t, dir, "visible.txt", "x")

	require.Equal(t, []string{"visible.txt"}, untrackedPaths(statusOf(t, dir)))
}

// writeStatusFile writes content to the slash-separated path under dir,
// creating parent directories.
func writeStatusFile(t *testing.T, dir, path, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(path))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
}

// statusOf returns Status for the worktree at dir.
func statusOf(t *testing.T, dir string) git.Status {
	t.Helper()
	repo, err := OpenPath(dir)
	require.NoError(t, err)
	defer repo.Close()
	status, err := Status(context.Background(), repo)
	require.NoError(t, err)
	return status
}

// untrackedPaths returns the sorted untracked paths in status.
func untrackedPaths(status git.Status) []string {
	var paths []string
	for path, fileStatus := range status {
		if fileStatus.Worktree == git.Untracked {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

// gitUntracked returns the sorted untracked paths git itself reports for the
// worktree at dir, the reference Status is held to.
//
// core.excludesFile is pointed at an empty file: gitenv isolates the config
// files but not git's default excludes file under the developer's home, which
// Status does not apply and which would otherwise make this depend on the
// machine it runs on.
func gitUntracked(t *testing.T, dir string) []string {
	t.Helper()
	noExcludes := filepath.Join(t.TempDir(), "excludes")
	require.NoError(t, os.WriteFile(noExcludes, nil, 0o600))
	out := gitenv.Run(t, dir, "-c", "core.excludesFile="+noExcludes,
		"--no-optional-locks", "status", "--porcelain", "-z", "--untracked-files=all")
	var paths []string
	for entry := range strings.SplitSeq(out, "\x00") {
		if path, ok := strings.CutPrefix(entry, "?? "); ok {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

// commitAll stages and commits every pending change in dir.
func commitAll(t *testing.T, dir, message string) {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	defer repo.Close()

	worktree, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, worktree.AddWithOptions(&git.AddOptions{All: true}))
	_, err = worktree.Commit(message, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test User",
			Email: "test@example.com",
			When:  time.Now(),
		},
	})
	require.NoError(t, err)
}
