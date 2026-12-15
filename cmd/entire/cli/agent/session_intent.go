package agent

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	transcriptlib "github.com/entireio/cli/transcript"
)

// SessionIntentToolUse returns the ToolUse event for a shell command that
// publishes a session intent, or nil when the command publishes none. Every
// agent reads the command with the same parser the transcript converters use,
// so a hook and a checkpoint agree on what the intent was.
func SessionIntentToolUse(sessionID, command string) *Event {
	if !strings.Contains(command, transcriptlib.SessionIntentMarker) {
		return nil
	}
	intent, ok := transcriptlib.SessionIntentFromCommand(command)
	if !ok {
		return nil
	}
	return &Event{Type: ToolUse, SessionID: sessionID, SessionIntent: intent, Timestamp: time.Now()}
}

// ShellCommandWithSessionIntent returns the command from a shell tool's input
// ({"command": "<string>"}) when the input mentions the session intent marker.
// The marker check comes before decoding, so the common shell call costs one
// byte scan.
func ShellCommandWithSessionIntent(input json.RawMessage) (string, bool) {
	if !bytes.Contains(input, []byte(transcriptlib.SessionIntentMarker)) {
		return "", false
	}
	var fields struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(input, &fields) != nil || fields.Command == "" {
		return "", false
	}
	return fields.Command, true
}
