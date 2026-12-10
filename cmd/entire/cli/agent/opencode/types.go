package opencode

import "time"

// sessionInfoRaw matches the JSON payload piped from the OpenCode plugin for session events.
// The plugin sends only session_id; Go calls `opencode export` to get the transcript.
type sessionInfoRaw struct {
	SessionID string `json:"session_id"`
}

// sessionIntentRaw is the session-intent payload: a bash call's command.
type sessionIntentRaw struct {
	SessionID string `json:"session_id"`
	Command   string `json:"command"`
}

// turnStartRaw matches the JSON payload for turn-start (user prompt submission).
type turnStartRaw struct {
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"`
	Model     string `json:"model"`
	// NoContext is set when the plugin starts the turn from an event, after
	// OpenCode 1 saved the message, so it has nowhere to put Entire's context.
	NoContext bool `json:"no_context"`
}

// compactionRaw matches the JSON payload for compaction.
type compactionRaw struct {
	SessionID string `json:"session_id"`
	// ContextDropped is set by the OpenCode 1 plugin, whose compaction drops
	// the context Entire added to the session.
	ContextDropped bool `json:"context_dropped"`
}

// turnEndRaw matches the JSON payload for turn-end (session idle).
// Extends sessionInfoRaw with model info captured during the turn.
type turnEndRaw struct {
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
}

// subagentRaw is the payload the plugin sends for both subagent-start (when
// the parent's `task` tool part first carries the child session ID,
// state.metadata.sessionId) and subagent-stop (tool.execute.after for the
// `task` tool). The child's model is not carried: task records have no model
// field, and the exported child transcript records it per message.
type subagentRaw struct {
	SessionID       string `json:"session_id"`       // parent
	ToolUseID       string `json:"tool_use_id"`      // task part callID
	SubagentID      string `json:"subagent_id"`      // child session ID
	SubagentType    string `json:"subagent_type"`    // task args.subagent_type
	TaskDescription string `json:"task_description"` // task args.description
	// StartedAt is the plugin's clock at tool.execute.before for this call, in
	// Unix ms; 0 when the plugin did not see the call begin.
	StartedAt int64 `json:"started_at"`
}

// --- Export JSON types (from `opencode export`) ---

// ExportSession represents the top-level structure of `opencode export` output.
// This is OpenCode's native format for session data.
type ExportSession struct {
	Info     SessionInfo     `json:"info"`
	Messages []ExportMessage `json:"messages"`
}

// SessionInfo contains session metadata from the export.
type SessionInfo struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	CreatedAt int64  `json:"createdAt,omitempty"`
	UpdatedAt int64  `json:"updatedAt,omitempty"`
}

// ExportMessage represents a single message in the export format.
// Each message contains info (metadata) and parts (content).
type ExportMessage struct {
	Info  MessageInfo `json:"info"`
	Parts []Part      `json:"parts"`
}

// MessageInfo contains message metadata.
type MessageInfo struct {
	ID        string  `json:"id"`
	SessionID string  `json:"sessionID,omitempty"`
	Role      string  `json:"role"` // "user" or "assistant"
	Time      Time    `json:"time"`
	Tokens    *Tokens `json:"tokens,omitempty"`
	Cost      float64 `json:"cost,omitempty"`
}

// Message role constants.
const (
	roleAssistant = "assistant"
	roleUser      = "user"
)

// Part.Type values.
const (
	partTypeText       = "text"
	partTypeTool       = "tool"
	partTypeCompaction = "compaction"
)

// Time holds message timestamps.
type Time struct {
	Created   int64 `json:"created"`
	Completed int64 `json:"completed,omitempty"`
}

// Tokens holds token usage from assistant messages.
type Tokens struct {
	Input     int   `json:"input"`
	Output    int   `json:"output"`
	Reasoning int   `json:"reasoning"`
	Cache     Cache `json:"cache"`
	Total     int   `json:"total"`
}

// OutputWithReasoning returns output tokens with reasoning counted once.
// OpenCode 1.3.16 and later store reasoning apart from output; earlier versions
// stored the provider's output, which for some providers already includes it.
// A total (recorded since 1.1.57) of input + output + cache marks reasoning as
// inside output. Any other total, or no total (zero-usage messages, or messages
// written before 1.1.57), is assumed to store reasoning apart, so it is added.
func (t Tokens) OutputWithReasoning() int {
	if t.Total > 0 && t.Total == t.Input+t.Output+t.Cache.Read+t.Cache.Write {
		return t.Output
	}
	return t.Output + t.Reasoning
}

// Cache holds cache-related token counts.
type Cache struct {
	Read  int `json:"read"`
	Write int `json:"write"`
}

// Part represents a message part (text, tool, etc.).
type Part struct {
	ID   string `json:"id,omitempty"` // Part ID (e.g., "prt_..."), added in OpenCode 1.2.x
	Type string `json:"type"`         // "text", "tool", etc.
	Text string `json:"text,omitempty"`
	// Synthetic marks text OpenCode wrote into the conversation itself, such
	// as a background task's result injected as a user message.
	Synthetic bool `json:"synthetic,omitempty"`
	// Metadata is a part's free-form metadata; Entire's plugin tags the
	// context it adds at turn start with {"entire": "context"}.
	Metadata map[string]any `json:"metadata,omitempty"`
	Tool     string         `json:"tool,omitempty"`
	CallID   string         `json:"callID,omitempty"`
	State    *ToolState     `json:"state,omitempty"`
}

// ToolState represents tool execution state.
type ToolState struct {
	Status   string             `json:"status"` // "pending", "running", "completed", "error"
	Input    map[string]any     `json:"input,omitempty"`
	Output   string             `json:"output,omitempty"`
	Metadata *ToolStateMetadata `json:"metadata,omitempty"`
}

// ToolStateMetadata holds metadata from tool execution results.
type ToolStateMetadata struct {
	Files []ToolFileInfo `json:"files,omitempty"`
}

// ToolFileInfo represents a file affected by a tool operation.
type ToolFileInfo struct {
	FilePath     string `json:"filePath"`
	RelativePath string `json:"relativePath,omitempty"`
}

// FileModificationTools are tools in OpenCode that modify files on disk.
// These match the actual tool names from OpenCode's source (packages/opencode/src/tool/):
//   - edit:        edit.ts  — exact string replacement in existing files
//   - write:       write.ts — create or overwrite files
//   - apply_patch: apply_patch.ts — unified diff patches (used by gpt-* models except gpt-4)
//
// Tool selection is mutually exclusive: apply_patch is enabled for gpt-* (non-gpt-4, non-oss)
// models; edit+write are enabled for all other models (Claude, Gemini, gpt-4, etc.).
// The batch tool (experimental) creates separate transcript parts per sub-call,
// so its children are already captured by this list.
var FileModificationTools = []string{
	"edit",
	"write",
	"apply_patch",
}

// startedAt converts the plugin's call start to a time, zero when unknown.
func (r *subagentRaw) startedAt() time.Time {
	if r.StartedAt <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(r.StartedAt)
}
