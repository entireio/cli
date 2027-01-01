package transcript

import (
	"encoding/json"
	"slices"

	transcriptlib "github.com/entireio/cli/transcript"
)

// cursorFileTools lists the Cursor tool names that create or modify files.
//
// Captured from a real Cursor session (agent/cursor/testdata/real_session_tool_use.jsonl):
// Write creates or overwrites a file, StrReplace edits one in place. Cursor's
// read-only tools (Read, Grep, Glob, Shell) are deliberately absent — Shell can
// of course modify files, but the transcript records only the command string, so
// attributing files to it would mean parsing shell, not reading a path.
//
// Cursor's names differ from Claude Code's (Write/Edit), so this list cannot be
// shared with claudecode.FileModificationTools.
var cursorFileTools = []string{"Write", "StrReplace"}

// cursorToolInput is the subset of a Cursor tool_use input that carries the target file.
//
// Cursor keys it "path", where Claude Code uses "file_path" — which is why the
// ToolInput type does not fit. Values observed are absolute.
type cursorToolInput struct {
	Path string `json:"path"`
}

// CursorModifiedFiles returns the files modified by tool calls in lines of a
// Cursor transcript, in first-seen order and deduplicated. Grok 2 writes the same
// format.
//
// Cursor records tool_use content blocks in the same shape as Claude Code
// (message.content[i].type == "tool_use", with name and input), so this mirrors
// claudecode.ExtractModifiedFiles. The divergences are the tool names and the
// input key — see cursorFileTools and cursorToolInput.
func CursorModifiedFiles(lines []Line) []string {
	seen := make(map[string]bool)
	var files []string

	for i := range lines {
		if lines[i].Type != transcriptlib.TypeAssistant {
			continue
		}
		var msg AssistantMessage
		if err := json.Unmarshal(lines[i].Message, &msg); err != nil {
			continue
		}
		for _, block := range msg.Content {
			if block.Type != transcriptlib.ContentTypeToolUse {
				continue
			}
			if !slices.Contains(cursorFileTools, block.Name) {
				continue
			}
			var input cursorToolInput
			if err := json.Unmarshal(block.Input, &input); err != nil {
				continue
			}
			if input.Path == "" || seen[input.Path] {
				continue
			}
			seen[input.Path] = true
			files = append(files, input.Path)
		}
	}
	return files
}
