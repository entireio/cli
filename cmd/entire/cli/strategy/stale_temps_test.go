package strategy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// staleTempFixture builds a .entire root holding one session's metadata
// directory with a quiet orphan temp (a turn-end hook killed mid-write long
// ago), a temp still being written, and the staged files themselves. It
// returns the root and the session directory's path.
func staleTempFixture(t *testing.T, sessionID string) (*os.Root, string) {
	t.Helper()
	entire := t.TempDir()
	sessionDir := filepath.Join(entire, entiredir.MustName(paths.SessionMetadataDirFromSessionID(sessionID)))
	require.NoError(t, os.MkdirAll(sessionDir, 0o750))

	old := time.Now().Add(-2 * jsonutil.StaleTempAge)
	for name, mtime := range map[string]time.Time{
		"full.jsonl.0123456789abcdef.tmp": old,
		"full.jsonl.fedcba9876543210.tmp": time.Now(),
		paths.TranscriptFileName:          old,
		paths.PromptFileName:              old,
	} {
		p := filepath.Join(sessionDir, name)
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
		require.NoError(t, os.Chtimes(p, mtime, mtime))
	}
	root, err := os.OpenRoot(entire)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	return root, sessionDir
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestRemoveStaleSessionTemps_ReapsOnlyQuietTemps is the turn-end sweep: the
// orphan a killed earlier turn left goes, while the staged files and a temp a
// concurrent hook is still writing stay.
func TestRemoveStaleSessionTemps_ReapsOnlyQuietTemps(t *testing.T) {
	t.Parallel()
	const sessionID = "stale-temp-turn-end"
	root, sessionDir := staleTempFixture(t, sessionID)

	RemoveStaleSessionTemps(context.Background(), root, sessionID)

	require.ElementsMatch(t, []string{
		"full.jsonl.fedcba9876543210.tmp",
		paths.TranscriptFileName,
		paths.PromptFileName,
	}, dirNames(t, sessionDir))
}

// TestClearStagedFilesIn_ReapsStaleTemps: a condensed session may never see
// another turn end, so the release after condensation reaps quiet temps along
// with the staged files.
func TestClearStagedFilesIn_ReapsStaleTemps(t *testing.T) {
	t.Parallel()
	const sessionID = "stale-temp-release"
	root, sessionDir := staleTempFixture(t, sessionID)

	clearStagedFilesIn(context.Background(), root, sessionID, "")

	require.ElementsMatch(t, []string{"full.jsonl.fedcba9876543210.tmp"}, dirNames(t, sessionDir))
}

// TestRemoveStaleSessionTemps_RejectsInvalidSessionID: the ID comes from agent
// hook input and names a directory, so an invalid one touches nothing.
func TestRemoveStaleSessionTemps_RejectsInvalidSessionID(t *testing.T) {
	t.Parallel()
	root, sessionDir := staleTempFixture(t, "stale-temp-valid")

	RemoveStaleSessionTemps(context.Background(), root, "../stale-temp-valid")

	require.Len(t, dirNames(t, sessionDir), 4)
}
