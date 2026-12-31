//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TranscriptBuilder builds realistic JSONL transcripts for testing.
type TranscriptBuilder struct {
	messages       []map[string]interface{}
	toolUseCounter int

	// SessionID, when set, is written on the lines the Claude-shaped helpers
	// add (AddToolUseInput, AddToolResultContent), as Claude Code does.
	SessionID string
	// Now, when set, dates the lines those helpers add instead of the clock.
	Now func() time.Time

	toolUseLines map[string]string // tool use ID -> uuid of its line
}

// NewTranscriptBuilder creates a new transcript builder.
func NewTranscriptBuilder() *TranscriptBuilder {
	return &TranscriptBuilder{
		messages: make([]map[string]interface{}, 0),
	}
}

// AddUserMessage adds a user message with string content.
func (b *TranscriptBuilder) AddUserMessage(content string) {
	b.messages = append(b.messages, map[string]interface{}{
		"uuid":      fmt.Sprintf("user-%d", len(b.messages)+1),
		"type":      roleUser,
		"message":   map[string]interface{}{"content": content},
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})
}

// AddAssistantMessage adds an assistant message with text content.
func (b *TranscriptBuilder) AddAssistantMessage(content string) {
	b.messages = append(b.messages, map[string]interface{}{
		"uuid": fmt.Sprintf("asst-%d", len(b.messages)+1),
		"type": roleAssistant,
		"message": map[string]interface{}{
			"content": []map[string]interface{}{
				{"type": blockTypeText, "text": content},
			},
		},
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})
}

// AddToolUse adds a tool use (Write/Edit) to the transcript.
// Returns the tool use ID for use with AddToolResult.
func (b *TranscriptBuilder) AddToolUse(toolName, filePath, content string) string {
	b.toolUseCounter++
	toolUseID := fmt.Sprintf("toolu_%d", b.toolUseCounter)

	toolUse := map[string]interface{}{
		"type": blockTypeToolUse,
		"id":   toolUseID,
		"name": toolName,
		"input": map[string]interface{}{
			"file_path": filePath,
			"content":   content,
		},
	}

	b.messages = append(b.messages, map[string]interface{}{
		"uuid": fmt.Sprintf("asst-%d", len(b.messages)+1),
		"type": roleAssistant,
		"message": map[string]interface{}{
			"content": []interface{}{toolUse},
		},
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})

	return toolUseID
}

// AddToolResult adds a tool result for a previous tool use.
func (b *TranscriptBuilder) AddToolResult(toolUseID string) {
	b.messages = append(b.messages, map[string]interface{}{
		"uuid": fmt.Sprintf("user-%d", len(b.messages)+1),
		"type": roleUser,
		"message": map[string]interface{}{
			"content": []map[string]interface{}{
				{
					"type":        blockTypeToolResult,
					"tool_use_id": toolUseID,
					"content":     "Success",
				},
			},
		},
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})
}

// AddBashToolUse adds a top-level Bash tool use running command.
// Returns the tool use ID for use with AddToolResultContent.
func (b *TranscriptBuilder) AddBashToolUse(command string) string {
	return b.AddToolUseInput("Bash", map[string]interface{}{"command": command}, false)
}

