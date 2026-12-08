package zcode

import "encoding/json"

// Hook event names in .zcode/config.json (HooksRuntimeConfigPatchSchema).
const (
	EventSessionStart     = "SessionStart"
	EventUserPromptSubmit = "UserPromptSubmit"
	EventPreToolUse       = "PreToolUse"
	EventPostToolUse      = "PostToolUse"
	EventStop             = "Stop"
)

// CLI hook subcommand verbs under `entire hooks zcode <verb>`.
const (
	HookNameSessionStart     = "session-start"
	HookNameUserPromptSubmit = "user-prompt-submit"
	HookNamePreToolUse       = "pre-tool-use"
	HookNamePostToolUse      = "post-tool-use"
	HookNameStop             = "stop"
)

const (
	hookTypeCommand = "command"

	// Tool names in ZCode core (packages/core/src/tool/handlers/).
	ToolWrite        = "Write"
	ToolEdit         = "Edit"
	ToolApplyPatch   = "ApplyPatch"
	ToolMultiEdit    = "MultiEdit"
	ToolNotebookEdit = "NotebookEdit"
	ToolAgent        = "Agent"
	ToolTask         = "Task"
)

// FileModificationTools lists tool names in ZCode that create, edit, or delete files.
const ToolApplyPatchSnake = "apply_patch"

var FileModificationTools = []string{
	ToolWrite,
	ToolEdit,
	ToolApplyPatch,
	ToolMultiEdit,
	ToolNotebookEdit,
	"write",
	"edit",
	ToolApplyPatchSnake,
	"multi_edit",
	"notebook_edit",
}

// HookMatcher matches ZCode's HookMatcherConfigSchema (`matcher` optional, `hooks` non-empty).
type HookMatcher struct {
	Matcher string                       `json:"matcher,omitempty"`
	Hooks   []map[string]json.RawMessage `json:"hooks"`
}

// HookCommandEntry is the command-hook shape Entire writes into HookMatcher.Hooks.
type HookCommandEntry struct {
	Type      string `json:"type"`
	Command   string `json:"command"`
	TimeoutMs int    `json:"timeoutMs,omitempty"`
}

// baseHookInput decodes ZCode's BaseHookInput alongside its snake_case compatibility fields.
type baseHookInput struct {
	SessionID       string `json:"sessionId"`
	LegacySessionID string `json:"session_id"`
	TurnID          string `json:"turnId"`
	CWD             string `json:"cwd"`
	HookEventName   string `json:"hookEventName"`
	LegacyEventName string `json:"hook_event_name"`
}

func (b baseHookInput) resolvedSessionID() string {
	if b.SessionID != "" {
		return b.SessionID
	}
	return b.LegacySessionID
}

type sessionStartInput struct {
	baseHookInput

	Model  string `json:"model"`
	Source string `json:"source"`
}

type userPromptSubmitInput struct {
	baseHookInput

	Prompt string `json:"prompt"`
}

type toolUseInput struct {
	baseHookInput

	ToolCallID         string          `json:"toolCallId"`
	LegacyToolUseID    string          `json:"tool_use_id"`
	ToolName           string          `json:"toolName"`
	LegacyToolName     string          `json:"tool_name"`
	ToolInput          json.RawMessage `json:"toolInput"`
	LegacyToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse       json.RawMessage `json:"toolResponse"`
	LegacyToolResponse json.RawMessage `json:"tool_response"`
}

func (t toolUseInput) resolvedToolCallID() string {
	if t.ToolCallID != "" {
		return t.ToolCallID
	}
	return t.LegacyToolUseID
}

func (t toolUseInput) resolvedToolName() string {
	if t.ToolName != "" {
		return t.ToolName
	}
	return t.LegacyToolName
}

func (t toolUseInput) resolvedToolInput() json.RawMessage {
	if len(t.ToolInput) > 0 {
		return t.ToolInput
	}
	return t.LegacyToolInput
}

func (t toolUseInput) resolvedToolResponse() json.RawMessage {
	if len(t.ToolResponse) > 0 {
		return t.ToolResponse
	}
	return t.LegacyToolResponse
}

type stopInput struct {
	baseHookInput

	StopHookActive       bool   `json:"stopHookActive"`
	LegacyStopHookActive bool   `json:"stop_hook_active"`
	ResponsePreview      string `json:"responsePreview"`
	ResponseText         string `json:"responseText"`
}

// --- SQLite-backed JSONL transcript records ---

const (
	recordTypeSession = "session"
	recordTypeMessage = "message"

	roleUser      = "user"
	roleAssistant = "assistant"

	partTypeText = "text"
	partTypeTool = "tool"
)

// TranscriptLine unmarshals one line of a ZCode JSONL transcript snapshot.
type TranscriptLine struct {
	Type string `json:"type"`

	// Shared/session/message row columns.
	ID          string          `json:"id"`
	ProjectID   string          `json:"project_id,omitempty"`
	WorkspaceID *string         `json:"workspace_id,omitempty"`
	ParentID    *string         `json:"parent_id,omitempty"`
	Slug        string          `json:"slug,omitempty"`
	Directory   string          `json:"directory,omitempty"`
	Path        *string         `json:"path,omitempty"`
	Title       string          `json:"title,omitempty"`
	Version     string          `json:"version,omitempty"`
	Revert      json.RawMessage `json:"revert,omitempty"`
	SessionID   string          `json:"session_id,omitempty"`
	TimeCreated int64           `json:"time_created,omitempty"`
	TimeUpdated int64           `json:"time_updated,omitempty"`
	Sequence    *int64          `json:"sequence,omitempty"`

	// Message payload & parts (when Type == "message").
	Data  json.RawMessage  `json:"data,omitempty"`
	Parts []TranscriptPart `json:"parts,omitempty"`
}

