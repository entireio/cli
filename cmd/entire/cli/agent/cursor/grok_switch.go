package cursor

import (
	"encoding/json"
	"path/filepath"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// grokSwitchFile is Cursor CLI's record that an update pointed its `agent` and
// `cursor-agent` commands at Grok Build. Switching back deletes it.
const grokSwitchFile = "grok-switch.json"

// SwitchedToGrok reports whether Cursor's commands run Grok Build on this
// machine. A switch still pending does not count: Cursor undoes it when it next
// starts. False when the record cannot be read.
func SwitchedToGrok() bool {
	dir, err := configDir()
	if err != nil {
		return false
	}
	data, err := agent.UserConfigFile{Path: filepath.Join(dir, grokSwitchFile)}.Read()
	if err != nil {
		return false
	}
	var record struct {
		Schema int    `json:"schema"`
		State  string `json:"state"`
	}
	return json.Unmarshal(data, &record) == nil && record.Schema == 1 && record.State == "active"
}

// configDir returns the directory Cursor CLI keeps its configuration in.
func configDir() (string, error) {
	if dir, ok, err := agent.LookupOverride("CURSOR_CONFIG_DIR"); err != nil || ok {
		return dir, err //nolint:wrapcheck // names the variable
	}
	if dir, ok, err := agent.LookupOverride("XDG_CONFIG_HOME"); err != nil || ok {
		return filepath.Join(dir, "cursor"), err
	}
	return agent.ResolveHome("CURSOR_CONFIG_DIR", ".cursor") //nolint:wrapcheck // names the home lookup
}
