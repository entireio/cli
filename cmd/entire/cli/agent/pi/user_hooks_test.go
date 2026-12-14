package pi

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func userPiHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "pi", "agent")
	require.NoError(t, os.MkdirAll(home, 0o750))
	t.Setenv(piHomeEnvVar, home)
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	return home
}

// Install writes the user-level render (idempotence is the shared
// GeneratedUserFile's, tested in package agent), inspect reports it current with
// its version, and removal takes the file and the directories it created away.
func TestUserHooks_InstallInspectRemove(t *testing.T) {
	home := userPiHome(t)
	ag := &PiAgent{}
	ctx := context.Background()

	install, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, install.Changed)
	path := install.Path
	assert.Equal(t, filepath.Join(home, "extensions", "entire", "index.ts"), path)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "Entire user-level extension, hook version 1")
	assert.Contains(t, string(data), entireMarker, "the project-copy check")
	assert.Contains(t, strings.SplitN(string(data), "\n", 3)[1], agent.UserLevelMarker, "the header names enable --global")

	report := ag.InspectUserHooks(ctx)
	assert.Equal(t, agent.UserHooksCurrent, report.State)
	assert.Equal(t, userHooksVersion, report.Version)

	removed, _, err := ag.RemoveUserHooks(ctx)
	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoDirExists(t, filepath.Dir(path))
	assert.NoDirExists(t, filepath.Join(home, "extensions"), "Entire created it")
	assert.Equal(t, agent.UserHooksAbsent, ag.InspectUserHooks(ctx).State)
}

// The project render keeps no trace of the user-level placeholders, so
// committed project extensions stay current.
func TestRenderExtension_ProjectRenderHasNoUserLevelCode(t *testing.T) {
	t.Parallel()
	project := renderExtension()
	assert.NotContains(t, project, "__ENTIRE_USER_LEVEL")
	assert.NotContains(t, project, "user-level extension")
	assert.Contains(t, renderExtensionFor(true), "process.cwd()")
}

// pinnedRecordingScript is an `entire` stand-in for a pinned binary: like
// testutil.RecordingEntireScript, but its log lines say they came from it.
const pinnedRecordingScript = "#!/bin/sh\ncat >/dev/null\nprintf 'pinned %s\\n' \"$3\" >> \"$ENTIRE_TEST_HOOK_LOG\"\n"

// writePinnedEntire writes pinnedRecordingScript where a path with spaces and
// shell metacharacters puts it, and returns the path.
func writePinnedEntire(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "First Last", "a $b `c` (d) & e")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	binary := filepath.Join(dir, "entire")
	require.NoError(t, os.WriteFile(binary, []byte(pinnedRecordingScript), 0o755))
	return binary
}

// The user-level extension with a pinned binary starts that binary, not the
// `entire` on PATH, and the escaped path survives the extension's string
// literal and sh.
func TestUserExtension_RunsThePinnedBinary(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the pinned stand-in is a shell script")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	binary := writePinnedEntire(t)
	render, err := userExtensionRenderFor(binary)
	require.NoError(t, err)
	assert.Equal(t, strings.Count(userExtensionRender(), "\n"), strings.Count(render, "\n"))

	dir := t.TempDir()
	for name, content := range map[string]string{"index.ts": render, "driver.mjs": extensionDriver} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	log := testutil.RunNodeWithHookLog(t, dir, filepath.Join(dir, "driver.mjs"), []string{filepath.Dir(sh)},
		[]string{piNestedEnvVar + "="}, filepath.Join(dir, "index.ts"), `{"instances":1,"fire":[{"event":"session_start"}]}`)
	assert.Equal(t, "pinned session_start\n", log, "only the pinned binary runs")
}

// A pinned binary is part of what the user-level extension must hold: pinning
// another makes the installed copy outdated, and rewriting it is an update.
func TestUserHooks_PinChangesTheRender(t *testing.T) {
	userPiHome(t)
	ag := &PiAgent{}
	ctx := context.Background()
	_, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, agent.SetUserHookBinary(ctx, filepath.Join(t.TempDir(), "entire")))
	assert.Equal(t, agent.UserHooksOutdated, ag.InspectUserHooks(ctx).State)
	install, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	assert.True(t, install.Updated)
	assert.Equal(t, agent.UserHooksCurrent, ag.InspectUserHooks(ctx).State)
	removed, _, err := ag.RemoveUserHooks(ctx)
	require.NoError(t, err)
	assert.True(t, removed)
}
