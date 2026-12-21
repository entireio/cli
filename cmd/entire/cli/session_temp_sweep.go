package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// sessionTempSweepInterval bounds how often a session start sweeps the whole
// worktree's .entire/metadata for interrupted-write temps. The sweep reads one
// directory per session ever recorded there (hundreds in a busy repository,
// tens of milliseconds), and what it reaps only accumulates over days, so once
// a day per worktree is plenty.
const sessionTempSweepInterval = 24 * time.Hour

// maybeSweepSessionTemps runs strategy.SweepAllSessionTemps at most once per
// sessionTempSweepInterval for the current worktree. Called from the
// session-start hook. Best-effort: a failure is logged and never fails the hook.
//
// The throttle marker lives in the shared git common dir (recentlySpawnedMarker)
// but is named per worktree, because each worktree has its own .entire.
func maybeSweepSessionTemps(ctx context.Context, now time.Time) {
	logCtx := logging.WithComponent(ctx, "lifecycle")
	commonDir, err := sweepGitCommonDir(ctx)
	if err != nil {
		return
	}
	worktreeRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	marker := "session-temp-sweep"
	if id, idErr := paths.GetWorktreeID(worktreeRoot); idErr != nil {
		return
	} else if id != "" {
		sum := sha256.Sum256([]byte(id))
		marker += "-" + hex.EncodeToString(sum[:8])
	}
	if recentlySpawnedMarker(commonDir, marker, sessionTempSweepInterval, now) {
		return
	}
	files, bytes, err := strategy.SweepAllSessionTemps(ctx)
	if err != nil {
		logging.Debug(logCtx, "session metadata temp sweep failed", slog.String("error", err.Error()))
		return
	}
	if files > 0 {
		logging.Info(logCtx, "removed interrupted-write temps from session metadata",
			slog.Int("files", files),
			slog.Int64("bytes", bytes))
	}
}
