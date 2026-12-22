package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// sessionTempSweepInterval bounds how often a session start hands the detached
// sweep the job of sweeping the whole worktree's .entire/metadata for
// interrupted-write temps (runSessionTempSweep). What it reaps only
// accumulates over days, so once a day per worktree is plenty.
const sessionTempSweepInterval = 24 * time.Hour

// sessionTempSweepDue reports whether this worktree's daily temp sweep is due
// and, when it is, records now as its latest run. Same flock-serialized marker
// as the zombie-sweep throttle (recentlySpawnedMarker), in the shared git
// common dir but named per worktree, because each worktree has its own
// .entire. The name comes from the resolved worktree root, which every layout
// has: git's worktree ID does not exist for a separate git dir or a bare repo
// whose storage is not named .git or .bare, and keying on it would turn the
// sweep off there. A moved worktree only gets its next sweep early.
func sessionTempSweepDue(worktreeRoot, commonDir string, now time.Time) bool {
	sum := sha256.Sum256([]byte(filepath.Clean(worktreeRoot)))
	marker := "session-temp-sweep-" + hex.EncodeToString(sum[:8])
	return !recentlySpawnedMarker(commonDir, marker, sessionTempSweepInterval, now)
}

// runSessionTempSweep is the detached sweep's pass over every session
// directory in the current worktree (strategy.SweepAllSessionTemps). It reads
// one directory per session ever recorded here and may delete GiBs of
// orphans, which is why it runs in the detached child, not the hook.
// Best-effort: a failure is logged and never stops the rest of the sweep.
func runSessionTempSweep(ctx context.Context) {
	logCtx := logging.WithComponent(ctx, "session-sweep")
	files, bytes, err := strategy.SweepAllSessionTemps(ctx)
	if err != nil {
		logging.Warn(logCtx, "session metadata temp sweep failed", slog.String("error", err.Error()))
		return
	}
	if files > 0 {
		logging.Info(logCtx, "removed interrupted-write temps from session metadata",
			slog.Int("files", files),
			slog.Int64("bytes", bytes))
	}
}
