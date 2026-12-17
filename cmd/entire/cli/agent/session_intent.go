package agent

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	transcriptlib "github.com/entireio/cli/transcript"
)

// TurnSessionIntentReader is implemented by agents whose transcript shows
// exactly what their tool hook records as a session intent, so turn end can
// record an intent whose echo that hook did not catch (a missing or broken
// hook). Implement it only where the reader is proven to match the hook: it
// publishes text without the hook having seen it.
type TurnSessionIntentReader interface {
	Agent

	// TurnSessionIntent returns the session intent the turn's tool hook would
	// have recorded last, read from the raw transcript after the turn's start.
	// ok is false when the turn states none, or when the transcript does not
	// prove that the hook would have recorded it.
	TurnSessionIntent(transcriptData []byte, turn TranscriptTurn) (intent StatedSessionIntent, ok bool)
}

// TranscriptTurn names the turn a TurnSessionIntentReader reads.
type TranscriptTurn struct {
	// SessionID is the session the turn belongs to.
	SessionID string
	// FromOffset is the transcript position the turn started at, as the
	// agent's TranscriptAnalyzer counts it.
	FromOffset int
	// StartedAt is when the turn started. A line dated earlier belongs to
	// another turn, even after FromOffset.
	StartedAt time.Time
}

// StatedSessionIntent is a session intent read from a turn's transcript.
type StatedSessionIntent struct {
	Text string
	// StatedAt is the timestamp of the transcript line that states it.
	StatedAt time.Time
}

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

// ToolActivity returns the ToolUse event for a tool call that touched no files
// and stated no intent: it only shows the session is still running. It carries
// no ToolUseID, which the dispatcher would validate and an agent's tool hook
// must not fail on.
func ToolActivity(sessionID string) *Event {
	return &Event{Type: ToolUse, SessionID: sessionID, Timestamp: time.Now()}
}

// SessionIntentOrActivity returns the ToolUse event for a tool call that may
// carry a session intent echo: with the intent when command states one, else
// a ToolActivity event.
func SessionIntentOrActivity(sessionID, command string) *Event {
	if event := SessionIntentToolUse(sessionID, command); event != nil {
		return event
	}
	return ToolActivity(sessionID)
}

// SessionIntentEnd returns the ToolUse event that ends sessionID's intent
// without ending the session, for an agent whose close signal cannot safely
// be a SessionEnd.
func SessionIntentEnd(sessionID string) *Event {
	return &Event{Type: ToolUse, SessionID: sessionID, EndsSessionIntent: true, Timestamp: time.Now()}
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
