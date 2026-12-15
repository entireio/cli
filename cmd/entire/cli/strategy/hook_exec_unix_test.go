//go:build !windows

package strategy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The execute probe never follows a symlink out of the hooks root: a hook
// swapped for a link to an executable elsewhere after the caller's Lstat does
// not read as runnable, and neither does another file swapped in.
func TestCanExecuteHook_RefusesSymlinkSwappedInAfterLstat(t *testing.T) {
	t.Parallel()
	hooks := t.TempDir()
	outside := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.WriteFile(outside, []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(outside, 0o755))
	hookPath := filepath.Join(hooks, prePushHook)
	require.NoError(t, os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(hookPath, 0o755))

	root, err := os.OpenRoot(hooks)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	info, err := root.Lstat(prePushHook)
	require.NoError(t, err)
	require.True(t, canExecuteHook(root, prePushHook, info), "an executable regular hook runs")
	// Keep the original inode alive, so no later file can reuse its number
	// and pass for it.
	require.NoError(t, os.Link(hookPath, filepath.Join(hooks, "original")))

	require.NoError(t, os.Remove(hookPath))
	require.NoError(t, os.Symlink(outside, hookPath))
	require.False(t, canExecuteHook(root, prePushHook, info), "a link swapped in after the Lstat is not the file it saw")

	require.NoError(t, os.Remove(hookPath))
	require.NoError(t, os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755))
	require.False(t, canExecuteHook(root, prePushHook, info), "a different file at the same name is not the file the Lstat saw")
}

// A regular hook without any execute bit is not runnable, for root too.
func TestCanExecuteHook_NoExecuteBit(t *testing.T) {
	t.Parallel()
	hooks := t.TempDir()
	hookPath := filepath.Join(hooks, prePushHook)
	require.NoError(t, os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o644))
	require.NoError(t, os.Chmod(hookPath, 0o644))
	root, err := os.OpenRoot(hooks)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	info, err := root.Lstat(prePushHook)
	require.NoError(t, err)
	require.False(t, canExecuteHook(root, prePushHook, info))
}
