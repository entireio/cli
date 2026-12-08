package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/settings"
)

func runConfigure(t *testing.T, args ...string) string {
	t.Helper()
	cmd := newSetupCmd()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("configure %v: %v", args, err)
	}
	return stdout.String()
}

// rawSessionIntent returns the session_intent value as written in file, or ""
// when the file or key is absent.
func rawSessionIntent(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	return string(raw["session_intent"])
}

// One command turns intent off for this person: it writes an explicit false
// to the local file only, and the project file is left as it was.
func TestConfigureCmd_SessionIntentOffLocal(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	out := runConfigure(t, "--local", "--session-intent=false")

	if got := rawSessionIntent(t, EntireSettingsLocalFile); got != "false" {
		t.Errorf("local session_intent = %q, want false", got)
	}
	if got := rawSessionIntent(t, EntireSettingsFile); got != "" {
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

	if got := rawSessionIntent(t, EntireSettingsLocalFile); got != "true" {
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

	if got := rawSessionIntent(t, EntireSettingsLocalFile); got != "false" {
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

	if got := rawSessionIntent(t, EntireSettingsFile); got != "false" {
		t.Errorf("project session_intent = %q, want false", got)
	}
	if got := rawSessionIntent(t, EntireSettingsLocalFile); got != "" {
		t.Errorf("local session_intent = %q, want no local write", got)
	}
}
