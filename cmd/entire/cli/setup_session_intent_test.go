package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/contexts"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

func runConfigure(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runConfigureErr(t, args...)
	if err != nil {
		t.Fatalf("configure %v: %v", args, err)
	}
	return out
}

func runConfigureErr(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newSetupCmd()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), err
}

type rawSettingsLoader func(context.Context) (string, map[string]json.RawMessage, bool, error)

// rawSettings returns a settings file's keys as written, empty when the file
// is absent.
func rawSettings(t *testing.T, load rawSettingsLoader) map[string]json.RawMessage {
	t.Helper()
	_, raw, _, err := load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// rawDisable returns the disable_session_intent value as written, or "" when
// the file or key is absent.
func rawDisable(t *testing.T, load rawSettingsLoader) string {
	t.Helper()
	return string(rawSettings(t, load)["disable_session_intent"])
}

// One command turns intent off for this person: it writes the opt-out to the
// local file only, and the project file is left as it was.
func TestConfigureCmd_SessionIntentOffLocal(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	out := runConfigure(t, "--local", "--session-intent=false")

	if got := rawDisable(t, settings.LoadLocalRaw); got != "true" {
		t.Errorf("local disable_session_intent = %q, want true", got)
	}
	if got := rawDisable(t, settings.LoadProjectRaw); got != "" {
		t.Errorf("project disable_session_intent = %q, want it untouched", got)
	}
	if settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("session intent still on after opting out")
	}
	if !strings.Contains(out, "settings.local.json") {
		t.Errorf("output does not name the local file: %s", out)
	}
}

// Turning it back on locally stores a false, the most specific personal
// choice, rather than only removing the opt-out.
func TestConfigureCmd_SessionIntentOnLocalStoresFalse(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	runConfigure(t, "--local", "--session-intent=false")

	out := runConfigure(t, "--local", "--session-intent")

	if got := rawDisable(t, settings.LoadLocalRaw); got != "false" {
		t.Errorf("local disable_session_intent = %q, want false", got)
	}
	if !settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("session intent still off after turning it on")
	}
	if strings.Contains(out, "stays off") {
		t.Errorf("output says intent stays off: %s", out)
	}
}

