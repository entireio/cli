package cli

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// rawOverlap returns a settings file's overlap_check as written, "" when the
// file or key is absent.
func rawOverlap(t *testing.T, load rawSettingsLoader) string {
	t.Helper()
	return string(rawSettings(t, load)[settings.UserPreferenceOverlapCheck])
}

func overlapCheckOn(t *testing.T) bool {
	t.Helper()
	return settings.IsOverlapCheckEnabled(context.Background())
}

// Without a scope flag the choice goes to this repository's entry in the user
// settings file, for every clone and worktree; no repository file changes.
func TestConfigureCmd_OverlapCheckDefaultsToRepoEntry(t *testing.T) {
	sessionIntentUserRepo(t)

	out := runConfigure(t, "--overlap-check")

	assert.Equal(t, map[string]any{"overlap_check": true}, userReposEntry(t, "gh/acme/widgets"))
	assert.Empty(t, rawOverlap(t, settings.LoadLocalRaw), "local file written")
	assert.Empty(t, rawOverlap(t, settings.LoadProjectRaw), "project file written")
	assert.Contains(t, out, "✓ Overlap check on for you in every clone and worktree of github.com/acme/widgets (")
	assert.True(t, overlapCheckOn(t))

	out = runConfigure(t, "--overlap-check=false")

	assert.Equal(t, map[string]any{"overlap_check": false}, userReposEntry(t, "gh/acme/widgets"))
	assert.Contains(t, out, "✓ Overlap check off for you in every clone and worktree of github.com/acme/widgets (")
	assert.False(t, overlapCheckOn(t))
}

// --global writes the preferences block, for every repository, and needs no
// repository at all.
func TestConfigureCmd_OverlapCheckGlobal(t *testing.T) {
	sessionIntentUserRepo(t)

	out := runConfigure(t, "--global", "--overlap-check")

	assert.Equal(t, true, userPreferences(t)["overlap_check"])
	assert.Nil(t, userReposEntry(t, "gh/acme/widgets"), "repos entry written")
	assert.Contains(t, out, "✓ Overlap check on for you in every repository (")
	assert.True(t, overlapCheckOn(t))

	runConfigure(t, "--global", "--overlap-check=false")

	assert.Equal(t, false, userPreferences(t)["overlap_check"])
	assert.False(t, overlapCheckOn(t))
}

func TestConfigureCmd_OverlapCheckGlobalOutsideGit(t *testing.T) {
	setupTestDir(t)
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())

	out := runConfigure(t, "--global", "--overlap-check")

	assert.Equal(t, true, userPreferences(t)["overlap_check"])
	assert.Contains(t, out, "every repository")
}

// The repository's files can only turn the check off, so turning it on there
// removes that file's off rather than writing true: it lifts the off it wrote
// earlier and grants nothing.
func TestConfigureCmd_OverlapCheckOnInRepoFilesRemovesTheOff(t *testing.T) {
	for _, scope := range []string{"--local", "--project"} {
		t.Run(scope, func(t *testing.T) {
			sessionIntentUserRepo(t)
			runConfigure(t, "--overlap-check")
			require.True(t, overlapCheckOn(t))

			runConfigure(t, scope, "--overlap-check=false")
			require.False(t, overlapCheckOn(t))

			out := runConfigure(t, scope, "--overlap-check")

			assert.Empty(t, rawOverlap(t, settings.LoadLocalRaw), "no overlap_check left in the local file")
			assert.Empty(t, rawOverlap(t, settings.LoadProjectRaw), "no overlap_check left in the project file")
			assert.NotContains(t, out, "stays off")
			assert.True(t, overlapCheckOn(t), "the user settings' on applies again")
		})
	}
}

// Turning it on in a repository file never turns the check on by itself:
// only the person's own user settings can.
func TestConfigureCmd_OverlapCheckOnInRepoFilesGrantsNothing(t *testing.T) {
	for _, scope := range []string{"--local", "--project"} {
		t.Run(scope, func(t *testing.T) {
			sessionIntentUserRepo(t)

			out := runConfigure(t, scope, "--overlap-check")

			assert.Empty(t, rawOverlap(t, settings.LoadLocalRaw), "local file holds no overlap_check")
			assert.Empty(t, rawOverlap(t, settings.LoadProjectRaw), "project file holds no overlap_check")
			assert.Contains(t, out, "Overlap check stays off here")
			assert.False(t, overlapCheckOn(t))
		})
	}
}

