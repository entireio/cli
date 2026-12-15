package usersettings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsFolderKey(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]bool{
		"/work/":         true,
		"~/work/":        true,
		"~/":             true,
		"/work":          false,
		"~/work":         false,
		"gh/acme/":       false,
		"github.com/a/b": false,
	} {
		assert.Equal(t, want, IsFolderKey(key), key)
	}
}

// t.Setenv(HOME) and the caseInsensitivePaths override are process-global.
func TestFolderCovers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Cleanup(ClearCommonDirCache)
	repo := filepath.Join(home, "a", "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "ab", "repo"), 0o755))

	_, ok := FolderCovers("~/a/", repo)
	assert.True(t, ok, "repository under the folder")
	_, ok = FolderCovers("~/a/repo/", repo)
	assert.True(t, ok, "repository at the folder")
	_, ok = FolderCovers("~/a/", filepath.Join(home, "ab", "repo"))
	assert.False(t, ok, "~/a/ must not cover ~/ab")

	outer, _ := FolderCovers("~/", repo)
	inner, _ := FolderCovers("~/a/", repo)
	assert.Greater(t, inner, outer, "the closer folder is more specific")

	// A folder reached through a symlink covers the real path, and back.
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(filepath.Join(home, "a"), link))
	_, ok = FolderCovers(link+"/", repo)
	assert.True(t, ok, "symlinked folder key")
	_, ok = FolderCovers("~/a/", filepath.Join(link, "repo"))
	assert.True(t, ok, "symlinked repository root")

	// Specificity is measured on resolved paths: a long alias of an outer
	// folder does not outrank a closer real folder.
	longAlias := filepath.Join(t.TempDir(), "a-very-long-alias-name-for-the-home-folder-that-is-long")
	require.NoError(t, os.Symlink(home, longAlias))
	ClearCommonDirCache()
	aliased, ok := FolderCovers(longAlias+"/", repo)
	require.True(t, ok)
	closer, _ := FolderCovers("~/a/", repo)
	assert.Greater(t, closer, aliased, "the closer real folder wins over a long alias of an outer one")
}

func TestFolderCovers_CaseFolding(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	prev := caseInsensitivePaths
	t.Cleanup(func() { caseInsensitivePaths = prev; ClearCommonDirCache() })
	repo := filepath.Join(home, "Work", "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))

	caseInsensitivePaths = true
	ClearCommonDirCache()
	_, ok := FolderCovers("~/work/", repo)
	assert.True(t, ok, "folded on darwin/windows")

	caseInsensitivePaths = false
	ClearCommonDirCache()
	_, ok = FolderCovers("~/work/", repo)
	assert.False(t, ok, "exact elsewhere")
}
