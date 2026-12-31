package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateHookBinary(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == hookWrapperOSWindows {
		t.Skip("unix paths")
	}
	for _, tc := range []struct {
		name       string
		binary     string
		windowsCmd bool
		wantErr    string
	}{
		{name: "plain", binary: "/usr/local/bin/entire"},
		{name: "spaces and shell metacharacters", binary: "/Users/First Last/My $(Apps) & `x`/entire"},
		{name: "any file name", binary: "/home/me/bin/entire-dev"},
		{name: "relative", binary: "bin/entire", wantErr: "not an absolute path"},
		{name: "bare name", binary: "entire", wantErr: "not an absolute path"},
		{name: "single quote", binary: "/Users/o'brien/bin/entire", wantErr: "single quote"},
		{name: "newline", binary: "/tmp/a\nb/entire", wantErr: "control character"},
		{name: "windows form needs entire.exe", binary: "/opt/entire-dev", windowsCmd: true, wantErr: "entire.exe"},
		{name: "windows form refuses a percent sign", binary: "/opt/100%/entire.exe", windowsCmd: true, wantErr: "cmd.exe"},
		{name: "windows form refuses a dollar sign", binary: "/opt/$x/entire.exe", windowsCmd: true, wantErr: "cmd.exe"},
		{name: "windows form refuses a semicolon", binary: "/opt/a;b/entire.exe", windowsCmd: true, wantErr: "cmd.exe"},
		{name: "windows form takes spaces and parentheses", binary: "/opt/Program Files (x86)/entire.exe", windowsCmd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateHookBinary(tc.binary, tc.windowsCmd)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// The pinned silent and warning wrappers carry the path as one unquoted sh
// word, are Entire's own (so an install replaces them and `disable --global`
// removes them), and name the binary they run.
func TestPinnedHookCommands_RecognizedAndParsed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == hookWrapperOSWindows {
		t.Skip("unix paths")
	}
	const binary = "/Users/First Last/Application Support/(x)/entire"
	const command = "entire hooks claude-code --scope=user/v2 stop"
	silent := WrapSilentHookCommand(binary, command)
	assert.Equal(t,
		`sh -c 'if ! [ -x /Users/First\ Last/Application\ Support/\(x\)/entire ]; then exit 0; fi; exec /Users/First\ Last/Application\ Support/\(x\)/entire hooks claude-code --scope=user/v2 stop'`,
		silent)
	warning := WrapJSONWarningHookCommand(binary, command, WarningFormatMultiLine)
	for _, wrapped := range []string{silent, warning} {
		assert.True(t, IsManagedHookCommand(wrapped), wrapped)
		got, ok := PinnedHookBinary(wrapped)
		assert.True(t, ok, wrapped)
		assert.Equal(t, binary, got)
		assert.Equal(t, 2, strings.Count(wrapped, "'"), "only the outer quotes: %s", wrapped)
	}

	// The bare forms are Entire's but pin nothing.
	bare := WrapSilentHookCommand("", command)
	assert.Equal(t, WrapProductionSilentHookCommand(command), bare)
	assert.True(t, IsManagedHookCommand(bare))
	_, ok := PinnedHookBinary(bare)
	assert.False(t, ok)

	// A user's own command of the same shape that runs something else is not.
	for _, foreign := range []string{
		`sh -c 'if ! [ -x /usr/bin/notify ]; then exit 0; fi; exec /usr/bin/notify done'`,
		`sh -c 'if ! [ -x /a/entire ]; then exit 0; fi; exec /b/entire hooks claude-code stop'`,
		`sh -c 'if ! [ -x relative/entire ]; then exit 0; fi; exec relative/entire hooks claude-code stop'`,
	} {
		assert.False(t, IsManagedHookCommand(foreign), foreign)
	}
}

// A stale bare hook is dropped when the pinned one is wanted, and the other way
// round, so switching forms never leaves two sets.
func TestDropStaleManagedHooks_SwitchesBetweenBareAndPinned(t *testing.T) {
	t.Parallel()
	const command = "entire hooks codex --scope=user/v1 stop"
	bare := WrapSilentHookCommand("", command)
	pinned := WrapSilentHookCommand("/opt/entire/bin/entire", command)
	user := "my-own-hook"
	id := func(s string) string { return s }

	kept, dropped := DropStaleManagedHooks([]string{bare, user}, id, []string{pinned})
	assert.True(t, dropped)
	assert.Equal(t, []string{user}, kept)
	kept, dropped = DropStaleManagedHooks([]string{pinned, user}, id, []string{bare})
	assert.True(t, dropped)
	assert.Equal(t, []string{user}, kept)
}

// The pinned sh wrapper, run by a real sh, runs the pinned file wherever it is
// (spaces, quotes-free metacharacters in the path) with the hook's arguments
// and stdin, and exits 0 silently when the file is missing. The JSON warning
// form prints a systemMessage instead.
func TestPinnedHookCommands_RunUnderSh(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == hookWrapperOSWindows {
		t.Skip("fake binaries are shell scripts")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := filepath.Join(t.TempDir(), "First Last", "a&b;c $HOME `x` (y) [z] #h ~t")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	binary := filepath.Join(dir, "entire")
	require.NoError(t, ValidateHookBinary(binary, false))
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nprintf 'ran %s|' \"$*\"; cat\n"), 0o755))

	run := func(t *testing.T, wrapped string) (string, error) {
		t.Helper()
		// The agent's hook shell: sh -c <command>.
		cmd := exec.CommandContext(context.Background(), "sh", "-c", wrapped)
		cmd.Stdin = strings.NewReader("payload")
		out, err := cmd.Output()
		return string(out), err
	}
	const command = "entire hooks claude-code --scope=user/v2 stop"

	out, err := run(t, WrapSilentHookCommand(binary, command))
	require.NoError(t, err)
	assert.Equal(t, "ran hooks claude-code --scope=user/v2 stop|payload", out)

	out, err = run(t, WrapJSONWarningHookCommand(binary, command, WarningFormatMultiLine))
	require.NoError(t, err)
	assert.Equal(t, "ran hooks claude-code --scope=user/v2 stop|payload", out)

	require.NoError(t, os.Remove(binary))
	out, err = run(t, WrapSilentHookCommand(binary, command))
	require.NoError(t, err)
	assert.Empty(t, out)

	out, err = run(t, WrapJSONWarningHookCommand(binary, command, WarningFormatMultiLine))
	require.NoError(t, err)
	var msg struct {
		SystemMessage string `json:"systemMessage"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &msg), out)
	assert.Contains(t, msg.SystemMessage, "entire binary its user-level hooks run is missing")
}

// The warnings are spliced into a single-quoted sh string.
func TestPinnedWarnings_SafeInsideSingleQuotes(t *testing.T) {
	t.Parallel()
	for _, format := range []WarningFormat{WarningFormatSingleLine, WarningFormatMultiLine} {
		for _, msg := range []string{MissingPinnedEntireWarning(format), FailedPinnedEntireWarning(format)} {
			assert.NotContains(t, msg, "'")
			assert.NotContains(t, msg, "`")
			assert.NotContains(t, msg, "$")
		}
	}
}