// Turning it off in a repository file writes that one key and nothing else;
// a typed save would also write "enabled".
func TestConfigureCmd_OverlapCheckOffInRepoFilesWritesOnlyItsKey(t *testing.T) {
	t.Run("--local", func(t *testing.T) {
		sessionIntentUserRepo(t)
		writeSettings(t, `{"enabled": false}`)

		runConfigure(t, "--local", "--overlap-check=false")

		local := rawSettings(t, settings.LoadLocalRaw)
		assert.Len(t, local, 1)
		assert.Equal(t, "false", string(local[settings.UserPreferenceOverlapCheck]))
		project, err := os.ReadFile(settings.EntireSettingsFile)
		require.NoError(t, err)
		assert.JSONEq(t, `{"enabled": false}`, string(project))
	})
	t.Run("--project", func(t *testing.T) {
		sessionIntentUserRepo(t)
		writeSettings(t, `{"enabled": true, "Overlap_Check": true}`)

		runConfigure(t, "--project", "--overlap-check=false")

		project := rawSettings(t, settings.LoadProjectRaw)
		assert.Len(t, project, 2)
		assert.Equal(t, "true", string(project["enabled"]))
		assert.Equal(t, "false", string(project[settings.UserPreferenceOverlapCheck]))
		assert.Empty(t, rawOverlap(t, settings.LoadLocalRaw), "local file written")
	})
}

// A repository file's off wins over the person's on, and the command says
// which file keeps it off.
func TestConfigureCmd_OverlapCheckOnReportsWhatKeepsItOff(t *testing.T) {
	tests := []struct {
		name    string
		project string
		local   string
		want    string
	}{
		{name: "team off", project: `{"enabled": true, "overlap_check": false}`, want: "Overlap check stays off here (turned off by " + settings.EntireSettingsFile + ")."},
		{name: "this worktree's off", local: `{"overlap_check": false}`, want: "Overlap check stays off here (turned off by " + settings.EntireSettingsLocalFile + ")."},
		{name: "session intent off", project: `{"enabled": true, "disable_session_intent": true}`, want: "Overlap check needs session intent, which is off here (turned off by " + settings.EntireSettingsFile + ")."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessionIntentUserRepo(t)
			if tt.project != "" {
				writeSettings(t, tt.project)
			}
			if tt.local != "" {
				writeLocalSettings(t, tt.local)
			}

			out := runConfigure(t, "--overlap-check")

			assert.False(t, overlapCheckOn(t))
			assert.Contains(t, out, tt.want)
		})
	}
}

// Turning it off says so when a more specific choice keeps it on here.
func TestConfigureCmd_OverlapCheckOffReportsWhatKeepsItOn(t *testing.T) {
	sessionIntentUserRepo(t)
	runConfigure(t, "--overlap-check")

	out := runConfigure(t, "--global", "--overlap-check=false")

	assert.True(t, overlapCheckOn(t))
	assert.Contains(t, out, `Overlap check stays on here (turned on by repos["gh/acme/widgets"]`)
}

// Turning it off for everyone says nothing about it staying on when session
// intent keeps it from running anyway.
func TestConfigureCmd_OverlapCheckOffWithSessionIntentOff(t *testing.T) {
	sessionIntentUserRepo(t)
	runConfigure(t, "--overlap-check")
	writeSettings(t, `{"enabled": true, "disable_session_intent": true}`)

	out := runConfigure(t, "--global", "--overlap-check=false")

	assert.False(t, overlapCheckOn(t))
	assert.NotContains(t, out, "stays on")
}

