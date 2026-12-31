package agents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The opt-out is what keeps `agent` the Cursor CLI on an account Cursor is
// moving to Grok Build; Cursor only checks that the file exists, in the
// "cursor" folder of XDG_CONFIG_HOME.
func TestCursorConfigDir_SeedsGrokSwitchOptOut(t *testing.T) {
	t.Parallel()

	dir, err := cursorConfigDir()
	if err != nil {
		t.Fatalf("cursorConfigDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	data, err := os.ReadFile(filepath.Join(dir, "cursor", "grok-switch-opt-out.json"))
	if err != nil {
		t.Fatalf("opt-out not seeded: %v", err)
	}
	var optOut struct {
		Schema     int    `json:"schema"`
		OptedOutAt string `json:"optedOutAt"`
	}
	if err := json.Unmarshal(data, &optOut); err != nil {
		t.Fatalf("opt-out is not JSON: %v\n%s", err, data)
	}
	if optOut.Schema != 1 || optOut.OptedOutAt == "" {
		t.Errorf("opt-out = %s, want schema 1 and an optedOutAt time", data)
	}
}
