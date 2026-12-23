//go:build !windows

package strategy

import (
	"os"

	"golang.org/x/sys/unix"
)

// canExecuteHook reports whether this process may execute name, a file
// directly in root that info (its Lstat) shows is regular. It asks the kernel
// with faccessat(X_OK) relative to the root's own directory descriptor, with
// the real ids, which is git's access(X_OK) before it runs a hook and what
// sh's [ -x ] asks, so ownership, the permission class that applies, POSIX
// ACLs and root count as they do for them. (On a Linux kernel before 5.8,
// x/sys answers from the mode bits instead, as glibc does.)
//
// No path is resolved outside the root: name is one path element (the caller,
// isRunnableHookFile, refuses anything else), and AT_SYMLINK_NOFOLLOW keeps the
// kernel from following a symlink swapped in at name after the caller's Lstat.
// The answer would then describe that link, not the file info shows, so name
// must still be that regular file afterwards.
//
// The probe and that check are two lookups of name, not one of a pinned file:
// a writer who swaps another file in for the probe and the original back
// before the check gets the other file's answer for the original. Only a
// writer to the hooks directory can do that, and it can replace the hook
// outright, so that race is accepted.
func canExecuteHook(root *os.Root, name string, info os.FileInfo) bool {
	dir, err := root.Open(".")
	if err != nil {
		return false
	}
	defer dir.Close()
	if unix.Faccessat(int(dir.Fd()), name, unix.X_OK, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return false
	}
	after, err := root.Lstat(name)
	return err == nil && after.Mode().IsRegular() && os.SameFile(info, after)
}
