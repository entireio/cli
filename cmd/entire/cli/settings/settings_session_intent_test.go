package settings

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// session_intent can be turned on by either layer, and the local layer can
// turn off what the project layer turned on.
func TestLoad_SessionIntentMergesFromEitherLayer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		project string
		local   string // empty: no local file
		want    bool
	}{
		{"off by default", `{"enabled":true}`, "", false},
		{"project only", `{"enabled":true,"session_intent":true}`, "", true},
		{"local only", `{"enabled":true}`, `{"session_intent":true}`, true},
		{"local turns project off", `{"enabled":true,"session_intent":true}`, `{"session_intent":false}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.InitRepo(t, root)
			entireDir := filepath.Join(root, ".entire")
			if err := os.MkdirAll(entireDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(tt.project), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.local != "" {
				if err := os.WriteFile(filepath.Join(entireDir, "settings.local.json"), []byte(tt.local), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			ctx := WithWorktreeRoot(context.Background(), root)
			got, err := Load(ctx)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got.SessionIntent != tt.want {
				t.Errorf("SessionIntent = %v, want %v", got.SessionIntent, tt.want)
			}
			if IsSessionIntentEnabled(ctx) != tt.want {
				t.Errorf("IsSessionIntentEnabled = %v, want %v", !tt.want, tt.want)
			}
		})
	}
}
