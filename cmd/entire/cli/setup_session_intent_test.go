package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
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

// Turning it back on removes the opt-out rather than storing a false, so no
// later save can drop it.
func TestConfigureCmd_SessionIntentOnRemovesLocalOptOut(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	runConfigure(t, "--local", "--session-intent=false")

	out := runConfigure(t, "--local", "--session-intent")

	if _, ok := rawSettings(t, settings.LoadLocalRaw)["disable_session_intent"]; ok {
		t.Error("local file still has disable_session_intent")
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

// The opt-out is a personal choice, so without --local or --project it goes to
// the local file even when the project file exists. Writing the committed file
// by accident would turn intent off for the whole team and, once committed,
// stop older releases from loading the team's settings.
func TestConfigureCmd_SessionIntentDefaultsToLocal(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	runConfigure(t, "--session-intent=false")

	if got := rawDisable(t, settings.LoadLocalRaw); got != "true" {
		t.Errorf("local disable_session_intent = %q, want true", got)
	}
	if got := rawDisable(t, settings.LoadProjectRaw); got != "" {
		t.Errorf("project disable_session_intent = %q, want no project write", got)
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

// Turning intent on also clears a retired "session_intent": false, which
// would otherwise keep it off.
func TestConfigureCmd_SessionIntentOnClearsRetiredOptOut(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	if err := os.WriteFile(EntireSettingsLocalFile, []byte(`{"session_intent": false}`), 0o644); err != nil {
		t.Fatal(err)
	}

	runConfigure(t, "--local", "--session-intent")

	if !settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("session intent still off after turning it on")
	}
}

// A retired opt-out is read as disabled, but saving the file for another flag
// must not write disable_session_intent into it: the key would reach a
// committed file that older releases refuse to load.
func TestConfigureCmd_RetiredOptOutSurvivesOtherSavesUnchanged(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "session_intent": false}`)

	runConfigure(t, "--project", "--summarize-timeout-seconds", "60")

	project := rawSettings(t, settings.LoadProjectRaw)
	if _, ok := project["disable_session_intent"]; ok {
		t.Errorf("project file gained disable_session_intent: %s", project["disable_session_intent"])
	}
	if string(project["session_intent"]) != "false" {
		t.Errorf("project session_intent = %q, want the retired false kept", project["session_intent"])
	}
	if settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("retired opt-out stopped counting after another save")
	}
}
