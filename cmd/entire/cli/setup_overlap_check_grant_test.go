package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const overlapCheckNeedsOrigin = "--overlap-check needs an origin on GitHub or Entire ("

// forkCheckout makes origin fetch from one repository and push to another,
// with the user settings file holding user.
func forkCheckout(t *testing.T, user string) {
	t.Helper()
	dir := sessionIntentUserRepo(t)
	testutil.RunGit(t, dir, "remote", "set-url", "origin", "https://github.com/other/project.git")
	testutil.RunGit(t, dir, "remote", "set-url", "--push", "origin", "https://github.com/acme/trusted.git")
	settings.ClearOriginKeyCache()
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName), []byte(user), 0o600))
}

// Turning the check on writes true only under the key the session intent list
// is fetched for, and removes an off stored under another key that names this
// repository (here the push URL's), which could never be overwritten with
// true. A true under that other key is never written.
func TestConfigureCmd_OverlapCheckOnWritesOnlyThePrimaryKey(t *testing.T) {
	forkCheckout(t, `{"repos":{"gh/acme/trusted":{"overlap_check":false,"log_level":"debug"}}}`)

	out := runConfigure(t, "--overlap-check")

	assert.Equal(t, map[string]any{"overlap_check": true}, userReposEntry(t, "gh/other/project"))
	assert.Equal(t, map[string]any{"log_level": "debug"}, userReposEntry(t, "gh/acme/trusted"), "the off is removed, the rest of the entry kept")
	assert.Contains(t, out, "✓ Overlap check on for you in every clone and worktree of github.com/other/project (")
	assert.NotContains(t, out, "stays off")
	assert.True(t, overlapCheckOn(t))
}

// Off, then on, then off again, then on again ends on: the offs written into
// every matching entry (a path entry too) do not outlive a later on.
func TestConfigureCmd_OverlapCheckOffThenOnRoundTrip(t *testing.T) {
	dir := sessionIntentUserRepo(t)
	pathKey, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName),
		[]byte(`{"repos":{`+strconv.Quote(pathKey)+`:{"enabled":true}}}`), 0o600))
	settings.ClearOriginKeyCache()

	runConfigure(t, "--overlap-check=false")
	require.Equal(t, false, userReposEntry(t, pathKey)["overlap_check"], "off is written into the path entry too")
	require.False(t, overlapCheckOn(t))

	out := runConfigure(t, "--overlap-check")
	assert.NotContains(t, out, "stays off")
	assert.True(t, overlapCheckOn(t))
	assert.Equal(t, map[string]any{"enabled": true}, userReposEntry(t, pathKey))

	runConfigure(t, "--overlap-check=false")
	require.False(t, overlapCheckOn(t))
	runConfigure(t, "--overlap-check")
	assert.True(t, overlapCheckOn(t))
}

// Turning it off still writes every key that names this repository.
func TestConfigureCmd_OverlapCheckOffWritesEveryMatchingKey(t *testing.T) {
	forkCheckout(t, `{"repos":{"gh/acme/trusted":{"overlap_check":true}}}`)

	out := runConfigure(t, "--overlap-check=false")

	assert.Equal(t, map[string]any{"overlap_check": false}, userReposEntry(t, "gh/other/project"))
	assert.Equal(t, map[string]any{"overlap_check": false}, userReposEntry(t, "gh/acme/trusted"))
	assert.Contains(t, out, "✓ Overlap check off for you")
}

// Without an origin Entire recognises there is no key that may turn the check
// on, so configure refuses and writes nothing; --global still works.
func TestConfigureCmd_OverlapCheckOnNeedsARecognisedOrigin(t *testing.T) {
	tests := map[string]func(t *testing.T, dir string){
		"no origin": func(t *testing.T, dir string) {
			t.Helper()
			testutil.RunGit(t, dir, "remote", "remove", "origin")
		},
		"origin not recognised": func(t *testing.T, dir string) {
			t.Helper()
			testutil.RunGit(t, dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "mirror.git"))
		},
		// A forge Entire does not host has a repos key, but the check could
		// never list its session intents.
		"origin on another forge": func(t *testing.T, dir string) {
			t.Helper()
			testutil.RunGit(t, dir, "remote", "set-url", "origin", "https://gitlab.com/acme/widgets.git")
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			dir := sessionIntentUserRepo(t)
			setup(t, dir)
			settings.ClearOriginKeyCache()

			_, err := runConfigureErr(t, "--overlap-check")

			require.ErrorContains(t, err, overlapCheckNeedsOrigin)
			assert.Empty(t, userSettingsJSON(t), "user settings written")
			assert.Empty(t, rawOverlap(t, settings.LoadLocalRaw), "local file written")
			assert.Empty(t, rawOverlap(t, settings.LoadProjectRaw), "project file written")

			out := runConfigure(t, "--global", "--overlap-check")

			assert.Equal(t, true, userPreferences(t)["overlap_check"])
			assert.Contains(t, out, "every repository")
			assert.True(t, overlapCheckOn(t))
		})
	}
}