// A team's opt-out in the project file still applies after a person turns
// intent on locally, and the command says so instead of implying it is on.
func TestConfigureCmd_SessionIntentOnLocalKeepsProjectOptOut(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "disable_session_intent": true}`)

	out := runConfigure(t, "--local", "--session-intent")

	if settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("a local turn-on overrode the project opt-out")
	}
	if !strings.Contains(out, "stays off") || !strings.Contains(out, "settings.json") {
		t.Errorf("output does not say the project keeps it off: %s", out)
	}
}

// Updating another local setting later must not drop the opt-out.
func TestConfigureCmd_SessionIntentOptOutSurvivesOtherUpdates(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	runConfigure(t, "--local", "--session-intent=false")
	runConfigure(t, "--local", "--summarize-timeout-seconds", "60")

	if got := rawDisable(t, settings.LoadLocalRaw); got != "true" {
		t.Errorf("local disable_session_intent = %q after another update, want true", got)
	}
	if settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("another configure update turned session intent back on")
	}
}

// --project is how a team turns it off for everyone.
func TestConfigureCmd_SessionIntentOffProject(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	runConfigure(t, "--project", "--session-intent=false")

	if got := rawDisable(t, settings.LoadProjectRaw); got != "true" {
		t.Errorf("project disable_session_intent = %q, want true", got)
	}
	if got := rawDisable(t, settings.LoadLocalRaw); got != "" {
		t.Errorf("local disable_session_intent = %q, want no local write", got)
	}
}

// The opt-out writes its one key and nothing else. A new local file must not
// gain "enabled": that would turn Entire on in a repository the project turned
// off, and would mark a globally enabled repository as one this person turned
// on, so its committed settings would start to apply.
func TestConfigureCmd_SessionIntentWritesOnlyItsKey(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, `{"enabled": false}`)

	runConfigure(t, "--local", "--session-intent=false")

	local := rawSettings(t, settings.LoadLocalRaw)
	if len(local) != 1 || string(local["disable_session_intent"]) != "true" {
		keys := make([]string, 0, len(local))
		for k, v := range local {
			keys = append(keys, k+"="+string(v))
		}
		t.Errorf("local settings = %v, want only disable_session_intent=true", keys)
	}
	s, err := settings.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Enabled {
		t.Error("turning session intent off turned Entire on")
	}
}

// A tracked settings.local.json is ignored, so writing the opt-out there would
// change nothing while reporting success: refuse and say why.
func TestConfigureCmd_SessionIntentRefusesTrackedLocalFile(t *testing.T) {
	dir := setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	const tracked = `{"log_level":"info"}`
	if err := os.WriteFile(EntireSettingsLocalFile, []byte(tracked), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, dir, "add", "-f", EntireSettingsLocalFile)

	_, err := runConfigureErr(t, "--local", "--session-intent=false")

	if err == nil || !strings.Contains(err.Error(), "tracked in git") {
		t.Fatalf("configure error = %v, want a refusal naming the tracked file", err)
	}
	if data, readErr := os.ReadFile(EntireSettingsLocalFile); readErr != nil || string(data) != tracked {
		t.Errorf("tracked local file changed to %q (%v)", data, readErr)
	}
	if !settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("session intent off, want the default on")
	}
}

// The intents help says how intent is turned off now that it is on by default,
// not the opt-in setting it replaced.
func TestSessionIntentsHelp_DescribesOptOut(t *testing.T) {
	t.Parallel()
	long := newSessionIntentsCmd().Long
	if strings.Contains(long, "session_intent setting is on") {
		t.Errorf("help still describes the opt-in setting: %s", long)
	}
	if !strings.Contains(long, "entire configure --session-intent=false") {
		t.Errorf("help does not say how to turn it off: %s", long)
	}
}

// sessionIntentUserRepo is a repository whose origin is gh/acme/widgets, with
// the user config directory pointed at a temp dir. It returns the repository
// root.
func sessionIntentUserRepo(t *testing.T) string {
	t.Helper()
	dir := setupTestRepo(t)
	testutil.WriteFile(t, dir, "README.md", "x")
	testutil.GitAdd(t, dir, "README.md")
	testutil.GitCommit(t, dir, "init")
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	settings.ClearOriginKeyCache()
	t.Cleanup(settings.ClearOriginKeyCache)
	writeSettings(t, testSettingsEnabled)
	return dir
}

// userSettingsJSON returns the user settings file as written, empty when it is
// absent.
func userSettingsJSON(t *testing.T) map[string]any {
	t.Helper()
	path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return map[string]any{}
	}
	return readJSONFile(t, path)
}

// userPreferences returns the user settings file's preferences block, or nil.
func userPreferences(t *testing.T) map[string]any {
	t.Helper()
	prefs, ok := userSettingsJSON(t)["preferences"].(map[string]any)
	if !ok {
		return nil
	}
	return prefs
}

// Without a scope flag the opt-out goes to this repository's entry in the user
// settings file, so it covers every worktree and clone of the repository. No
// settings file in the repository changes.
func TestConfigureCmd_SessionIntentDefaultsToRepoEntry(t *testing.T) {
	dir := sessionIntentUserRepo(t)

	out := runConfigure(t, "--session-intent=false")

	assert.Equal(t, map[string]any{"disable_session_intent": true}, userReposEntry(t, "gh/acme/widgets"))
	assert.Empty(t, rawDisable(t, settings.LoadLocalRaw), "local file written")
	assert.Empty(t, rawDisable(t, settings.LoadProjectRaw), "project file written")
	assert.Contains(t, out, "github.com/acme/widgets")
	assert.False(t, settings.IsSessionIntentEnabled(context.Background()), "intent on in this worktree")

	// A second worktree of the same repository has no local file of its
	// own, and the opt-out still applies there.
	other := filepath.Join(t.TempDir(), "other")
	testutil.RunGit(t, dir, "worktree", "add", "-b", "other", other)
	ctx := settings.WithWorktreeRoot(context.Background(), other)
	assert.False(t, settings.IsSessionIntentEnabled(ctx), "intent on in another worktree")
}

// --global turns it off in every repository, through the user settings
// file's preferences block.
func TestConfigureCmd_SessionIntentGlobal(t *testing.T) {
	sessionIntentUserRepo(t)

	out := runConfigure(t, "--global", "--session-intent=false")

	assert.Equal(t, true, userPreferences(t)["disable_session_intent"])
	assert.Nil(t, userReposEntry(t, "gh/acme/widgets"), "repos entry written")
	assert.Empty(t, rawDisable(t, settings.LoadLocalRaw), "local file written")
	assert.Contains(t, out, "every repository")
	assert.False(t, settings.IsSessionIntentEnabled(context.Background()))

	runConfigure(t, "--global", "--session-intent")

	assert.Equal(t, false, userPreferences(t)["disable_session_intent"])
	assert.True(t, settings.IsSessionIntentEnabled(context.Background()))
}

// --global writes only the user settings file, so it works before any
// repository is set up: outside git, and in a repository without Entire.
func TestConfigureCmd_SessionIntentGlobalWithoutSetUpRepository(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T)
	}{
		{name: "outside git", setup: func(t *testing.T) { setupTestDir(t) }},
		{name: "repository without Entire", setup: func(t *testing.T) { setupTestRepo(t) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setup(t)
			t.Setenv(userdirs.EnvConfigDir, t.TempDir())

			out := runConfigure(t, "--global", "--session-intent=false")

			assert.Equal(t, true, userPreferences(t)["disable_session_intent"])
			assert.Contains(t, out, "every repository")
		})
	}
}

// --context only picks the identity, so it is not another setting beside
// --global. Driven through the real root command, where the persistent flag
// lives.
func TestConfigureCmd_SessionIntentGlobalWithContext(t *testing.T) {
	sessionIntentUserRepo(t)
	seedTwoContexts(t)
	all, _, err := auth.StoredContexts()
	require.NoError(t, err)
	require.NotEmpty(t, all)
	contexts.SetFlagOverrideForTest(t, "")

	root := NewRootCmd()
	root.SetArgs([]string{"--context", all[0].Name, "configure", "--global", "--session-intent=false"})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})

	require.NoError(t, root.Execute())
	assert.Equal(t, true, userPreferences(t)["disable_session_intent"])
}

// Turning it on for one repository after turning it off everywhere stores an
// explicit false in the repository's entry, which wins over preferences.
func TestConfigureCmd_SessionIntentOnForRepoOverGlobalOff(t *testing.T) {
	sessionIntentUserRepo(t)
	runConfigure(t, "--global", "--session-intent=false")

	out := runConfigure(t, "--session-intent")

	assert.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["disable_session_intent"])
	assert.Equal(t, true, userPreferences(t)["disable_session_intent"], "global opt-out changed")
	assert.True(t, settings.IsSessionIntentEnabled(context.Background()))
	assert.NotContains(t, out, "stays off")
}

// Turning it on for this worktree wins over an opt-out in the user settings
// file, which covers every worktree.
func TestConfigureCmd_SessionIntentOnLocalOverGlobalOff(t *testing.T) {
	sessionIntentUserRepo(t)
	runConfigure(t, "--global", "--session-intent=false")

	out := runConfigure(t, "--local", "--session-intent")

	assert.Equal(t, "false", rawDisable(t, settings.LoadLocalRaw))
	assert.Equal(t, true, userPreferences(t)["disable_session_intent"], "global opt-out changed")
	assert.True(t, settings.IsSessionIntentEnabled(context.Background()))
	assert.NotContains(t, out, "stays off")
}

// When another layer still keeps intent off, turning it on says which one.
func TestConfigureCmd_SessionIntentOnNamesTheLayerKeepingItOff(t *testing.T) {
	tests := []struct {
		name    string
		project string
		local   string
		want    string
	}{
		{name: "team opt-out", project: `{"enabled": true, "disable_session_intent": true}`, want: settings.EntireSettingsFile},
		{name: "this worktree's opt-out", local: `{"disable_session_intent": true}`, want: settings.EntireSettingsLocalFile},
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

			out := runConfigure(t, "--session-intent")

			assert.False(t, settings.IsSessionIntentEnabled(context.Background()))
			assert.Contains(t, out, "stays off")
			assert.Contains(t, out, tt.want)
		})
	}
}

// The repository entry holds only the opt-out: an "enabled" there would turn
// Entire on in a repository the project turned off, and claim it.
func TestConfigureCmd_SessionIntentRepoEntryWritesOnlyItsKey(t *testing.T) {
	sessionIntentUserRepo(t)
	writeSettings(t, `{"enabled": false}`)

	runConfigure(t, "--session-intent=false")

	assert.Equal(t, map[string]any{"disable_session_intent": true}, userReposEntry(t, "gh/acme/widgets"))
	s, err := settings.Load(context.Background())
	require.NoError(t, err)
	assert.False(t, s.Enabled, "turning session intent off turned Entire on")
}

// --global is a scope for --session-intent alone, and only one scope applies.
func TestConfigureCmd_SessionIntentGlobalRefusals(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "with --local", args: []string{"--global", "--local", "--session-intent=false"}},
		{name: "with --project", args: []string{"--global", "--project", "--session-intent=false"}},
		{name: "without --session-intent", args: []string{"--global", "--telemetry=false"}},
		{name: "alone", args: []string{"--global"}},
		{name: "with another setting", args: []string{"--global", "--session-intent=false", "--telemetry=false"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessionIntentUserRepo(t)

			_, err := runConfigureErr(t, tt.args...)

			require.Error(t, err)
			assert.Empty(t, userSettingsJSON(t), "user settings written")
			assert.NotContains(t, rawSettings(t, settings.LoadProjectRaw), "telemetry", "project settings written")
			assert.NotContains(t, rawSettings(t, settings.LoadLocalRaw), "telemetry", "local settings written")
		})
	}
}

// A path entry for this clone already matching the repository must not stop
// the opt-out from reaching other clones: it also goes under the origin.
func TestConfigureCmd_SessionIntentReachesOtherClones(t *testing.T) {
	dir := sessionIntentUserRepo(t)
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName),
		[]byte(`{"repos":{`+strconv.Quote(resolved)+`:{"telemetry":true}}}`), 0o600))
	settings.ClearOriginKeyCache()

	runConfigure(t, "--session-intent=false")

	assert.Equal(t, true, userReposEntry(t, "gh/acme/widgets")["disable_session_intent"])
	other := t.TempDir()
	testutil.InitRepo(t, other)
	testutil.RunGit(t, other, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	settings.ClearOriginKeyCache()
	assert.False(t, settings.IsSessionIntentEnabled(settings.WithWorktreeRoot(context.Background(), other)), "intent on in another clone")
}

// Turning it off says so when a more specific choice keeps it on here.
func TestConfigureCmd_SessionIntentOffNamesTheLayerKeepingItOn(t *testing.T) {
	sessionIntentUserRepo(t)
	runConfigure(t, "--session-intent")

	out := runConfigure(t, "--global", "--session-intent=false")

	assert.True(t, settings.IsSessionIntentEnabled(context.Background()))
	assert.Contains(t, out, "stays on here")
	assert.Contains(t, out, `repos["gh/acme/widgets"]`)
}

// A local false is a choice that turns intent on over a user-wide opt-out, so
// an unrelated local write must keep it.
func TestConfigureCmd_LocalOptInSurvivesOtherUpdates(t *testing.T) {
	sessionIntentUserRepo(t)
	runConfigure(t, "--global", "--session-intent=false")
	runConfigure(t, "--local", "--session-intent")
	require.True(t, settings.IsSessionIntentEnabled(context.Background()), "premise")

	runConfigure(t, "--local", "--summarize-timeout-seconds", "60")

	assert.Equal(t, "false", rawDisable(t, settings.LoadLocalRaw))
	assert.True(t, settings.IsSessionIntentEnabled(context.Background()))
}

// "--session-intent false" sets the flag to true and leaves "false" as an
// argument. Configure refuses the argument rather than turning intent on.
func TestConfigureCmd_SessionIntentRefusesSeparatedValue(t *testing.T) {
	sessionIntentUserRepo(t)
	runConfigure(t, "--global", "--session-intent=false")

	_, err := runConfigureErr(t, "--global", "--session-intent", "false")

	require.ErrorContains(t, err, "--session-intent=false")
	assert.Equal(t, true, userPreferences(t)["disable_session_intent"], "global opt-out changed")
	assert.False(t, settings.IsSessionIntentEnabled(context.Background()))
}

// --local and --project name different files; configure refuses the pair
// before writing either.
func TestConfigureCmd_SessionIntentRefusesLocalAndProject(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	_, err := runConfigureErr(t, "--local", "--project", "--session-intent=false")

	require.Error(t, err)
	assert.Empty(t, rawDisable(t, settings.LoadLocalRaw), "local file written")
	assert.Empty(t, rawDisable(t, settings.LoadProjectRaw), "project file written")
}

// The settings decoder reads the key in any case, so turning intent on in a
// file removes every spelling of it.
func TestConfigureCmd_SessionIntentOnRemovesCaseVariant(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "DISABLE_SESSION_INTENT": true}`)
	require.False(t, settings.IsSessionIntentEnabled(context.Background()), "premise")

	runConfigure(t, "--project", "--session-intent")

	assert.True(t, settings.IsSessionIntentEnabled(context.Background()))
	assert.NotContains(t, rawSettings(t, settings.LoadProjectRaw), "DISABLE_SESSION_INTENT")
}

// Every spelling of the opt-out counts when read, so turning intent on in the
// user settings file replaces each of them, in preferences and in a repos
// entry alike.
func TestConfigureCmd_SessionIntentOnReplacesUserCaseVariant(t *testing.T) {
	tests := []struct {
		name string
		file string
		args []string
	}{
		{name: "preferences", file: `{"preferences":{"DISABLE_SESSION_INTENT":true}}`, args: []string{"--global", "--session-intent"}},
		{name: "repos entry", file: `{"repos":{"gh/acme/widgets":{"Disable_Session_Intent":true}}}`, args: []string{"--session-intent"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessionIntentUserRepo(t)
			path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
			require.NoError(t, os.WriteFile(path, []byte(tt.file), 0o600))
			settings.ClearOriginKeyCache()
			require.False(t, settings.IsSessionIntentEnabled(context.Background()), "premise")

			runConfigure(t, tt.args...)

			assert.True(t, settings.IsSessionIntentEnabled(context.Background()))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, strings.ToLower(string(data)), `"disable_session_intent":true`)
		})
	}
}
