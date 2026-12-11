//go:build integration && unix

package integration

import "syscall"

// processAlive reports whether pid still exists. Detached children are
// reparented to init when their hook exits, so an exited one does not linger
// as a zombie.
func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
