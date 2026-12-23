package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
)

// userClaudeCommands lists every Entire hook command in the user-level
// Claude settings in claudeDir.
func userClaudeCommands(t *testing.T, claudeDir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(claudeDir, claudecode.ClaudeSettingsFileName))
	require.NoError(t, err)
	var settings struct {
		Hooks map[string][]claudecode.ClaudeHookMatcher `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &settings))
	var commands []string
	for _, matchers := range settings.Hooks {
		for _, m := range matchers {
			for _, h := range m.Hooks {
				if agent.IsManagedHookCommand(h.Command) {
					commands = append(commands, h.Command)
				}
			}
		}
	}
	return commands
}

// runRoot runs `entire <args>` in the current test environment.
func runRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}

// `entire enable --global` pins the binary it picked into every user-level
// hook, says which, and `entire disable --global` removes the hooks and the
// pin.
func TestEnableGlobal_PinsTheBinary(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	binary, err := agent.UserHookBinary()
	require.NoError(t, err)
	require.NotEmpty(t, binary)
	assert.Contains(t, out, "Agents' user-level hooks run "+binary)

	commands := userClaudeCommands(t, claudeDir)
	require.NotEmpty(t, commands)
	for _, command := range commands {
		got, ok := agent.PinnedHookBinary(command)
		assert.True(t, ok, command)
		assert.Equal(t, binary, got)
	}

	out, err = runRoot(t, "disable", "--global")
	require.NoError(t, err, out)
	assert.NoFileExists(t, filepath.Join(claudeDir, claudecode.ClaudeSettingsFileName))
	binary, err = agent.UserHookBinary()
	require.NoError(t, err)
	assert.Empty(t, binary, "disable --global forgets the pin")
}

// Run from a temporary build (here the test binary itself), `entire enable
// --global` refuses before asking anything and writes nothing: not the flag,
// not the pin, not a hook.
func TestEnableGlobal_RefusesATemporaryBuild(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "version")
	require.NoError(t, err, out)
	selectGlobalHookBinary = globalHookBinary
	hookBinaryPlacesNow = currentHookBinaryPlaces

	out, err = runRoot(t, "enable", "--global", "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "To use `entire enable --global`, run it from an installed entire, not a temporary build")
	assert.NotContains(t, out, "Accepted with --yes", "refused before the disclosure")
	assert.NoFileExists(t, filepath.Join(claudeDir, claudecode.ClaudeSettingsFileName))
	binary, binErr := agent.UserHookBinary()
	require.NoError(t, binErr)
	assert.Empty(t, binary)
	out, err = runRoot(t, "status", "--json")
	require.NoError(t, err, out)
	assert.NotContains(t, out, `"user_hooks"`)
}

// Rerunning `entire enable --global` from another binary moves every hook to
// it rather than adding a second set.
func TestEnableGlobal_RerunFromAnotherBinaryReplacesTheHooks(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	before := userClaudeCommands(t, claudeDir)

	other := writeFakeEntire(t, filepath.Join(t.TempDir(), "other bin"), "9.9.9")
	selectGlobalHookBinary = func(context.Context) (string, error) { return other, nil }
	out, err = runRoot(t, "enable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Updated Entire's hooks in Claude Code's user-level config")
	after := userClaudeCommands(t, claudeDir)
	require.Len(t, after, len(before))
	for _, command := range after {
		got, _ := agent.PinnedHookBinary(command)
		assert.Equal(t, other, got, command)
	}
}

// Only the binary the hooks run keeps them up to date: another `entire`
// leaves them alone, the pinned one restores them. Hooks from an earlier
// global enable (no pin) are kept up to date by any `entire`, in their bare
// form.
func TestGlobalEnable_OnlyThePinnedBinaryRewritesHooks(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	settingsPath := filepath.Join(claudeDir, claudecode.ClaudeSettingsFileName)
	require.NoError(t, os.Remove(settingsPath))

	out, err = runRoot(t, "version")
	require.NoError(t, err, out)
	assert.NoFileExists(t, settingsPath, "a binary the hooks do not run rewrote them")

	self, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, agent.SetUserHookBinary(context.Background(), self))
	out, err = runRoot(t, "version")
	require.NoError(t, err, out)
	commands := userClaudeCommands(t, claudeDir)
	require.NotEmpty(t, commands, "the pinned binary did not restore the hooks")
	got, ok := agent.PinnedHookBinary(commands[0])
	assert.True(t, ok)
	assert.Equal(t, self, got)

	require.NoError(t, agent.SetUserHookBinary(context.Background(), ""))
	out, err = runRoot(t, "version")
	require.NoError(t, err, out)
	for _, command := range userClaudeCommands(t, claudeDir) {
		_, pinned := agent.PinnedHookBinary(command)
		assert.False(t, pinned, "unpinned hooks keep the bare form: %s", command)
	}
}

// Status and doctor name the binary user-level hooks run, and point at
// `entire enable --global` for hooks an earlier global enable wrote.
func TestStatusAndDoctor_NameTheHookBinary(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	binary, err := agent.UserHookBinary()
	require.NoError(t, err)

	out, err = runRoot(t, "status")
	require.NoError(t, err, out)
	assert.Contains(t, out, "User-level hooks · Claude Code · run "+binary)
	assert.NotContains(t, out, "! user-level hooks")

	out, err = runRoot(t, "status", "--json")
	require.NoError(t, err, out)
	var got statusJSON
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Equal(t, binary, got.UserHooksBinary)
	assert.Empty(t, got.UserHooksBinaryProblem)

	cmd, doctor := newTestCmd(t)
	checkUserLevelHooks(cmd)
	assert.Contains(t, doctor.String(), "✓ User-level hooks run "+binary)

	// As an earlier global enable left them.
	require.NoError(t, agent.SetUserHookBinary(context.Background(), ""))
	out, err = runRoot(t, "status")
	require.NoError(t, err, out)
	assert.Contains(t, out, "! user-level hooks: run the first entire on PATH")
	cmd, doctor = newTestCmd(t)
	checkUserLevelHooks(cmd)
	assert.Contains(t, doctor.String(), "Run `entire enable --global` again to pin the binary they run.")

	// Pinned to a binary that is gone.
	gone := filepath.Join(t.TempDir(), "gone", "entire")
	require.NoError(t, agent.SetUserHookBinary(context.Background(), gone))
	out, err = runRoot(t, "status", "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Contains(t, got.UserHooksBinaryProblem, "which is missing")
	cmd, doctor = newTestCmd(t)
	checkUserLevelHooks(cmd)
	// The hooks still run the binary enable --global pinned, so they are out of
	// date against the new pin, and only that binary rewrites them.
	assert.Contains(t, doctor.String(), "Claude Code user-level hooks: OUT OF DATE (version 2); the next command of "+gone+" rewrites them\n")
	assert.Contains(t, doctor.String(), "User-level hooks: they run "+gone+", which is missing")
}

// With global enable on, any command repairs the shell form of the pin
// record an older CLI left stale by re-pinning through the JSON alone.
func TestGlobalEnable_RepairsStalePinPathFile(t *testing.T) {
	entireDir, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	pathFile := filepath.Join(entireDir, "user-hooks-binary.path")
	pinned, err := os.ReadFile(pathFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(pathFile, []byte("/opt/stale/entire\n"), 0o600))

	out, err = runRoot(t, "version")
	require.NoError(t, err, out)
	repaired, err := os.ReadFile(pathFile)
	require.NoError(t, err)
	assert.Equal(t, string(pinned), string(repaired))
}
