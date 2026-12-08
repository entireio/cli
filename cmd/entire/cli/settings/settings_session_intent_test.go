package settings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// session_intent is on unless a layer turns it off, and a person's local
// choice wins over the project's in either direction.
func TestLoad_SessionIntentDefaultsOnAndLocalWins(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		project string
		local   string // empty: no local file
		want    bool
	}{
		{"on when no layer sets it", `{"enabled":true}`, "", true},
		{"project on", `{"enabled":true,"session_intent":true}`, "", true},
		{"project off", `{"enabled":true,"session_intent":false}`, "", false},
		{"local on, project silent", `{"enabled":true}`, `{"session_intent":true}`, true},
		{"local off, project silent", `{"enabled":true}`, `{"session_intent":false}`, false},
		{"local off beats project on", `{"enabled":true,"session_intent":true}`, `{"session_intent":false}`, false},
		{"local on beats project off", `{"enabled":true,"session_intent":false}`, `{"session_intent":true}`, true},
		{"local silent keeps project off", `{"enabled":true,"session_intent":false}`, `{"log_level":"debug"}`, false},
		{"null in project is unset", `{"enabled":true,"session_intent":null}`, "", true},
		{"null in local is unset", `{"enabled":true,"session_intent":false}`, `{"session_intent":null}`, false},
		{"null in local over silent project", `{"enabled":true}`, `{"session_intent":null}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := sessionIntentRepo(t, tt.project, tt.local)

			ctx := WithWorktreeRoot(context.Background(), root)
			got, err := Load(ctx)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got.IsSessionIntentEnabled() != tt.want {
				t.Errorf("IsSessionIntentEnabled() = %v, want %v", got.IsSessionIntentEnabled(), tt.want)
			}
			if IsSessionIntentEnabled(ctx) != tt.want {
				t.Errorf("IsSessionIntentEnabled(ctx) = %v, want %v", !tt.want, tt.want)
			}
		})
	}
}

// A tracked settings.local.json is not a person's own choice: its opt-out is
// ignored like the rest of that layer, so intent stays at the default.
func TestLoad_SessionIntentTrackedLocalOptOutIgnored(t *testing.T) {
	t.Parallel()
	root := sessionIntentRepo(t, `{"enabled":true}`, `{"session_intent":false}`)
	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)

	if !IsSessionIntentEnabled(WithWorktreeRoot(context.Background(), root)) {
		t.Error("a tracked local file turned session intent off")
	}
}

// When settings cannot be read, the person's opt-out cannot be read either, so
// no agent is asked for an intent.
func TestIsSessionIntentEnabled_OffWhenSettingsUnreadable(t *testing.T) {
	t.Parallel()
	root := sessionIntentRepo(t, `{"enabled":true,`, "")

	if IsSessionIntentEnabled(WithWorktreeRoot(context.Background(), root)) {
		t.Error("session intent on with unreadable settings")
	}
}

// An explicit false must survive a load and save of one settings file, which
// is how configure updates every other key; a dropped false would turn intent
// back on.
func TestSessionIntent_ExplicitFalseSurvivesRoundTrip(t *testing.T) {
	t.Parallel()
	s, err := LoadFromBytes([]byte(`{"session_intent":false}`))
	if err != nil {
		t.Fatalf("LoadFromBytes: %v", err)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got := string(raw["session_intent"]); got != "false" {
		t.Errorf("session_intent after round trip = %q, want false; settings: %s", got, data)
	}
}

func sessionIntentRepo(t *testing.T, project, local string) string {
	t.Helper()
	root := t.TempDir()
	testutil.InitRepo(t, root)
	entireDir := filepath.Join(root, ".entire")
	if err := os.MkdirAll(entireDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(project), 0o600); err != nil {
		t.Fatal(err)
	}
	if local != "" {
		if err := os.WriteFile(filepath.Join(entireDir, "settings.local.json"), []byte(local), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