// On a Windows host the sh form uses forward slashes, so no backslash needs
// escaping, and the cmd.exe form puts the pinned directory first on PATH
// without quoting it. Both are recognized and name the binary.
//
//nolint:paralleltest // SetWindowsHookProbeForTesting swaps package state
func TestPinnedHookCommands_WindowsForms(t *testing.T) {
	restore := SetWindowsHookProbeForTesting(hookWrapperOSWindows, func(context.Context, string) bool { return false })
	defer restore()
	const binary = `C:\Users\First Last\scoop\apps\entire (x)\current\entire.exe`
	const command = "entire hooks codex --scope=user/v1 stop"

	sh := WrapSilentHookCommand(binary, command)
	assert.Contains(t, sh, `exec C:/Users/First\ Last/scoop/apps/entire\ \(x\)/current/entire.exe hooks codex`)
	assert.True(t, IsManagedHookCommand(sh))

	win := WrapWindowsSilentHookCommand(binary, command)
	assert.Equal(t,
		`cmd.exe /d /s /c "set NoDefaultCurrentDirectoryInExePath=1& set PATH=C:\Users\First Last\scoop\apps\entire (x)\current;%PATH%& pushd %SystemRoot%& where.exe entire >nul 2>nul & if errorlevel 1 (popd& ver>nul) else (popd& entire hooks codex --scope=user/v1 stop)"`,
		win)
	assert.True(t, IsManagedHookCommand(win))
	got, ok := PinnedHookBinary(win)
	assert.True(t, ok)
	assert.Equal(t, binary, got)
	_, ok = PinnedHookBinary(WrapWindowsSilentHookCommand("", command))
	assert.False(t, ok, "the bare Windows form pins nothing")
}