// claudeLineTimestamp is the millisecond timestamp Claude Code writes on each
// line, from Now when it is set.
func (b *TranscriptBuilder) claudeLineTimestamp() string {
	now := time.Now()
	if b.Now != nil {
		now = b.Now()
	}
	return now.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// addClaudeLine appends a line of type typ with content, shaped as Claude
// Code writes one: a uuid, a millisecond timestamp, and the session's id when
// SessionID is set. Returns the line's uuid.
func (b *TranscriptBuilder) addClaudeLine(typ string, content interface{}, extra map[string]interface{}) string {
	prefix := "user"
	if typ == roleAssistant {
		prefix = "asst"
	}
	uuid := fmt.Sprintf("%s-%d", prefix, len(b.messages)+1)
	line := map[string]interface{}{
		"uuid":      uuid,
		"type":      typ,
		"message":   map[string]interface{}{"role": typ, "content": content},
		"timestamp": b.claudeLineTimestamp(),
	}
	if b.SessionID != "" {
		line["sessionId"] = b.SessionID
	}
	for k, v := range extra {
		line[k] = v
	}
	b.messages = append(b.messages, line)
	return uuid
}

// AddToolUseInput adds a toolName tool use with input, on a sidechain line
// (a subagent's) when sidechain is set. Returns the tool use ID.
func (b *TranscriptBuilder) AddToolUseInput(toolName string, input map[string]interface{}, sidechain bool) string {
	b.toolUseCounter++
	toolUseID := fmt.Sprintf("toolu_%d", b.toolUseCounter)
	extra := map[string]interface{}{"isSidechain": sidechain}
	uuid := b.addClaudeLine(roleAssistant, []interface{}{map[string]interface{}{
		"type":  blockTypeToolUse,
		"id":    toolUseID,
		"name":  toolName,
		"input": input,
	}}, extra)
	if b.toolUseLines == nil {
		b.toolUseLines = map[string]string{}
	}
	b.toolUseLines[toolUseID] = uuid
	return toolUseID
}

// AddToolResultContent adds a tool result with the given content for a
// previous tool use, marked as an error when isError is set, naming the
// assistant line of the call as Claude Code does.
func (b *TranscriptBuilder) AddToolResultContent(toolUseID, content string, isError bool) {
	extra := map[string]interface{}{"isSidechain": false}
	if uuid, ok := b.toolUseLines[toolUseID]; ok {
		extra["sourceToolAssistantUUID"] = uuid
	}
	b.addClaudeLine(roleUser, []map[string]interface{}{
		{
			"type":        blockTypeToolResult,
			"tool_use_id": toolUseID,
			"content":     content,
			"is_error":    isError,
		},
	}, extra)
}

// AddTaskToolUse adds a Task tool invocation (for subagent calls).
// Returns the tool use ID for use with AddTaskToolResult.
func (b *TranscriptBuilder) AddTaskToolUse(toolUseID, prompt string) string {
	if toolUseID == "" {
		b.toolUseCounter++
		toolUseID = fmt.Sprintf("toolu_%d", b.toolUseCounter)
	}

	toolUse := map[string]interface{}{
		"type": blockTypeToolUse,
		"id":   toolUseID,
		"name": "Task",
		"input": map[string]interface{}{
			"prompt":        prompt,
			"subagent_type": "general-purpose",
		},
	}

	b.messages = append(b.messages, map[string]interface{}{
		"uuid": fmt.Sprintf("asst-%d", len(b.messages)+1),
		"type": roleAssistant,
		"message": map[string]interface{}{
			"content": []interface{}{toolUse},
		},
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})

	return toolUseID
}

// AddTaskToolResult adds a tool result for a Task tool invocation.
// The UUID of this message is used as the checkpoint UUID.
func (b *TranscriptBuilder) AddTaskToolResult(toolUseID, agentID string) string {
	uuid := fmt.Sprintf("user-%d", len(b.messages)+1)

	b.messages = append(b.messages, map[string]interface{}{
		"uuid": uuid,
		"type": roleUser,
		"message": map[string]interface{}{
			"content": []map[string]interface{}{
				{
					"type":        blockTypeToolResult,
					"tool_use_id": toolUseID,
					"content":     "agentId: " + agentID,
				},
			},
		},
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})

	return uuid
}

// WriteToFile writes the transcript to a JSONL file.
func (b *TranscriptBuilder) WriteToFile(path string) error {
	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	defer func() { _ = file.Close() }()

	encoder := json.NewEncoder(file)
	for _, msg := range b.messages {
		if err := encoder.Encode(msg); err != nil {
			return fmt.Errorf("failed to encode message: %w", err)
		}
	}
	return nil
}

// String returns the transcript as a JSONL string.
func (b *TranscriptBuilder) String() string {
	var sb strings.Builder
	for _, msg := range b.messages {
		data, err := json.Marshal(msg)
		if err != nil {
			panic(fmt.Sprintf("failed to marshal transcript message: %v", err))
		}
		sb.Write(data)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// LastUUID returns the UUID of the last message added.
func (b *TranscriptBuilder) LastUUID() string {
	if len(b.messages) == 0 {
		return ""
	}
	uuid, ok := b.messages[len(b.messages)-1]["uuid"].(string)
	if !ok {
		panic("transcript message missing string uuid field")
	}
	return uuid
}