// TranscriptPart mirrors one row of ZCode's `part` table inside a message line.
type TranscriptPart struct {
	ID          string          `json:"id"`
	MessageID   string          `json:"message_id"`
	SessionID   string          `json:"session_id"`
	TimeCreated int64           `json:"time_created"`
	TimeUpdated int64           `json:"time_updated"`
	Sequence    *int64          `json:"sequence,omitempty"`
	Data        json.RawMessage `json:"data"`
}

// MessageData decodes the subset of ZCode's `message.data` JSON used by CLI analyzers.
type MessageData struct {
	Role           string            `json:"role"`
	ModelID        string            `json:"modelId"`
	LegacyModelID  string            `json:"modelID"`
	ProviderID     string            `json:"providerId"`
	ModelSelection *ModelSelection   `json:"modelSelection,omitempty"`
	Synthetic      bool              `json:"synthetic,omitempty"`
	Visibility     string            `json:"visibility,omitempty"`
	Semantics      *MessageSemantics `json:"semantics,omitempty"`
	Tokens         *Tokens           `json:"tokens,omitempty"`
}

func (m MessageData) resolvedModel() string {
	if m.ModelID != "" {
		return m.ModelID
	}
	if m.LegacyModelID != "" {
		return m.LegacyModelID
	}
	if m.ModelSelection != nil && m.ModelSelection.ModelID != "" {
		return m.ModelSelection.ModelID
	}
	return ""
}

func (m MessageData) isHiddenOrSynthetic() bool {
	if m.Synthetic || m.Visibility == "model-only" {
		return true
	}
	if m.Semantics != nil {
		if m.Semantics.Origin == "agent_runtime" || m.Semantics.TranscriptVisibility == "hidden" {
			return true
		}
	}
	return false
}

// ModelSelection decodes ZCode's `modelSelection` object on user/assistant messages.
type ModelSelection struct {
	ProviderID string `json:"providerId"`
	ModelID    string `json:"modelId"`
}

// MessageSemantics decodes ZCode's `semantics` visibility metadata on message rows.
type MessageSemantics struct {
	Origin               string `json:"origin"`
	Kind                 string `json:"kind"`
	UIVisibility         string `json:"uiVisibility"`
	TranscriptVisibility string `json:"transcriptVisibility"`
}

// Tokens holds token counts recorded on ZCode assistant messages.
type Tokens struct {
	Total     int   `json:"total"`
	Input     int   `json:"input"`
	Output    int   `json:"output"`
	Reasoning int   `json:"reasoning"`
	Cache     Cache `json:"cache"`
}

// Cache holds prompt-cache token counts on ZCode assistant messages.
type Cache struct {
	Read  int `json:"read"`
	Write int `json:"write"`
}

// OutputWithReasoning returns output tokens with reasoning counted once.
func (t Tokens) OutputWithReasoning() int {
	if t.Total > 0 && t.Total == t.Input+t.Output+t.Cache.Read+t.Cache.Write {
		return t.Output
	}
	return t.Output + t.Reasoning
}

// PartData decodes the subset of ZCode's `part.data` JSON used by CLI analyzers.
type PartData struct {
	Type      string     `json:"type"`
	Text      string     `json:"text,omitempty"`
	Synthetic bool       `json:"synthetic,omitempty"`
	Ignored   bool       `json:"ignored,omitempty"`
	Tool      string     `json:"tool,omitempty"`
	CallID    string     `json:"callID,omitempty"`
	State     *ToolState `json:"state,omitempty"`
}

// ToolState decodes ZCode's discriminated union on tool parts.
type ToolState struct {
	Status   string             `json:"status"`
	Input    map[string]any     `json:"input,omitempty"`
	Output   string             `json:"output,omitempty"`
	Metadata *ToolStateMetadata `json:"metadata,omitempty"`
}

// ToolStateMetadata decodes ZCode's CompletedToolPartMetadata (`display`, `readFileState`, `files`).
type ToolStateMetadata struct {
	Display       *ToolDisplayPayload `json:"display,omitempty"`
	ReadFileState *ToolReadFileState  `json:"readFileState,omitempty"`
	Files         []ToolFileChange    `json:"files,omitempty"`
}

// ToolDisplayPayload decodes ZCode's `file_diff` display projection on Edit tool parts.
type ToolDisplayPayload struct {
	Kind     string `json:"kind"`
	FilePath string `json:"filePath"`
}

// ToolReadFileState decodes ZCode's post-write/edit file state metadata.
type ToolReadFileState struct {
	Path string `json:"path"`
}

// ToolFileChange decodes file entries on patch-style tool metadata/responses.
type ToolFileChange struct {
	FilePath string `json:"filePath"`
	MovePath string `json:"movePath,omitempty"`
	Type     string `json:"type,omitempty"`
}

// CondensedRole classifies condensed transcript items for summarization and explain output.
type CondensedRole string

const (
	CondensedRoleUser      CondensedRole = "user"
	CondensedRoleAssistant CondensedRole = "assistant"
	CondensedRoleTool      CondensedRole = "tool"
)

// CondensedItem is one logical user, assistant, or tool entry from a ZCode transcript.
type CondensedItem struct {
	Role     CondensedRole
	Text     string
	ToolName string
	ToolArgs map[string]any
}
