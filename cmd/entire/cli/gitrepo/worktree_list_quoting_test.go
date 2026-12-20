package gitrepo_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// The listing must return each worktree path exactly as it is on disk, so
// folder rules can match it: non-ASCII, which older git C-quotes in plain
// --porcelain, and a newline, which plain --porcelain cannot represent.
func TestListWorktreePaths_PathsAsOnDisk(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("newline is not a valid path character on Windows")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "privé", "repo")
	testutil.InitRepo(t, repo)
	testutil.WriteFile(t, repo, "a.txt", "a")
	testutil.GitAdd(t, repo, "a.txt")
	testutil.GitCommit(t, repo, "init")
	wt := filepath.Join(base, "wörk\ntree")
	cmd := exec.CommandContext(t.Context(), "git", "-C", repo, "-c", "core.quotePath=true", "worktree", "add", "-q", "--detach", wt)
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	listed, err := gitrepo.ListWorktreePaths(t.Context(), repo)
	require.NoError(t, err)
	resolved := make([]string, 0, len(listed))
	for _, p := range listed {
		r, rerr := filepath.EvalSymlinks(p)
		require.NoError(t, rerr, p)
		resolved = append(resolved, r)
	}
	wantRepo, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	wantWT, err := filepath.EvalSymlinks(wt)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{wantRepo, wantWT}, resolved)
}

// Git before 2.36 rejects `worktree list -z`; the listing must fall back to
// plain --porcelain rather than fail. A wrapper ahead of git on PATH plays
// the old git. Not parallel: it changes PATH.
func TestListWorktreePaths_FallsBackWithoutZ(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	testutil.WriteFile(t, repo, "a.txt", "a")
	testutil.GitAdd(t, repo, "a.txt")
	testutil.GitCommit(t, repo, "init")

	bin := t.TempDir()
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = -z ] && { echo \"error: unknown switch\" >&2; exit 129; }; done\nexec '" + realGit + "' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	listed, err := gitrepo.ListWorktreePaths(t.Context(), repo)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	got, err := filepath.EvalSymlinks(listed[0])
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
