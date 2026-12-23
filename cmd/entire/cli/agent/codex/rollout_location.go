package codex

import (
	"bytes"
	"encoding/json"
)

// rolloutLocationLine is the part of a rollout line that says where the turn
// ran: session_meta and turn_context lines record the folder in payload.cwd,
// and session_meta the repository (branch, commit, remote URL) in
// payload.git.
type rolloutLocationLine struct {
	Type    string `json:"type"`
	Payload struct {
		Cwd *string `json:"cwd"`
	} `json:"payload"`
}

func recordsLocation(lineType string) bool {
	return lineType == rolloutLineTypeSessionMeta || lineType == rolloutLineTypeTurnContext
}

// RolloutLineCwd returns the folder a rollout line records for its turn: the
// payload's cwd on session_meta and turn_context lines. ok is false for any
// other line, or one without a cwd.
func RolloutLineCwd(line []byte) (string, bool) {
	if !bytes.Contains(line, []byte(`"cwd"`)) {
		return "", false
	}
	var l rolloutLocationLine
	if json.Unmarshal(bytes.TrimRight(line, "\r\n"), &l) != nil || !recordsLocation(l.Type) {
		return "", false
	}
	if l.Payload.Cwd == nil || *l.Payload.Cwd == "" {
		return "", false
	}
	return *l.Payload.Cwd, true
}

// StripRolloutLineLocation drops the payload's cwd and git fields from a
// session_meta or turn_context line, keeping every other field and the line
// ending. Any other line, or one that does not parse, is returned as is.
func StripRolloutLineLocation(line []byte) []byte {
	body := bytes.TrimRight(line, "\r\n")
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return line
	}
	var lineType string
	if json.Unmarshal(obj["type"], &lineType) != nil || !recordsLocation(lineType) {
		return line
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(obj["payload"], &payload) != nil {
		return line
	}
	delete(payload, "cwd")
	delete(payload, "git")
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return line
	}
	obj["payload"] = rawPayload
	stripped, err := json.Marshal(obj)
	if err != nil {
		return line
	}
	return append(stripped, line[len(body):]...)
}
