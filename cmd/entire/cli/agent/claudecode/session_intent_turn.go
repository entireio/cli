package claudecode

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"
)

var sessionIntentMarkerBytes = []byte(transcriptlib.SessionIntentMarker)

const contentTypeToolResult = "tool_result"

// turnLine is the part of a raw transcript line the turn's session intent is
// read from.
type turnLine struct {
	Type        string          `json:"type"`
	UUID        string          `json:"uuid"`
	SessionID   string          `json:"sessionId"`
	AgentID     string          `json:"agentId"`
	IsSidechain bool            `json:"isSidechain"`
	Timestamp   string          `json:"timestamp"`
	Message     json.RawMessage `json:"message"`
	// SourceToolAssistantUUID is, on a tool result line, the uuid of the
	// assistant line that made the call.
	SourceToolAssistantUUID string `json:"sourceToolAssistantUUID"`
}

// ownedBy reports whether l is the session's own line: written for sessionID
// and not by a subagent. Claude Code writes sessionId on every line of a
// session's transcript.
func (l *turnLine) ownedBy(sessionID string) bool {
	return l.SessionID != "" && l.SessionID == sessionID && l.AgentID == "" && !l.IsSidechain
}

// contentBlock is the part of a message content block the reader checks.
type contentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   *bool           `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// sessionIntentCall is the turn's last Bash call that states an intent.
type sessionIntentCall struct {
	intent    string
	toolUseID string
	line      turnLine
	index     int // the line's index among the turn's lines
}

// TurnSessionIntent returns the session intent the turn's last echo stated,
// read from the raw transcript lines after turn.FromOffset (a line count, as
// GetTranscriptPosition returns). It counts only what proves the PostToolUse
// hook would have recorded it, and returns nothing when any of it is missing:
//
//   - the call is the turn's last Bash call that states an intent on the
//     session's own assistant line (its sessionId, no agentId, not a
//     sidechain), read with the hook's parser;
//   - that line is dated at or after the turn's start, so history copied into
//     the transcript is not this turn's;
//   - the call's id is on no other tool_use block in the turn, and on exactly
//     one tool_result, on a later line of the session's own, that has
//     is_error false and shows the echoed line. Claude Code runs the hook
//     only after a call succeeds, and the output proves this echo ran.
//
// An earlier echo never stands in for the last one: the agent stated the
// later one last.
func (c *ClaudeCodeAgent) TurnSessionIntent(transcriptData []byte, turn agent.TranscriptTurn) (agent.StatedSessionIntent, bool) {
	lines, ok := turnLines(transcriptData, turn.FromOffset)
	if !ok {
		return agent.StatedSessionIntent{}, false
	}
	call, found := lastSessionIntentCall(lines, turn.SessionID)
	if !found {
		return agent.StatedSessionIntent{}, false
	}
	statedAt, err := time.Parse(time.RFC3339Nano, call.line.Timestamp)
	if err != nil || statedAt.Before(turn.StartedAt) {
		return agent.StatedSessionIntent{}, false
	}
	if !echoRan(lines, call, turn.SessionID) {
		return agent.StatedSessionIntent{}, false
	}
	return agent.StatedSessionIntent{Text: call.intent, StatedAt: statedAt}, true
}

// turnLines returns the lines of data after its first n; none when data
// holds no more than n.
func turnLines(data []byte, n int) ([][]byte, bool) {
	if n < 0 {
		return nil, false
	}
	var lines [][]byte
	for count := 0; len(data) > 0; count++ {
		var line []byte
		line, data = nextLine(data)
		if count >= n {
			lines = append(lines, line)
		}
	}
	return lines, true
}

// nextLine splits data at its first newline.
func nextLine(data []byte) (line, rest []byte) {
	if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
		return data[:idx], data[idx+1:]
	}
	return data, nil
}

// lastSessionIntentCall finds the turn's last Bash call that states an
// intent on one of the session's own assistant lines. Only lines holding the
// marker are decoded.
func lastSessionIntentCall(lines [][]byte, sessionID string) (sessionIntentCall, bool) {
	var last sessionIntentCall
	found := false
	for i, raw := range lines {
		if !bytes.Contains(raw, sessionIntentMarkerBytes) {
			continue
		}
		var line turnLine
		if json.Unmarshal(raw, &line) != nil || line.Type != envelopeTypeAssistant || !line.ownedBy(sessionID) {
			continue
		}
		for _, block := range messageBlocks(line.Message) {
			if block.Type != transcriptlib.ContentTypeToolUse || block.Name != bashToolName || block.ID == "" {
				continue
			}
			command, ok := agent.ShellCommandWithSessionIntent(block.Input)
			if !ok {
				continue
			}
			if event := agent.SessionIntentToolUse("", command); event != nil {
				last = sessionIntentCall{intent: event.SessionIntent, toolUseID: block.ID, line: line, index: i}
				found = true
			}
		}
	}
	return last, found
}

// echoRan reports whether the turn's lines prove call ran: its id is on no
// other tool_use block and on exactly one tool_result, which follows the call
// on a line of the session's own, has is_error false, and shows the echoed
// line. Only lines that mention the id are decoded.
func echoRan(lines [][]byte, call sessionIntentCall, sessionID string) bool {
	id := []byte(call.toolUseID)
	calls, results := 0, 0
	succeeded := false
	for i, raw := range lines {
		if !bytes.Contains(raw, id) {
			continue
		}
		var line turnLine
		if json.Unmarshal(raw, &line) != nil {
			continue
		}
		for _, block := range messageBlocks(line.Message) {
			switch {
			case block.Type == transcriptlib.ContentTypeToolUse && block.ID == call.toolUseID:
				calls++
			case block.Type == contentTypeToolResult && block.ToolUseID == call.toolUseID:
				results++
				succeeded = i > call.index && resultShowsEcho(&line, block, call, sessionID)
			}
		}
	}
	return calls == 1 && results == 1 && succeeded
}

// resultShowsEcho reports whether block, call's only result on line, shows
// the call succeeded and printed the echoed line.
func resultShowsEcho(line *turnLine, block contentBlock, call sessionIntentCall, sessionID string) bool {
	if line.Type != transcriptlib.TypeUser || !line.ownedBy(sessionID) {
		return false
	}
	if line.SourceToolAssistantUUID != "" && call.line.UUID != "" && line.SourceToolAssistantUUID != call.line.UUID {
		return false
	}
	// Claude Code writes is_error on every Bash result.
	if block.IsError == nil || *block.IsError {
		return false
	}
	return printsSessionIntent(resultText(block.Content), call.intent)
}

// messageBlocks returns a message's content blocks; content that is not an
// array (a prompt's text) has none.
func messageBlocks(message json.RawMessage) []contentBlock {
	var msg struct {
		Content []contentBlock `json:"content"`
	}
	if json.Unmarshal(message, &msg) != nil {
		return nil
	}
	return msg.Content
}

// resultText returns a tool result's text: its content string, or its text
// blocks joined.
func resultText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, block := range blocks {
		if block.Type == transcriptlib.ContentTypeText {
			b.WriteString(block.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// printsSessionIntent reports whether output holds the marker followed by
// intent, with whitespace and control characters collapsed as the parser
// collapses them in the intent.
func printsSessionIntent(output, intent string) bool {
	collapsed := strings.Join(strings.FieldsFunc(output, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	for rest := collapsed; ; {
		idx := strings.Index(rest, transcriptlib.SessionIntentMarker)
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(transcriptlib.SessionIntentMarker):]
		if strings.HasPrefix(strings.TrimLeft(rest, " "), intent) {
			return true
		}
	}
}
