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

// rawSessionIntent returns the session_intent value as written, or "" when
// the file or key is absent.
func rawSessionIntent(t *testing.T, load rawSettingsLoader) string {
	t.Helper()
	return string(rawSettings(t, load)["session_intent"])
}

// One command turns intent off for this person: it writes an explicit false
// to the local file only, and the project file is left as it was.
func TestConfigureCmd_SessionIntentOffLocal(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	out := runConfigure(t, "--local", "--session-intent=false")

	if got := rawSessionIntent(t, settings.LoadLocalRaw); got != "false" {
		t.Errorf("local session_intent = %q, want false", got)
	}
	if got := rawSessionIntent(t, settings.LoadProjectRaw); got != "" {
		t.Errorf("project session_intent = %q, want it untouched", got)
	}
	if settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("session intent still on after opting out")
	}
	if !strings.Contains(out, "settings.local.json") {
		t.Errorf("output does not name the local file: %s", out)
	}
}

// Turning it back on writes an explicit true, which also beats a project off.
func TestConfigureCmd_SessionIntentOnLocalBeatsProjectOff(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "session_intent": false}`)

	runConfigure(t, "--local", "--session-intent")

	if got := rawSessionIntent(t, settings.LoadLocalRaw); got != "true" {
		t.Errorf("local session_intent = %q, want true", got)
	}
	if !settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("local on did not beat project off")
	}
}

// Updating another local setting later must not drop the opt-out.
func TestConfigureCmd_SessionIntentOptOutSurvivesOtherUpdates(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	runConfigure(t, "--local", "--session-intent=false")
	runConfigure(t, "--local", "--summarize-timeout-seconds", "60")

	if got := rawSessionIntent(t, settings.LoadLocalRaw); got != "false" {
		t.Errorf("local session_intent = %q after another update, want false", got)
	}
	if settings.IsSessionIntentEnabled(context.Background()) {
		t.Error("another configure update turned session intent back on")
	}
}

// Without --local the flag goes where configure writes by default, the project
// file, which is how a team turns it off for everyone.
func TestConfigureCmd_SessionIntentOffProject(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	runConfigure(t, "--session-intent=false")

	if got := rawSessionIntent(t, settings.LoadProjectRaw); got != "false" {
		t.Errorf("project session_intent = %q, want false", got)
	}
	if got := rawSessionIntent(t, settings.LoadLocalRaw); got != "" {
		t.Errorf("local session_intent = %q, want no local write", got)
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
	if len(local) != 1 || string(local["session_intent"]) != "false" {
		keys := make([]string, 0, len(local))
		for k, v := range local {
			keys = append(keys, k+"="+string(v))
		}
		t.Errorf("local settings = %v, want only session_intent=false", keys)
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
