//go:build integration

package integration

import (
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
)

// detachedChildExitTimeout caps how long cleanup waits for detached children.
const detachedChildExitTimeout = 30 * time.Second

// trackDetachedChildren makes every process env's hooks spawn through
// execx.SpawnDetached record its PID, and registers a cleanup that waits for
// those processes to exit. Detached children outlive the hook that starts
// them and may still write under the test's temp directories; waiting here
// keeps t.TempDir removal from racing them. Call it after the temp
// directories exist so this cleanup runs before theirs. The returned func
// waits now, for tests that assert on what the children wrote.
func trackDetachedChildren(t *testing.T, env *TestEnv) (wait func()) {
	t.Helper()
	pidDir := t.TempDir()
	env.DetachedPIDDir = pidDir
	env.ExtraEnv = append(slices.Clip(env.ExtraEnv), execx.DetachedPIDDirEnv+"="+pidDir)
	waited := map[string]bool{}
	wait = func() { waitDetachedChildren(t, pidDir, waited) }
	t.Cleanup(wait)
	return wait
}

// waitDetachedChildren waits for every PID recorded in pidDir and not yet in
// waited to exit.
func waitDetachedChildren(t *testing.T, pidDir string, waited map[string]bool) {
	t.Helper()
	deadline := time.Now().Add(detachedChildExitTimeout)
	// Re-read until a pass finds no new PID: a child may itself spawn
	// detached children before it exits.
	for {
		entries, err := os.ReadDir(pidDir)
		if err != nil {
			t.Errorf("read detached PID dir: %v", err)
			return
		}
		found := false
		for _, entry := range entries {
			if waited[entry.Name()] {
				continue
			}
			waited[entry.Name()], found = true, true
			pid, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			for processAlive(pid) {
				if time.Now().After(deadline) {
					t.Errorf("detached child %d still running %s after the test ended", pid, detachedChildExitTimeout)
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
		if !found {
			return
		}
	}
}
