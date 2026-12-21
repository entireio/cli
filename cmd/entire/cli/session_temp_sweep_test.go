package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// TestMaybeSweepSessionTemps_SweepsEndedSessionsDaily covers the orphans no
// per-session sweep reaches: a session that ended long ago, with an
// interrupted turn end's temp still in its metadata directory. The session
// start reaps it, and the throttle holds the next pass off for a day.
func TestMaybeSweepSessionTemps_SweepsEndedSessionsDaily(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	ctx := context.Background()

	sessionDir := filepath.Join(dir, paths.SessionMetadataDirFromSessionID("2026-12-01-ended-session"))
	require.NoError(t, os.MkdirAll(sessionDir, 0o750))
	orphan := func(name string) string {
		t.Helper()
		p := filepath.Join(sessionDir, name)
		require.NoError(t, os.WriteFile(p, []byte("partial transcript"), 0o600))
		old := time.Now().Add(-2 * jsonutil.StaleTempAge)
		require.NoError(t, os.Chtimes(p, old, old))
		return p
	}
	kept := filepath.Join(sessionDir, paths.TranscriptFileName)
	require.NoError(t, os.WriteFile(kept, []byte("{}\n"), 0o600))

	first := orphan("full.jsonl.0123456789abcdef.tmp")
	now := time.Now()
	maybeSweepSessionTemps(ctx, now)
	require.NoFileExists(t, first, "the first session start of the day reaps an ended session's orphan")
	require.FileExists(t, kept, "a real staged file is never swept")

	second := orphan("full.jsonl.fedcba9876543210.tmp")
	maybeSweepSessionTemps(ctx, now.Add(time.Hour))
	require.FileExists(t, second, "a second session start within the day does not sweep again")

	maybeSweepSessionTemps(ctx, now.Add(sessionTempSweepInterval+time.Hour))
	require.NoFileExists(t, second, "the next day's first session start sweeps again")
}
