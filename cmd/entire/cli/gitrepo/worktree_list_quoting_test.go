package gitrepo_test

import (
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
