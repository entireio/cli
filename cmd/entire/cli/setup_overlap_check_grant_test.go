package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const overlapCheckNeedsOrigin = "--overlap-check needs an origin remote Entire recognises; use --global to turn it on in every repository"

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

// Turning the check on writes only the key the session intent list is
// fetched for, keeps an off stored under the push URL's key, and says that
// off keeps the check off here.
func TestConfigureCmd_OverlapCheckOnWritesOnlyThePrimaryKey(t *testing.T) {
	forkCheckout(t, `{"repos":{"gh/acme/trusted":{"overlap_check":false}}}`)

	out := runConfigure(t, "--overlap-check")

	assert.Equal(t, map[string]any{"overlap_check": true}, userReposEntry(t, "gh/other/project"))
	assert.Equal(t, map[string]any{"overlap_check": false}, userReposEntry(t, "gh/acme/trusted"))
	assert.Contains(t, out, "✓ Overlap check on for you in every clone and worktree of github.com/other/project (")
	assert.Contains(t, out, `Overlap check stays off here (turned off by repos["gh/acme/trusted"]`)
	assert.False(t, overlapCheckOn(t))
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
