package settings

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// Session intent is on unless a layer sets disable_session_intent, and the
// local file wins over the project's.
func TestLoad_SessionIntentDefaultsOnAndLocalWins(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		project string
		local   string // empty: no local file
		want    bool
	}{
		{"on when no layer sets it", `{"enabled":true}`, "", true},
		{"project disables", `{"enabled":true,"disable_session_intent":true}`, "", false},
		{"project explicitly not disabled", `{"enabled":true,"disable_session_intent":false}`, "", true},
		{"local disables, project silent", `{"enabled":true}`, `{"disable_session_intent":true}`, false},
		{"local disables over project", `{"enabled":true,"disable_session_intent":false}`, `{"disable_session_intent":true}`, false},
		{"local silent keeps project off", `{"enabled":true,"disable_session_intent":true}`, `{"log_level":"debug"}`, false},
		// session_intent was the opt-in key in nightlies before intent was on by
		// default, and its docs put it in the committed file. The strict loader
		// must still load files that have it; it no longer means anything.
		{"retired session_intent in project loads", `{"enabled":true,"session_intent":true}`, "", true},
		{"retired session_intent in local loads", `{"enabled":true}`, `{"session_intent":false}`, true},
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
	root := sessionIntentRepo(t, `{"enabled":true}`, `{"disable_session_intent":true}`)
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
