//go:build integration && windows

package integration

import "golang.org/x/sys/windows"

// processAlive reports whether pid is still running.
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)) //nolint:gosec // PIDs fit in uint32
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best effort
	event, err := windows.WaitForSingleObject(h, 0)
	return err == nil && event == uint32(windows.WAIT_TIMEOUT)
}
