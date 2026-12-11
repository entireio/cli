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
// directories exist so this cleanup runs before theirs.
func trackDetachedChildren(t *testing.T, env *TestEnv) {
	t.Helper()
	pidDir := t.TempDir()
	env.ExtraEnv = append(env.ExtraEnv, execx.DetachedPIDDirEnv+"="+pidDir)
	t.Cleanup(func() {
		entries, err := os.ReadDir(pidDir)
		if err != nil {
			t.Errorf("read detached PID dir: %v", err)
			return
		}
		deadline := time.Now().Add(detachedChildExitTimeout)
		for _, entry := range entries {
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
	})
}
