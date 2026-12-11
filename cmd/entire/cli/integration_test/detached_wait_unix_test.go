//go:build integration && unix

package integration

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// processAlive reports whether pid is still running. A zombie counts as
// exited: in a container whose PID 1 does not reap orphans, an exited
// detached child can linger as one.
func processAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	// Linux only; elsewhere the file is absent and the process counts as alive.
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	// The state field follows the parenthesised command name.
	if i := strings.LastIndexByte(string(stat), ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] != 'Z'
	}
	return true
}
