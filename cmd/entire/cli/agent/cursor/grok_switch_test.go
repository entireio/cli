package cursor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSwitchedToGrok(t *testing.T) {
	const active = `{"schema":1,"state":"active","grokHost":{"grokLink":"created"}}`
	for name, tt := range map[string]struct {
		record string
		want   bool
	}{
		"active":         {active, true},
		"pending":        {`{"schema":1,"state":"pending"}`, false},
		"unknown schema": {`{"schema":2,"state":"active"}`, false},
		"malformed":      {`{"schema":1,`, false},
		"missing":        {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CURSOR_CONFIG_DIR", dir)
			writeSwitch(t, dir, tt.record)
			if got := SwitchedToGrok(); got != tt.want {
				t.Errorf("SwitchedToGrok() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Cursor looks in CURSOR_CONFIG_DIR, then XDG_CONFIG_HOME/cursor, then ~/.cursor,
// and only in the first of them that applies.
func TestSwitchedToGrok_ConfigDir(t *testing.T) {
	const active = `{"schema":1,"state":"active"}`
	home, xdg, config := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("CURSOR_CONFIG_DIR", "")

	writeSwitch(t, filepath.Join(home, ".cursor"), active)
	if !SwitchedToGrok() {
		t.Error("record in ~/.cursor not found")
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if SwitchedToGrok() {
		t.Error("read ~/.cursor although XDG_CONFIG_HOME is set")
	}
	writeSwitch(t, filepath.Join(xdg, "cursor"), active)
	if !SwitchedToGrok() {
		t.Error("record in XDG_CONFIG_HOME/cursor not found")
	}
	t.Setenv("CURSOR_CONFIG_DIR", config)
	if SwitchedToGrok() {
		t.Error("read XDG_CONFIG_HOME although CURSOR_CONFIG_DIR is set")
	}
	t.Setenv("CURSOR_CONFIG_DIR", "relative")
	if SwitchedToGrok() {
		t.Error("a relative CURSOR_CONFIG_DIR must not count")
	}
}

func writeSwitch(t *testing.T, dir, record string) {
	t.Helper()
	if record == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "grok-switch.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
}