// A repository settings file holding only JSON null reads as an empty object,
// so a write to it stores its one key rather than failing.
func TestConfigureCmd_PersonalSettingOffInNullRepoFile(t *testing.T) {
	for _, scope := range []string{"--local", "--project"} {
		for flag, key := range map[string]string{
			"--overlap-check=false":  settings.UserPreferenceOverlapCheck,
			"--session-intent=false": settings.UserPreferenceDisableSessionIntent,
		} {
			t.Run(scope+" "+flag, func(t *testing.T) {
				sessionIntentUserRepo(t)
				load := settings.LoadProjectRaw
				if scope == "--local" {
					load = settings.LoadLocalRaw
					writeLocalSettings(t, "null")
				} else {
					writeSettings(t, "null")
				}

				_, err := runConfigureErr(t, scope, flag)

				require.NoError(t, err)
				assert.Len(t, rawSettings(t, load), 1)
				assert.NotEmpty(t, string(rawSettings(t, load)[key]))
			})
		}
	}
}

// Both personal flags apply in one run, in either scope.
func TestConfigureCmd_SessionIntentAndOverlapCheckTogether(t *testing.T) {
	t.Run("repository", func(t *testing.T) {
		sessionIntentUserRepo(t)

		out := runConfigure(t, "--session-intent=false", "--overlap-check")

		assert.Equal(t, map[string]any{"disable_session_intent": true, "overlap_check": true}, userReposEntry(t, "gh/acme/widgets"))
		assert.Contains(t, out, "Session intent off")
		assert.Contains(t, out, "Overlap check on")
		assert.Contains(t, out, "Overlap check needs session intent")
	})
	t.Run("--global", func(t *testing.T) {
		sessionIntentUserRepo(t)

		runConfigure(t, "--global", "--session-intent", "--overlap-check")

		assert.Equal(t, map[string]any{"disable_session_intent": false, "overlap_check": true}, userPreferences(t))
		assert.True(t, overlapCheckOn(t))
	})
}

// --global applies to the two personal settings and nothing else.
func TestConfigureCmd_GlobalRefusals(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "alone", args: []string{"--global"}, want: "--session-intent and --overlap-check"},
		{name: "with another setting", args: []string{"--global", "--telemetry=false"}, want: "--session-intent and --overlap-check"},
		{name: "overlap check with another setting", args: []string{"--global", "--overlap-check", "--telemetry=false"}, want: "--telemetry"},
		{name: "overlap check with --local", args: []string{"--global", "--local", "--overlap-check=false"}, want: "--local"},
		{name: "--local and --project", args: []string{"--local", "--project", "--overlap-check=false"}, want: "--local"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessionIntentUserRepo(t)

			_, err := runConfigureErr(t, tt.args...)

			require.ErrorContains(t, err, tt.want)
			assert.Empty(t, userSettingsJSON(t), "user settings written")
			assert.Empty(t, rawOverlap(t, settings.LoadLocalRaw), "local file written")
			assert.Empty(t, rawOverlap(t, settings.LoadProjectRaw), "project file written")
		})
	}
}

// "--overlap-check false" sets the flag to true and leaves "false" as an
// argument; configure refuses it rather than turning the check on.
func TestConfigureCmd_OverlapCheckRefusesSeparatedValue(t *testing.T) {
	sessionIntentUserRepo(t)

	_, err := runConfigureErr(t, "--overlap-check", "false")

	require.ErrorContains(t, err, `unexpected argument "false"`)
	assert.Empty(t, userSettingsJSON(t), "user settings written")
}

// Changing another setting in a repository file keeps that file's
// overlap_check off when the key is repeated: decoding keeps only the last
// occurrence, which alone would turn the false the reader honors into a true.
func TestConfigureCmd_OtherSettingKeepsRepeatedOverlapCheckOff(t *testing.T) {
	tests := map[string]struct {
		scope string
		write func(t *testing.T, content string)
		load  rawSettingsLoader
	}{
		"--project": {"--project", writeSettings, settings.LoadProjectRaw},
		"--local":   {"--local", writeLocalSettings, settings.LoadLocalRaw},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			sessionIntentUserRepo(t)
			runConfigure(t, "--overlap-check")
			tt.write(t, `{"enabled": true, "overlap_check": false, "overlap_check": true}`)
			require.False(t, overlapCheckOn(t), "the repeated key's false keeps it off")

			runConfigure(t, tt.scope, "--session-intent")

			assert.Equal(t, "false", rawOverlap(t, tt.load))
			assert.False(t, overlapCheckOn(t), "on after an unrelated write")
		})
	}
}
