package strategy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// overlapCacheRepo makes a repository, enters it, and returns the session
// state directory the cache lives in.
func overlapCacheRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	stateDir, err := getSessionStateDir(context.Background())
	require.NoError(t, err)
	return stateDir
}

func TestOverlapCheckCache_RoundTrip(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	stateDir := overlapCacheRepo(t)
	ctx := context.Background()
	const id = "2026-12-18-overlap-roundtrip"

	require.NoError(t, StoreOverlapCheckCache(ctx, id, []byte(`{"failed":false}`)))
	data, found, err := LoadOverlapCheckCache(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.JSONEq(t, `{"failed":false}`, string(data))

	info, err := os.Stat(filepath.Join(stateDir, id+".overlap"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// No cache is not an error: the fetch has not finished, or never ran.
func TestOverlapCheckCache_MissingIsNoCache(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	overlapCacheRepo(t)
	data, found, err := LoadOverlapCheckCache(context.Background(), "2026-12-18-overlap-missing")
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, data)
}

// Before any session state exists there is no state directory either.
func TestOverlapCheckCache_MissingStateDirIsNoCache(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	_, found, err := LoadOverlapCheckCache(context.Background(), "2026-12-18-overlap-nodir")
	require.NoError(t, err)
	require.False(t, found)
	require.NoError(t, RemoveOverlapCheckCache(context.Background(), "2026-12-18-overlap-nodir"))
}

// A cache planted as a symlink could point anywhere; it is refused, never read.
func TestOverlapCheckCache_SymlinkRefused(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	stateDir := overlapCacheRepo(t)
	const id = "2026-12-18-overlap-symlink"
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	require.NoError(t, os.WriteFile(target, []byte(`{"failed":false}`), 0o600))
	require.NoError(t, os.MkdirAll(stateDir, 0o750))
	require.NoError(t, os.Symlink(target, filepath.Join(stateDir, id+".overlap")))

	_, found, err := LoadOverlapCheckCache(context.Background(), id)
	require.Error(t, err)
	require.False(t, found)
}

// A tampered cache cannot feed unbounded text onward.
func TestOverlapCheckCache_OversizeRefused(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	stateDir := overlapCacheRepo(t)
	ctx := context.Background()
	const id = "2026-12-18-overlap-oversize"
	big := []byte(strings.Repeat("a", OverlapCheckCacheMaxBytes+1))

	require.ErrorIs(t, StoreOverlapCheckCache(ctx, id, big), ErrOverlapCheckCacheTooLarge)

	require.NoError(t, os.MkdirAll(stateDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, id+".overlap"), big, 0o600))
	_, found, err := LoadOverlapCheckCache(ctx, id)
	require.ErrorIs(t, err, ErrOverlapCheckCacheTooLarge)
	require.False(t, found)

	exact := []byte(strings.Repeat("a", OverlapCheckCacheMaxBytes))
	require.NoError(t, StoreOverlapCheckCache(ctx, id, exact))
	data, found, err := LoadOverlapCheckCache(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, data, OverlapCheckCacheMaxBytes)
}

func TestOverlapCheckCache_InvalidSessionIDRefused(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	overlapCacheRepo(t)
	ctx := context.Background()
	const bad = "../../../etc/passwd"
	require.Error(t, StoreOverlapCheckCache(ctx, bad, []byte(`{}`)))
	_, _, err := LoadOverlapCheckCache(ctx, bad)
	require.Error(t, err)
	require.Error(t, RemoveOverlapCheckCache(ctx, bad))
}

func TestOverlapCheckCache_Remove(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	overlapCacheRepo(t)
	ctx := context.Background()
	const id = "2026-12-18-overlap-remove"
	require.NoError(t, StoreOverlapCheckCache(ctx, id, []byte(`{}`)))

	require.NoError(t, RemoveOverlapCheckCache(ctx, id))
	_, found, err := LoadOverlapCheckCache(ctx, id)
	require.NoError(t, err)
	require.False(t, found)
	require.NoError(t, RemoveOverlapCheckCache(ctx, id), "removing a missing cache is not an error")
}

// Clearing a session removes its cache with the rest of its files, and the
// cache never reads as a session of its own.
func TestOverlapCheckCache_BelongsToItsSession(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	overlapCacheRepo(t)
	ctx := context.Background()
	const id = "2026-12-18-overlap-cleanup"
	require.NoError(t, SaveSessionState(ctx, &SessionState{
		SessionID: id, BaseCommit: "abc123", StartedAt: time.Now(), Phase: session.PhaseActive,
	}))
	require.NoError(t, StoreOverlapCheckCache(ctx, id, []byte(`{"failed":true}`)))

	states, err := ListSessionStates(ctx)
	require.NoError(t, err)
	require.Len(t, states, 1)
	require.Equal(t, id, states[0].SessionID)
	_, found, err := LoadOverlapCheckCache(ctx, id)
	require.NoError(t, err)
	require.True(t, found, "listing sessions leaves the cache alone")

	require.NoError(t, ClearSessionState(ctx, id))
	_, found, err = LoadOverlapCheckCache(ctx, id)
	require.NoError(t, err)
	require.False(t, found, "clearing the session removes its cache")
}

// A cache with no session state and older than the cut-off is removed; one
// whose session has state, or that is still recent, is kept.
func TestSweepOrphanOverlapCheckCaches(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	stateDir := overlapCacheRepo(t)
	require.NoError(t, os.MkdirAll(stateDir, 0o750))
	ctx := context.Background()
	now := time.Now()
	old := now.Add(-2 * time.Hour)
	write := func(name string, mtime time.Time) {
		t.Helper()
		path := filepath.Join(stateDir, name)
		require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
		require.NoError(t, os.Chtimes(path, mtime, mtime))
	}
	write("2026-12-18-orphan-old.overlap", old)
	write("2026-12-18-orphan-new.overlap", now)
	write("2026-12-18-has-state.overlap", old)
	write("2026-12-18-has-state.json", old)
	write("notes.txt", old)

	n, err := SweepOrphanOverlapCheckCaches(ctx, time.Hour, now)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(stateDir, name))
		return err == nil
	}
	require.False(t, exists("2026-12-18-orphan-old.overlap"), "an old cache with no state is removed")
	require.True(t, exists("2026-12-18-orphan-new.overlap"), "a recent cache is kept: its fetch may still be ahead of the first prompt")
	require.True(t, exists("2026-12-18-has-state.overlap"), "a cache whose session has state is left to session cleanup")
	require.True(t, exists("notes.txt"))
}

// With no state directory there is nothing to sweep.
func TestSweepOrphanOverlapCheckCaches_NoStateDir(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	n, err := SweepOrphanOverlapCheckCaches(context.Background(), time.Hour, time.Now())
	require.NoError(t, err)
	require.Zero(t, n)
}
