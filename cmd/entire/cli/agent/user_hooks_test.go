package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The pin is also written as user-hooks-binary.path, the raw path on one line
// ending in LF, for the plugin's sh scripts, which cannot decode JSON escapes
// (`&` is \u0026 in the JSON, and a Windows path doubles its backslashes).
// Clearing the pin removes both files.
func TestUserHookBinary_ShellReadablePathFile(t *testing.T) {
	t.Parallel()
	for name, binary := range map[string]string{
		"ampersand and spaces": filepath.Join(t.TempDir(), "Tom & Jerry", "my bin", "entire"),
		"windows path":         `C:\Users\a b\AppData\Local\entire & co\entire.exe`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			state := testState(dir)
			ctx := context.Background()
			require.NoError(t, state.setBinary(ctx, binary, nil))

			data, err := os.ReadFile(filepath.Join(dir, userHookBinaryPathFile))
			require.NoError(t, err)
			assert.Equal(t, binary+"\n", string(data), "the raw path and one LF, nothing else")
			assert.Equal(t, "user-hooks-binary.path", userHookBinaryPathFile, "the plugin's scripts read this name")

			require.NoError(t, state.setBinary(ctx, "", nil))
			assert.NoFileExists(t, filepath.Join(dir, userHookBinaryPathFile))
			assert.NoFileExists(t, filepath.Join(dir, userHookBinaryFile))
		})
	}
}

// Re-pinning rewrites the shell form too, so it never names the old binary.
func TestUserHookBinary_PathFileFollowsARepin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := testState(dir)
	ctx := context.Background()
	require.NoError(t, state.setBinary(ctx, filepath.Join(t.TempDir(), "old", "entire"), nil))
	newer := filepath.Join(t.TempDir(), "new", "entire")
	require.NoError(t, state.setBinary(ctx, newer, nil))
	data, err := os.ReadFile(filepath.Join(dir, userHookBinaryPathFile))
	require.NoError(t, err)
	assert.Equal(t, newer+"\n", string(data))
}

// A clear that no longer holds under the lock keeps both forms.
func TestUserHookBinary_PathFileKeptWhenClearIsUnwanted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := testState(dir)
	ctx := context.Background()
	binary := filepath.Join(t.TempDir(), "entire")
	require.NoError(t, state.setBinary(ctx, binary, nil))
	require.NoError(t, state.setBinary(ctx, "", func(context.Context) bool { return false }))
	assert.FileExists(t, filepath.Join(dir, userHookBinaryPathFile))
}

// A path with a line break cannot be one line; nothing is recorded.
func TestUserHookBinary_RefusesALineBreak(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := testState(dir)
	err := state.setBinary(context.Background(), "/opt/entire\n/evil", nil)
	require.ErrorContains(t, err, "line break")
	assert.NoFileExists(t, filepath.Join(dir, userHookBinaryFile))
	assert.NoFileExists(t, filepath.Join(dir, userHookBinaryPathFile))
}

// A write of the JSON record that fails leaves no shell form naming the
// binary pinned before: the scripts would otherwise keep running it.
func TestUserHookBinary_FailedRepinLeavesNoStalePathFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := testState(dir)
	ctx := context.Background()
	require.NoError(t, state.setBinary(ctx, filepath.Join(t.TempDir(), "old", "entire"), nil))
	// The JSON record's name now holds a directory, so writing it fails.
	require.NoError(t, os.Remove(filepath.Join(dir, userHookBinaryFile)))
	require.NoError(t, os.Mkdir(filepath.Join(dir, userHookBinaryFile), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, userHookBinaryFile, "keep"), nil, 0o600))

	require.Error(t, state.setBinary(ctx, filepath.Join(t.TempDir(), "new", "entire"), nil))
	assert.NoFileExists(t, filepath.Join(dir, userHookBinaryPathFile))
}

// CLIs before the shell form, or an older one re-pinning or clearing, touch
// only the JSON record; syncing brings the shell form back in line with it,
// and leaves it no older than the record, since the scripts ignore it beside
// a newer one.
func TestUserHookBinary_SyncPathFile(t *testing.T) {
	t.Parallel()
	current := filepath.Join(t.TempDir(), "current", "entire")
	stale := filepath.Join(t.TempDir(), "stale", "entire")
	for name, tc := range map[string]struct {
		json, path string // "" for no file
		jsonNewer  bool   // the JSON record's mtime is later than the shell form's
		want       string // the shell form after the sync, "" for none
	}{
		"re-pinned by an older CLI":             {json: current, path: stale, want: current},
		"same binary re-pinned by an older CLI": {json: current, path: current, jsonNewer: true, want: current},
		"cleared by an older CLI":               {path: stale},
		"pinned before the shell form":          {json: current, want: current},
		"already in sync":                       {json: current, path: current, want: current},
		"nothing pinned, nothing to fix":        {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tc.json != "" {
				// Encoded, not pasted: a Windows path's backslashes are JSON escapes.
				rec, err := json.Marshal(userHookBinaryRecord{Path: tc.json})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(dir, userHookBinaryFile), rec, 0o600))
			}
			if tc.path != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, userHookBinaryPathFile), []byte(tc.path+"\n"), 0o600))
			}
			if tc.jsonNewer {
				old := time.Now().Add(-time.Hour)
				require.NoError(t, os.Chtimes(filepath.Join(dir, userHookBinaryPathFile), old, old))
			}
			require.NoError(t, testState(dir).syncBinaryPathFile(context.Background()))
			data, err := os.ReadFile(filepath.Join(dir, userHookBinaryPathFile))
			if tc.want == "" {
				assert.True(t, os.IsNotExist(err), "shell form left behind: %q", data)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want+"\n", string(data))
			record, err := os.Stat(filepath.Join(dir, userHookBinaryFile))
			require.NoError(t, err)
			line, err := os.Stat(filepath.Join(dir, userHookBinaryPathFile))
			require.NoError(t, err)
			assert.False(t, record.ModTime().After(line.ModTime()), "shell form older than the JSON record, so the scripts ignore it")
		})
	}
}
