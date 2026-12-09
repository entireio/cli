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

// A settings file is one JSON value. Anything after it makes the file
// unreadable, so session intent falls back to off rather than honoring only
// the first value.
func TestLoad_RefusesContentAfterFirstJSONValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		project string
		local   string // empty: no local file
	}{
		{"project second object", `{"enabled":true,"session_intent":true}` + "\n" + `{"session_intent":false}`, ""},
		{"project trailing garbage", `{"enabled":true,"session_intent":true}x`, ""},
		{"local second object", `{"enabled":true}`, `{"session_intent":true}` + "\n" + `{"session_intent":false}`},
		{"local trailing garbage", `{"enabled":true}`, `{"session_intent":true}}`},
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
			if _, err := Load(ctx); err == nil {
				t.Fatal("Load succeeded, want an error for content after the first JSON value")
			}
			if IsSessionIntentEnabled(ctx) {
				t.Error("IsSessionIntentEnabled = true, want false for an unreadable settings file")
			}
		})
	}
}

// entire status reads each file on its own through LoadFromFile, and the
// pre-push discoverability check parses committed bytes through LoadFromBytes.
func TestLoadFromFileAndBytes_RefuseContentAfterFirstJSONValue(t *testing.T) {
	t.Parallel()

	for _, content := range []string{
		`{"session_intent":true}` + "\n" + `{"session_intent":false}`,
		`{"session_intent":true}x`,
	} {
		if _, err := LoadFromBytes([]byte(content)); err == nil {
			t.Errorf("LoadFromBytes(%q) succeeded, want an error", content)
		}
		path := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFromFile(path); err == nil {
			t.Errorf("LoadFromFile(%q) succeeded, want an error", content)
		}
	}
}

// Trailing whitespace is not a second value: files Entire writes end in a
// newline, and hand edits often leave blank lines.
func TestLoad_AcceptsTrailingWhitespace(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	testutil.InitRepo(t, root)
	entireDir := filepath.Join(root, ".entire")
	if err := os.MkdirAll(entireDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte("{\"enabled\":true}\n\n  \t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entireDir, "settings.local.json"), []byte("{\"session_intent\":true}\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := WithWorktreeRoot(context.Background(), root)
	got, err := Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !got.SessionIntent {
		t.Error("SessionIntent = false, want true")
	}
	if _, err := LoadFromBytes([]byte("{\"enabled\":true}\n")); err != nil {
		t.Errorf("LoadFromBytes with trailing newline: %v", err)
	}
}
