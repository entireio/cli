package claudecode

import (
	"bytes"
	"encoding/json"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"
)

var sessionIntentMarkerBytes = []byte(transcriptlib.SessionIntentMarker)

const contentTypeToolResult = "tool_result"

// turnLine is the part of a raw transcript line the turn's session intent is
// read from.
type turnLine struct {
	Type        string          `json:"type"`
	IsSidechain bool            `json:"isSidechain"`
	Message     json.RawMessage `json:"message"`
}

// toolResultBlock is a tool_result content block of a user line.
type toolResultBlock struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	IsError   bool   `json:"is_error"`
}

// TurnSessionIntent returns the session intent the turn's last echo stated,
// read from the raw transcript lines after fromOffset (a line count, as
// GetTranscriptPosition returns). It reads what the PostToolUse hook would
// have caught: the session's own Bash call (an assistant line that is not a
// sidechain), with a command the hook's parser reads as an intent. Claude
// Code runs that hook only after a call succeeds, so the last such call
// counts only once a later line holds its result and the result is not an
// error. When it does not, nothing is returned, never an earlier call's
// intent: the agent stated the later one last.
func (c *ClaudeCodeAgent) TurnSessionIntent(transcriptData []byte, fromOffset int) (string, bool) {
	turn, ok := linesAfter(transcriptData, fromOffset)
	if !ok {
		return "", false
	}
	intent, toolUseID, afterCall := "", "", []byte(nil)
	for rest := turn; len(rest) > 0; {
		var line []byte
		line, rest = nextLine(rest)
		if !bytes.Contains(line, sessionIntentMarkerBytes) {
			continue
		}
		if text, id, found := lastSessionIntentCall(line); found {
			intent, toolUseID, afterCall = text, id, rest
		}
	}
	if toolUseID == "" || !toolCallSucceeded(afterCall, toolUseID) {
		return "", false
	}
	return intent, true
}

// linesAfter returns data without its first n lines. ok is false when data
// holds fewer lines than that: the transcript is not the one n was counted in.
func linesAfter(data []byte, n int) ([]byte, bool) {
	if n < 0 {
		return nil, false
	}
	for range n {
		if len(data) == 0 {
			return nil, false
		}
		_, data = nextLine(data)
	}
	return data, true
}

// nextLine splits data at its first newline.
func nextLine(data []byte) (line, rest []byte) {
	if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
		return data[:idx], data[idx+1:]
	}
	return data, nil
}

// lastSessionIntentCall returns the intent and tool_use id of the last Bash
// call on line that states a session intent, if line is the session's own
// assistant line.
func lastSessionIntentCall(line []byte) (intent, toolUseID string, found bool) {
	var parsed turnLine
	if json.Unmarshal(line, &parsed) != nil || parsed.Type != envelopeTypeAssistant || parsed.IsSidechain {
		return "", "", false
	}
	var msg assistantMessage
	if json.Unmarshal(parsed.Message, &msg) != nil {
		return "", "", false
	}
	for _, block := range msg.Content {
		if block.Type != transcriptlib.ContentTypeToolUse || block.Name != bashToolName || block.ID == "" {
			continue
		}
		command, ok := agent.ShellCommandWithSessionIntent(block.Input)
		if !ok {
			continue
		}
		if event := agent.SessionIntentToolUse("", command); event != nil {
			intent, toolUseID, found = event.SessionIntent, block.ID, true
		}
	}
	return intent, toolUseID, found
}

// toolCallSucceeded reports whether the first result for toolUseID in lines
// is not an error. A line that does not mention toolUseID is not decoded.
func toolCallSucceeded(lines []byte, toolUseID string) bool {
	id := []byte(toolUseID)
	for rest := lines; len(rest) > 0; {
		var line []byte
		line, rest = nextLine(rest)
		if !bytes.Contains(line, id) {
			continue
		}
		if isError, found := toolResultFor(line, toolUseID); found {
			return !isError
		}
	}
	return false
}

// toolResultFor finds toolUseID's result on line, a session's own user line.
func toolResultFor(line []byte, toolUseID string) (isError, found bool) {
	var parsed turnLine
	if json.Unmarshal(line, &parsed) != nil || parsed.Type != transcriptlib.TypeUser || parsed.IsSidechain {
		return false, false
	}
	var msg struct {
		Content []toolResultBlock `json:"content"`
	}
	if json.Unmarshal(parsed.Message, &msg) != nil {
		return false, false
	}
	for _, block := range msg.Content {
		if block.Type == contentTypeToolResult && block.ToolUseID == toolUseID {
			return block.IsError, true
		}
	}
	return false, false
}
