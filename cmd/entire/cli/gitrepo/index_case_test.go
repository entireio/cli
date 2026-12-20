package gitrepo

import (
	"context"
	"os"
	"path/filepath"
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
		[]string{"readme.md", "SRC/app.go", "NOTES[1].TXT", "src/App.go", "missing.txt"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		"readme.md":    {"README.md"},
		"src/app.go":   {"src/App.go"},
		"notes[1].txt": {"notes[1].txt"},
	}, found, "brackets are matched literally; an untracked name matches nothing")

	none, err := TrackedPathsIgnoringCase(context.Background(), dir, nil)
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

	found, err := TrackedPathsIgnoringCase(context.Background(), dir, []string{"README.md", "gone.md"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"README.md", "readme.md"}, found["readme.md"], "HEAD's spelling and the index's")
	require.Equal(t, []string{"Gone.md"}, found["gone.md"], "HEAD still tracks the staged deletion")

	indexed, err := IndexPathsIgnoringCase(context.Background(), dir, []string{"README.md", "gone.md"})
	require.NoError(t, err)
	require.Equal(t, []string{"readme.md"}, indexed["readme.md"], "the index's spelling alone")
	require.Empty(t, indexed["gone.md"], "the index no longer tracks the staged deletion")
}
