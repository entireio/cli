package gitdir_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

func initRepo(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "init", "-q", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git init: %s", out)
}

// CommonDirForPath is handed a directory from configuration and must answer
// about THAT directory. Git exports GIT_DIR and GIT_WORK_TREE to every hook it runs and
// they outrank cmd.Dir, so an inherited environment makes it answer about the
// hook's repository instead. Callers compare the result to decide whether two
// paths belong to the same clone; being wrong there attributes one
// repository's state, or its settings, to another.
//
// CommonDir and CommonDirForWorktree deliberately do NOT scrub — they answer
// for the repository the command runs in, where an exported GIT_DIR is the
// right answer.
func TestCommonDirForPath_IgnoresAHooksExportedRepo(t *testing.T) {
	target := t.TempDir()
	initRepo(t, target)
	other := t.TempDir()
	initRepo(t, other)

	want, err := gitdir.CommonDirForPath(t.Context(), target)
	require.NoError(t, err)

	// Exactly what git hands a hook running in the other repository.
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)

	got, err := gitdir.CommonDirForPath(t.Context(), target)
	require.NoError(t, err)
	assert.Equal(t, want, got,
		"the directory asked about must win over a hook's exported repository")

	otherCommon, err := gitdir.CommonDirForPath(t.Context(), other)
	require.NoError(t, err)
	assert.NotEqual(t, otherCommon, got, "sanity: the two repositories are distinguishable")
}

// CommonDirForWorktree's callers take their root from the current repository,
// which honors exported repository selectors (a bare dotfiles repository with
// GIT_DIR and GIT_WORK_TREE set, say), so it must honor them too.
func TestCommonDirForWorktree_HonorsAnExportedRepo(t *testing.T) {
	target := t.TempDir()
	initRepo(t, target)
	other := t.TempDir()
	initRepo(t, other)

	otherCommon, err := gitdir.CommonDirForPath(t.Context(), other)
	require.NoError(t, err)

	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)

	got, err := gitdir.CommonDirForWorktree(t.Context(), target)
	require.NoError(t, err)
	assert.Equal(t, otherCommon, got, "the exported repository selectors decide")
}

// A directory in no repository is git's positive verdict, read in C
// messages whatever the locale: paths.ErrNotARepository. Any other failure
// is not that verdict. The stub git answers in German unless the locale is
// pinned to C.
func TestCommonDirForPath_NotARepositoryVerdict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script git stub is Unix-only")
	}
	plain := t.TempDir()
	bin := t.TempDir()
	stub := `#!/bin/sh
case "$PWD" in
*/brokenfile) echo "fatal: not a git repository: $PWD/missing" >&2; exit 128;;
*/dubious) echo "fatal: detected dubious ownership in repository at '$PWD'" >&2; exit 128;;
esac
if [ "$LC_ALL" = "C" ] && [ -z "$LANGUAGE" ]; then
  echo "fatal: not a git repository (or any of the parent directories): .git" >&2
else
  echo "fatal: Kein Git-Repository (oder irgendein Elternverzeichnis): .git" >&2
fi
exit 128
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o755))
	t.Setenv("PATH", bin)
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANG", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")

	_, err := gitdir.CommonDirForPath(t.Context(), plain)
	require.ErrorIs(t, err, paths.ErrNotARepository)
	assert.True(t, paths.NoRepositoryFound(err), "git's discovery verdict")

	// A .git file pointing nowhere is "not a git repository" too, but not
	// the discovery verdict that nothing above is a repository.
	brokenfile := filepath.Join(plain, "brokenfile")
	require.NoError(t, os.Mkdir(brokenfile, 0o755))
	_, err = gitdir.CommonDirForPath(t.Context(), brokenfile)
	require.ErrorIs(t, err, paths.ErrNotARepository)
	assert.False(t, paths.NoRepositoryFound(err))

	dubious := filepath.Join(plain, "dubious")
	require.NoError(t, os.Mkdir(dubious, 0o755))
	_, err = gitdir.CommonDirForPath(t.Context(), dubious)
	require.Error(t, err)
	require.NotErrorIs(t, err, paths.ErrNotARepository)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = gitdir.CommonDirForPath(ctx, plain)
	require.Error(t, err)
	require.NotErrorIs(t, err, paths.ErrNotARepository)
}
