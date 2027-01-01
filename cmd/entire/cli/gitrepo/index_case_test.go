package gitrepo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTrackedPathsIgnoringCase runs before the first commit: HEAD is unborn,
// so the index alone answers.
func TestTrackedPathsIgnoringCase(t *testing.T) {
	// Not parallel: the inherited-variable check uses t.Setenv.
	dir := initGitlinkRepo(t)
	for _, name := range []string{"README.md", "src/App.go", "notes[1].txt"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644))
	}
	gitIn(t, dir, "add", ".")

	// Inherited pathspec settings must not change the answer.
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	t.Setenv("GIT_GLOB_PATHSPECS", "1")

	found, err := TrackedPathsIgnoringCase(context.Background(), dir,
		[]string{"readme.md", "SRC/app.go", "NOTES[1].TXT", "src/App.go", "missing.txt"}, OwnIndex)
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		"readme.md":    {"README.md"},
		"src/app.go":   {"src/App.go"},
		"notes[1].txt": {"notes[1].txt"},
	}, found, "brackets are matched literally; an untracked name matches nothing")

	none, err := TrackedPathsIgnoringCase(context.Background(), dir, nil, OwnIndex)
	require.NoError(t, err)
	require.Empty(t, none)
}

// TestTrackedPathsIgnoringCase_AddsHEADsSpellings: a staged case-only rename
// of README.md to readme.md answers both spellings, and a file whose deletion
// is staged keeps HEAD's. IndexPathsIgnoringCase answers the index's alone.
func TestTrackedPathsIgnoringCase_AddsHEADsSpellings(t *testing.T) {
	t.Parallel()
	dir := initGitlinkRepo(t)
	for _, name := range []string{"README.md", "Gone.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644))
	}
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "init")
	gitIn(t, dir, "mv", "-f", "README.md", "readme.md")
	gitIn(t, dir, "rm", "-q", "--cached", "Gone.md")

	found, err := TrackedPathsIgnoringCase(context.Background(), dir, []string{"README.md", "gone.md"}, OwnIndex)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"README.md", "readme.md"}, found["readme.md"], "HEAD's spelling and the index's")
	require.Equal(t, []string{"Gone.md"}, found["gone.md"], "HEAD still tracks the staged deletion")

	indexed, err := IndexPathsIgnoringCase(context.Background(), dir, []string{"README.md", "gone.md"}, OwnIndex)
	require.NoError(t, err)
	require.Equal(t, []string{"readme.md"}, indexed["readme.md"], "the index's spelling alone")
	require.Empty(t, indexed["gone.md"], "the index no longer tracks the staged deletion")
}

// TestPathsIgnoringCase_HookIndex: a commit prepared in another index than
// the repository's own, here one that stages readme.md in place of
// README.md. OwnIndex reads the repository's index whatever GIT_INDEX_FILE
// names; HookIndex reads the one GIT_INDEX_FILE names.
func TestPathsIgnoringCase_HookIndex(t *testing.T) {
	// Not parallel: t.Setenv.
	dir := initGitlinkRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("x\n"), 0o644))
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "init")
	blob := strings.TrimSpace(gitOut(t, dir, "rev-parse", "HEAD:README.md"))
	gitIn(t, dir, "rm", "-q", "--cached", "README.md")
	gitIn(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",readme.md")
	index, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	require.NoError(t, err)
	hookIndex := filepath.Join(t.TempDir(), "index")
	require.NoError(t, os.WriteFile(hookIndex, index, 0o644))
	gitIn(t, dir, "reset", "-q")
	t.Setenv("GIT_INDEX_FILE", hookIndex)
	ctx := context.Background()

	own, err := IndexPathsIgnoringCase(ctx, dir, []string{"readme.md"}, OwnIndex)
	require.NoError(t, err)
	require.Equal(t, []string{"README.md"}, own["readme.md"], "the repository's own index")

	hook, err := IndexPathsIgnoringCase(ctx, dir, []string{"readme.md"}, HookIndex)
	require.NoError(t, err)
	require.Equal(t, []string{"readme.md"}, hook["readme.md"], "the index GIT_INDEX_FILE names")

	tracked, err := TrackedPathsIgnoringCase(ctx, dir, []string{"readme.md"}, HookIndex)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"README.md", "readme.md"}, tracked["readme.md"], "HEAD's spelling and the hook index's")

	t.Setenv("GIT_INDEX_FILE", "")
	unset, err := IndexPathsIgnoringCase(ctx, dir, []string{"readme.md"}, HookIndex)
	require.NoError(t, err)
	require.Equal(t, []string{"README.md"}, unset["readme.md"], "no hook index named: the repository's own")
}
