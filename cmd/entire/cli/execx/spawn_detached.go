package execx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// DetachedPIDDirEnv names a directory where SpawnDetached records the PID of
// each child it starts, one empty file per PID. Only integration harnesses set
// it, so they can wait for detached children to exit before removing the
// temporary directories those children still write to.
const DetachedPIDDirEnv = "ENTIRE_TEST_DETACHED_PID_DIR"

// SpawnDetached re-execs the current executable as a detached, fire-and-forget
// child running args. detachBackgroundWorker gives it its own session on Unix
// and a windowless console on Windows, so it shares no terminal with the parent
// and takes no Ctrl+C from it; it outlives the parent because newDetachedCmd
// attaches no parent-held pipe, not because of those flags.
// The child runs in dir (os.TempDir() when empty, so the child never holds the
// parent's working directory), inherits the parent's environment, and has its
// stdout/stderr discarded. Best-effort: every error is swallowed — callers
// treat the spawn as advisory background work.
//
// In-process `go test` runs are a no-op: the current executable is the test
// binary, and re-execing it would fork the whole suite. Tests exercise the
// call sites through their spawn seams instead.
func SpawnDetached(dir string, args ...string) {
	SpawnDetachedEnv(dir, os.Environ(), args...)
}

// SpawnDetachedEnv is SpawnDetached with the child's environment given.
func SpawnDetachedEnv(dir string, env []string, args ...string) {
	if testing.Testing() {
		return
	}
	executable, err := os.Executable()
	if err != nil {
		return
	}

	cmd := newDetachedCmd(executable, dir, args...)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return
	}
	recordDetachedPID(cmd.Process.Pid)
	// Release the process so it can run independently of the parent.
	//nolint:errcheck // best effort — the child continues regardless
	_ = cmd.Process.Release()
}

// newDetachedCmd builds the detached child's command. Stdout and Stderr stay
// nil so os/exec opens the null device FOR THE CHILD instead of creating
// pipes: a non-*os.File writer (io.Discard was used here before) makes
// os/exec allocate an OS pipe whose read end lives in THIS process, so once a
// short-lived parent — a git hook — exits, the child's next stdout/stderr
// write takes EPIPE, and the Go runtime kills a Go child on SIGPIPE to fds
// 1/2, terminating it mid-work. Process.Release does not prevent that; only
// the absence of parent-held pipes does.
func newDetachedCmd(executable, dir string, args ...string) *exec.Cmd {
	// context.Background(): the child must outlive the parent, so it is never
	// tied to a cancellable context.
	cmd := exec.CommandContext(context.Background(), executable, args...)
	detachBackgroundWorker(cmd)
	cmd.Dir = dir
	if cmd.Dir == "" {
		cmd.Dir = os.TempDir()
	}
	cmd.Env = os.Environ()
	return cmd
}

// recordDetachedPID creates an empty file named pid in DetachedPIDDirEnv's
// directory when that variable is set; otherwise it does nothing. O_EXCL makes
// an existing entry, including a planted symlink, a no-op instead of a
// truncation of whatever it points at. Best effort.
func recordDetachedPID(pid int) {
	pidDir := os.Getenv(DetachedPIDDirEnv)
	if pidDir == "" {
		return
	}
	//nolint:gosec // test-harness bookkeeping in a harness-chosen directory
	f, err := os.OpenFile(filepath.Join(pidDir, strconv.Itoa(pid)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	_ = f.Close() // empty file; nothing to flush
}
