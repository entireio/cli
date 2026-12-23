package strategy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

// RemoveStaleSessionTemps deletes the interrupted-write temps a session's
// metadata directory has accumulated (see jsonutil.RemoveStaleTemps). Every
// turn end rewrites .entire/metadata/<session>/full.jsonl through an atomic
// write, and a hook killed part-way — an agent's hook timeout on a multi-GiB
// transcript — leaves a full-size full.jsonl.<hex>.tmp beside it. The
// checkpoint walk skips those (copyMetadataDir) and condensation releases only
// the real files, so without this they piled up one per killed turn.
//
// entireRoot is the session's home .entire (OpenSessionEntireDir or
// storedSessionRoot). Best-effort: nothing here can fail the caller.
func RemoveStaleSessionTemps(ctx context.Context, entireRoot *os.Root, sessionID string) {
	if entireRoot == nil || validation.ValidateSessionID(sessionID) != nil {
		return
	}
	dir, closeDir, err := osroot.OpenDirNoSymlinks(entireRoot, entiredir.MustName(paths.SessionMetadataDirFromSessionID(sessionID)))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logging.Debug(logging.WithComponent(ctx, "checkpoint"), "skipping stale temp sweep of session metadata",
				slog.String("session_id", sessionID),
				slog.String("error", err.Error()))
		}
		return
	}
	defer closeDir()
	removeStaleTempsIn(ctx, dir, sessionID)
}

// SweepAllSessionTemps runs the per-session sweep RemoveStaleSessionTemps
// uses (removeStaleTempsIn) over every session directory under the current
// worktree's .entire/metadata, and reports how many temps it removed and their
// total size.
//
// The per-session sweeps run only when a session ends a turn or is condensed.
// A session that ended with an orphan younger than jsonutil.StaleTempAge, or
// whose orphans an older CLI left before those sweeps existed, never reaches
// either again, so its temps stay until this pass. It never creates .entire,
// and a missing metadata directory is not an error.
func SweepAllSessionTemps(ctx context.Context) (files int, bytes int64, err error) {
	root, err := entiredir.OpenForRead(ctx)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err //nolint:wrapcheck // entiredir names the directory
	}
	meta, closeMeta, err := osroot.OpenDirNoSymlinks(root, entiredir.MustName(paths.EntireMetadataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("open %s: %w", paths.EntireMetadataDir, err)
	}
	defer closeMeta()
	entries, err := osroot.ReadDir(meta, ".")
	if err != nil {
		return 0, 0, fmt.Errorf("list %s: %w", paths.EntireMetadataDir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || validation.ValidateSessionID(entry.Name()) != nil {
			continue
		}
		dir, closeDir, openErr := osroot.OpenDirNoSymlinks(meta, entry.Name())
		if openErr != nil {
			continue
		}
		n, b := removeStaleTempsIn(ctx, dir, entry.Name())
		closeDir()
		files += n
		bytes += b
	}
	return files, bytes, nil
}

// removeStaleTempsIn is RemoveStaleSessionTemps for a caller that already
// holds the session's metadata directory open. It logs what it removed and
// returns the count and total size.
func removeStaleTempsIn(ctx context.Context, dir *os.Root, sessionID string) (removed int, freed int64) {
	removed, freed, err := jsonutil.RemoveStaleTemps(dir, time.Now())
	logCtx := logging.WithComponent(ctx, "checkpoint")
	if err != nil {
		logging.Debug(logCtx, "stale temp sweep of session metadata failed",
			slog.String("session_id", sessionID),
			slog.String("error", err.Error()))
		return 0, 0
	}
	if removed > 0 {
		logging.Info(logCtx, "removed interrupted-write temps from session metadata",
			slog.String("session_id", sessionID),
			slog.Int("files", removed),
			slog.Int64("bytes", freed))
	}
	return removed, freed
}
