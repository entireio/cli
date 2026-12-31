//go:build integration

package integration

import (
	"os"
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
// directories exist so this cleanup runs before theirs. NewTestEnv already
// calls it, so a second call is a no-op.
func trackDetachedChildren(t *testing.T, env *TestEnv) {
	t.Helper()
	if env.DetachedPIDDir != "" {
		return
	}
	pidDir := t.TempDir()
	env.DetachedPIDDir = pidDir
	env.ExtraEnv = append(env.ExtraEnv, execx.DetachedPIDDirEnv+"="+pidDir)
	t.Cleanup(func() {
		deadline := time.Now().Add(detachedChildExitTimeout)
		waited := map[string]bool{}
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
	})
}
