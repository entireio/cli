package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// TestMaybeSpawnSessionSweep_DailyTempSweep: with no zombie anywhere, the
// first session start of the day still spawns the detached sweep, because the
// orphans of sessions that already ended are reachable only from there. Later
// starts that day do not, and the next day's first one does again.
func TestMaybeSpawnSessionSweep_DailyTempSweep(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and the package-level seam swap are
	// process-global.
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	ctx := context.Background()

	var spawns atomic.Int32
	prevSpawn := sweepSpawn
	sweepSpawn = func(_ string, tempsOnly bool) {
		assert.True(t, tempsOnly, "with no zombie the child runs only the temp sweep")
		spawns.Add(1)
	}
	t.Cleanup(func() { sweepSpawn = prevSpawn })

	maybeSpawnSessionSweep(ctx, nil)
	require.Equal(t, int32(1), spawns.Load(), "the day's first session start spawns the temp sweep")
	maybeSpawnSessionSweep(ctx, nil)
	require.Equal(t, int32(1), spawns.Load(), "a second session start the same day does not")

	commonDir, err := session.GetGitCommonDir(ctx)
	require.NoError(t, err)
	root, err := paths.WorktreeRoot(ctx)
	require.NoError(t, err)
	require.False(t, sessionTempSweepDue(root, commonDir, time.Now().Add(time.Hour)), "the hook's marker is the one this worktree reads")
	tomorrow := time.Now().Add(sessionTempSweepInterval + time.Hour)
	require.True(t, sessionTempSweepDue(root, commonDir, tomorrow), "the next day the sweep is due again")
}

// TestSessionTempSweepDue_AnyLayoutPerWorktree: the throttle is keyed on the
// worktree root, so it works for a separate git dir, whose .git file names a
// directory git's worktree ID cannot be read from, and still keeps one marker
// per worktree.
func TestSessionTempSweepDue_AnyLayoutPerWorktree(t *testing.T) {
	t.Parallel()
	commonDir := t.TempDir()
	now := time.Now()
	separate, other := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(separate, ".git"), []byte("gitdir: /elsewhere/storage\n"), 0o600))

	require.True(t, sessionTempSweepDue(separate, commonDir, now), "a separate git dir must still get its sweep")
	require.False(t, sessionTempSweepDue(separate, commonDir, now.Add(time.Minute)), "and only once a day")
	require.True(t, sessionTempSweepDue(other, commonDir, now), "another worktree has its own marker")
}

// TestRunSessionTempSweep_ReapsEndedSessionOrphans covers the orphans no
// per-session sweep reaches: a session that ended long ago, with an
// interrupted turn end's temp still in its metadata directory.
func TestRunSessionTempSweep_ReapsEndedSessionOrphans(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()

	sessionDir := filepath.Join(dir, paths.SessionMetadataDirFromSessionID("2026-12-01-ended-session"))
	require.NoError(t, os.MkdirAll(sessionDir, 0o750))
	orphan := filepath.Join(sessionDir, "full.jsonl.0123456789abcdef.tmp")
	require.NoError(t, os.WriteFile(orphan, []byte("partial transcript"), 0o600))
	old := time.Now().Add(-2 * jsonutil.StaleTempAge)
	require.NoError(t, os.Chtimes(orphan, old, old))
	kept := filepath.Join(sessionDir, paths.TranscriptFileName)
	require.NoError(t, os.WriteFile(kept, []byte("{}\n"), 0o600))

	// Through the root command with the flag the spawn passes, so a renamed or
	// unregistered flag fails here instead of every daily child exiting on
	// "unknown flag" into a discarded stderr.
	root := NewRootCmd()
	root.SetArgs([]string{"__sweep_sessions", "--" + sweepTempsOnlyFlag})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	require.NoError(t, root.Execute())

	require.NoFileExists(t, orphan, "an ended session's orphan is reaped")
	require.FileExists(t, kept, "a real staged file is never swept")
}

// TestHandleLifecycleTurnEnd_ReapsStaleSessionTemps wires the per-session
// sweep into the turn end itself: an earlier turn killed mid-write left a
// full-size temp, and this turn end removes it while writing its own copy. A
// temp a concurrent hook is still writing survives.
func TestHandleLifecycleTurnEnd_ReapsStaleSessionTemps(t *testing.T) {
	// Cannot use t.Parallel() because we use t.Chdir()
	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "init.txt", "init")
	testutil.GitAdd(t, tmpDir, "init.txt")
	testutil.GitCommit(t, tmpDir, "init")
	t.Chdir(tmpDir)
	paths.ClearWorktreeRootCache()

	transcript := []byte(`{"type":"user","message":"test"}` + "\n")
	transcriptPath := filepath.Join(tmpDir, "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcriptPath, transcript, 0o600))

	const sessionID = "test-turn-end-temp-sweep"
	sessionDir := filepath.Join(tmpDir, paths.SessionMetadataDirFromSessionID(sessionID))
	require.NoError(t, os.MkdirAll(sessionDir, 0o750))
	staleTemp := filepath.Join(sessionDir, paths.TranscriptFileName+".0123456789abcdef.tmp")
	liveTemp := filepath.Join(sessionDir, paths.TranscriptFileName+".fedcba9876543210.tmp")
	require.NoError(t, os.WriteFile(staleTemp, []byte("partial"), 0o600))
	require.NoError(t, os.WriteFile(liveTemp, []byte("partial"), 0o600))
	old := time.Now().Add(-2 * jsonutil.StaleTempAge)
	require.NoError(t, os.Chtimes(staleTemp, old, old))

	ag := &mockLifecycleAgent{name: "mock-temp", agentType: "Mock Temp Agent", transcriptData: transcript}
	event := &agent.Event{Type: agent.TurnEnd, SessionID: sessionID, SessionRef: transcriptPath, Timestamp: time.Now()}
	require.NoError(t, handleLifecycleTurnEnd(context.Background(), ag, event))

	require.NoFileExists(t, staleTemp, "the turn end reaps an earlier turn's orphaned temp")
	require.FileExists(t, liveTemp, "a temp still being written is left alone")
	stored, err := os.ReadFile(filepath.Join(sessionDir, paths.TranscriptFileName))
	require.NoError(t, err)
	require.Equal(t, string(transcript), string(stored), "the turn end still writes its own copy")
}
