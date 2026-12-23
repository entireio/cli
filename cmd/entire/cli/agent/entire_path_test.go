package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bare local-dev command runs from the working tree, so it runs without
// any `entire` on PATH; the production forms, wrapped legacy ones included,
// look `entire` up first; a pinned one needs its binary.
func TestHookBinaryRuns(t *testing.T) {
	if runtime.GOOS == hookWrapperOSWindows {
		t.Skip("unix wrappers and paths")
	}
	t.Setenv("PATH", t.TempDir()) // no entire anywhere on PATH
	const suffix = "hooks claude-code stop"

	for _, prefix := range legacyHookCommandPrefixes {
		bare := prefix + "claude-code stop"
		assert.True(t, HookBinaryRuns(bare), "bare legacy command %q runs from the working tree", bare)
		wrapped := WrapProductionSilentHookCommand(bare)
		assert.True(t, IsManagedHookCommand(wrapped), wrapped)
		assert.False(t, HookBinaryRuns(wrapped), "a wrapped legacy command's guard needs entire on PATH: %q", wrapped)
	}
	assert.False(t, HookBinaryRuns("entire "+suffix))
	assert.False(t, HookBinaryRuns(WrapProductionSilentHookCommand("entire "+suffix)))

	pinned := filepath.Join(t.TempDir(), "entire")
	command := WrapSilentHookCommand(pinned, "entire "+suffix)
	assert.False(t, HookBinaryRuns(command), "pinned binary is missing")
	require.NoError(t, os.WriteFile(pinned, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	assert.True(t, HookBinaryRuns(command))

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "entire"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", dir)
	assert.True(t, HookBinaryRuns("entire "+suffix))
}

// The plugin's capture.sh parses the pin record without a JSON parser: it
// accepts exactly {"path":"<absolute path>"} with no escapes.
func TestUserHookBinaryRecord_PluginReadableForm(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "user-hooks-binary.json", userHookBinaryFile)
	data, err := json.Marshal(userHookBinaryRecord{Path: "/Users/First Last/.local/bin/entire"})
	require.NoError(t, err)
	// Byte for byte: no spaces, no field but path, no escapes.
	assert.Regexp(t, `^\{"path":"/Users/First Last/\.local/bin/entire"\}$`, string(data))
}
