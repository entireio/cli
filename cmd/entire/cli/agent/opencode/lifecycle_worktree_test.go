package opencode

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// A mid-turn commit from a linked worktree must refresh the transcript in the
// checkout the session records, because that is the copy condensation reads.
// A path outside this repository, or not shaped like an export cache file,
// keeps the current worktree root.
func TestSessionRefRepoRoot(t *testing.T) { //nolint:paralleltest // t.Chdir
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	mainDir := filepath.Join(base, "main")
	testutil.InitRepo(t, mainDir)
	testutil.WriteFile(t, mainDir, "a.txt", "a\n")
	testutil.GitAdd(t, mainDir, "a.txt")
	testutil.GitCommit(t, mainDir, "init")
	wtDir := filepath.Join(base, "wt")
	testutil.RunGit(t, mainDir, "worktree", "add", wtDir, "-b", "wt-branch")

	otherDir := filepath.Join(base, "other")
	testutil.InitRepo(t, otherDir)

	const id = "ses_abc123"
	t.Chdir(wtDir)
	ctx := context.Background()

	ref := func(root string) string { return filepath.Join(root, paths.EntireTmpDir, id+".json") }

	got := sessionRefRepoRoot(ctx, ref(mainDir), id)
	require.Equal(t, mainDir, got, "a worktree commit refreshes the session's own checkout")

	got = sessionRefRepoRoot(ctx, ref(otherDir), id)
	require.Equal(t, wtDir, got, "another repository's checkout is never written")

	got = sessionRefRepoRoot(ctx, filepath.Join(mainDir, "elsewhere", id+".json"), id)
	require.Equal(t, wtDir, got, "a path not under .entire/tmp keeps the current root")

	got = sessionRefRepoRoot(ctx, ref(mainDir), "ses_other")
	require.Equal(t, wtDir, got, "a file named for another session keeps the current root")
}
