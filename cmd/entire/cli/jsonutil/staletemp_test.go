package jsonutil_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/stretchr/testify/require"
)

// TestRemoveStaleTemps_RemovesOnlyOldTempFiles pins what a sweep may touch: an
// interrupted write's temp that has gone quiet, and nothing else. A temp still
// being written, a real file however old, and a directory that happens to
// carry a temp-shaped name all survive.
func TestRemoveStaleTemps_RemovesOnlyOldTempFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-2 * jsonutil.StaleTempAge)

	write := func(name string, size int, mtime time.Time) {
		t.Helper()
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, make([]byte, size), 0o600))
		require.NoError(t, os.Chtimes(p, mtime, mtime))
	}
	write("full.jsonl.0123456789abcdef.tmp", 10, old) // orphan: removed
	write("prompt.txt.fedcba9876543210.tmp", 5, old)  // orphan: removed
	write("full.jsonl.1111111111111111.tmp", 7, now)  // live writer: kept
	write("full.jsonl", 3, old)                       // real file: kept
	write("notes.tmp", 3, old)                        // user's .tmp: kept
	require.NoError(t, os.Mkdir(filepath.Join(dir, "x.2222222222222222.tmp"), 0o750))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	removed, freed, err := jsonutil.RemoveStaleTemps(root, now)
	require.NoError(t, err)
	require.Equal(t, 2, removed)
	require.Equal(t, int64(15), freed)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	require.ElementsMatch(t, []string{
		"full.jsonl.1111111111111111.tmp",
		"full.jsonl",
		"notes.tmp",
		"x.2222222222222222.tmp",
	}, left)
}

// TestRemoveStaleTemps_LeavesSymlinkedTempAlone: a temp-shaped symlink is not
// something CreateTempIn made, so a sweep neither follows nor unlinks it.
func TestRemoveStaleTemps_LeavesSymlinkedTempAlone(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}

	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0o600))
	link := filepath.Join(dir, "full.jsonl.0123456789abcdef.tmp")
	require.NoError(t, os.Symlink(target, link))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	removed, _, err := jsonutil.RemoveStaleTemps(root, time.Now().Add(48*time.Hour))
	require.NoError(t, err)
	require.Zero(t, removed)
	_, err = os.Lstat(link)
	require.NoError(t, err)
	_, err = os.Stat(target)
	require.NoError(t, err)
}
