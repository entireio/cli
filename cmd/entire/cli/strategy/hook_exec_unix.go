//go:build !windows

package strategy

import (
	"os"
	"strings"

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
// No path is resolved outside the root: name is one path element, and
// AT_SYMLINK_NOFOLLOW keeps the kernel from following a symlink swapped in at
// name after the caller's Lstat. The answer would then describe that link, not
// the file info shows, so name must still be that file afterwards.
func canExecuteHook(root *os.Root, name string, info os.FileInfo) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return false
	}
	dir, err := root.Open(".")
	if err != nil {
		return false
	}
	defer dir.Close()
	if unix.Faccessat(int(dir.Fd()), name, unix.X_OK, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return false
	}
	after, err := root.Lstat(name)
	return err == nil && os.SameFile(info, after)
}
