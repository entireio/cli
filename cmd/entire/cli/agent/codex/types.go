package codex

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
)

// HooksFile represents the .codex/hooks.json structure.
type HooksFile struct {
	Hooks HookEvents `json:"hooks"`
}

// HookEvents contains the hook configurations by event type.
type HookEvents struct {
	SessionStart     []MatcherGroup `json:"SessionStart,omitempty"`
	SessionEnd       []MatcherGroup `json:"SessionEnd,omitempty"`
	UserPromptSubmit []MatcherGroup `json:"UserPromptSubmit,omitempty"`
	Stop             []MatcherGroup `json:"Stop,omitempty"`
	PreToolUse       []MatcherGroup `json:"PreToolUse,omitempty"`
	PostToolUse      []MatcherGroup `json:"PostToolUse,omitempty"`
	SubagentStart    []MatcherGroup `json:"SubagentStart,omitempty"`
	SubagentStop     []MatcherGroup `json:"SubagentStop,omitempty"`
}

// MatcherGroup groups hooks under an optional matcher pattern.
type MatcherGroup struct {
	Matcher *string     `json:"matcher"`
	Hooks   []HookEntry `json:"hooks"`
}

// HookEntry represents a single hook command in the config.
type HookEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	// CommandWindows is Codex's native Windows form. It is written only when
	// this host cannot run the sh wrapper at all (see agent.UseWindowsProductionHooks),
	// so Codex has a field it runs on Windows even where `command` does not.
	CommandWindows string `json:"commandWindows,omitempty"`
	Timeout        int    `json:"timeout,omitempty"`

	// read is the handler exactly as hooks.json held it. Entire models only
	// the fields it writes, so re-encoding a handler would drop async,
	// statusMessage, a "timeout": 0 and anything Codex adds later whenever
	// Entire rewrites the file. A handler whose modeled fields still match
	// read is written back as read; one whose modeled fields Entire changed
	// keeps the fields of read that Entire does not model.
	read json.RawMessage
}

// hookEntryJSON is HookEntry without its JSON methods.
type hookEntryJSON HookEntry

// commandWindowsAlias is the other spelling Codex accepts for commandWindows
// (codexCommandHandler reads both). Codex rejects a handler that has both.
const commandWindowsAlias = "command_windows"

// decodeHookEntry decodes a handler's modeled fields. A handler that sets
// commandWindows only through its alias gets it from the alias, so Entire
// compares and updates the field the handler already has instead of adding
// the canonical spelling beside it.
func decodeHookEntry(data []byte) (hookEntryJSON, error) {
	var fields hookEntryJSON
	if err := json.Unmarshal(data, &fields); err != nil {
		return hookEntryJSON{}, err //nolint:wrapcheck // returned to encoding/json, which adds the context
	}
	if fields.CommandWindows == "" {
		var alias struct {
			CommandWindows string `json:"command_windows"`
		}
		if json.Unmarshal(data, &alias) == nil {
			fields.CommandWindows = alias.CommandWindows
		}
	}
	return fields, nil
}

func (e *HookEntry) UnmarshalJSON(data []byte) error {
	fields, err := decodeHookEntry(data)
	if err != nil {
		return err
	}
	*e = HookEntry(fields)
	e.read = slices.Clone(data)
	return nil
}

func (e HookEntry) MarshalJSON() ([]byte, error) {
	modeled, err := jsonutil.MarshalWithNoHTMLEscape(hookEntryJSON(e))
	if err != nil || e.read == nil {
		return modeled, err //nolint:wrapcheck // returned to encoding/json, which adds the context
	}
	if read, err := decodeHookEntry(e.read); err == nil && read.Type == e.Type && read.Command == e.Command &&
		read.CommandWindows == e.CommandWindows && read.Timeout == e.Timeout {
		return slices.Clone(e.read), nil
	}
	return withUnmodeledFields(e.read, modeled)
}

// hookEntryKeys are the keys HookEntry models, commandWindows under both of
// its spellings.
var hookEntryKeys = []string{"type", "command", "commandWindows", commandWindowsAlias, "timeout"}

// withUnmodeledFields returns the modeled fields with every other field of
// read beside them. encoding/json matches keys without regard to case, so a
// read key that folds to a modeled one is a modeled field too and is replaced.
// So is the alias of commandWindows: the modeled field carries its value.
func withUnmodeledFields(read, modeled []byte) ([]byte, error) {
	fields, readIsObject := decodeObject(read)
	modeledFields, modeledIsObject := decodeObject(modeled)
	if !readIsObject || !modeledIsObject {
		return modeled, nil
	}
	maps.DeleteFunc(fields, func(key string, _ json.RawMessage) bool {
		return slices.ContainsFunc(hookEntryKeys, func(modeledKey string) bool { return strings.EqualFold(key, modeledKey) })
	})
	maps.Copy(fields, modeledFields)
	return jsonutil.MarshalWithNoHTMLEscape(fields) //nolint:wrapcheck // returned to encoding/json, which adds the context
}

// decodeObject decodes a JSON object, reporting false for anything else,
// including null.
func decodeObject(data []byte) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	err := json.Unmarshal(data, &fields)
	return fields, err == nil && fields != nil
}

// sessionInfoRaw is the JSON structure shared by the session-scoped hooks,
// SessionStart and SessionEnd, which differ only in the event they represent.
//
// SessionEnd's payload is a strict subset: it carries no model or
// permission_mode (it fires after teardown, not within a turn), and swaps
// `source` for a `reason` that is the constant "other" in Codex today, so it
// cannot distinguish quit from /clear. Unmarshalling is not strict, so the
// absent fields simply stay zero.
type sessionInfoRaw struct {
	SessionID      string  `json:"session_id"`
	TranscriptPath *string `json:"transcript_path"` // nullable (ephemeral mode)
	CWD            string  `json:"cwd"`
	HookEventName  string  `json:"hook_event_name"`
	Model          string  `json:"model"`
	PermissionMode string  `json:"permission_mode"`
	Source         string  `json:"source"` // SessionStart: "startup", "resume", "clear"
}

// userPromptSubmitRaw is the JSON structure from UserPromptSubmit hooks.
type userPromptSubmitRaw struct {
	SessionID      string  `json:"session_id"`
	TurnID         string  `json:"turn_id"`
	TranscriptPath *string `json:"transcript_path"` // nullable
	CWD            string  `json:"cwd"`
	HookEventName  string  `json:"hook_event_name"`
	Model          string  `json:"model"`
	PermissionMode string  `json:"permission_mode"`
	Prompt         string  `json:"prompt"`
}

// postToolUseRaw is the JSON structure from PostToolUse hooks.
// Schema source: codex-rs/hooks/src/schema.rs PostToolUseCommandInput.
// We only consume the fields we need; unknown fields are ignored.
type postToolUseRaw struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath *string         `json:"transcript_path"`
	CWD            string          `json:"cwd"`
	Model          string          `json:"model"`
	ToolName       string          `json:"tool_name"`
	ToolUseID      string          `json:"tool_use_id"`
	ToolInput      json.RawMessage `json:"tool_input"`
	// AgentID is set for a call a spawned subagent made. session_id is the
	// root thread's even then, so this is how such a call is told apart.
	AgentID string `json:"agent_id"`
}

// applyPatchToolInput is the tool_input shape for apply_patch.
// Codex serializes the patch envelope as a single string under "command".
type applyPatchToolInput struct {
	Command string `json:"command"`
}

// stopRaw is the JSON structure from Stop hooks.
type stopRaw struct {
	SessionID            string  `json:"session_id"`
	TurnID               string  `json:"turn_id"`
	TranscriptPath       *string `json:"transcript_path"` // nullable
	CWD                  string  `json:"cwd"`
	HookEventName        string  `json:"hook_event_name"`
	Model                string  `json:"model"`
	PermissionMode       string  `json:"permission_mode"`
	StopHookActive       bool    `json:"stop_hook_active"`
	LastAssistantMessage *string `json:"last_assistant_message"` // nullable
}

// derefString safely dereferences a nullable string pointer.
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// subagentStartRaw is Codex's SubagentStart payload
// (codex-rs/hooks/schema/generated/subagent-start.command.input.schema.json).
//
// session_id is the identity shared by the root thread and all descendants — the
// user's session — while agent_id is this subagent thread's own id.
type subagentStartRaw struct {
	SessionID      string  `json:"session_id"`
	AgentID        string  `json:"agent_id"`
	AgentType      string  `json:"agent_type"`
	TranscriptPath *string `json:"transcript_path"` // nullable; parent rollout
	CWD            string  `json:"cwd"`
	HookEventName  string  `json:"hook_event_name"`
	Model          string  `json:"model"`
	PermissionMode string  `json:"permission_mode"`
	TurnID         string  `json:"turn_id"`
}

// subagentStopRaw is Codex's SubagentStop payload
// (codex-rs/hooks/schema/generated/subagent-stop.command.input.schema.json).
//
// Note the two transcripts: transcript_path is the parent thread's rollout,
// agent_transcript_path is the subagent's own.
type subagentStopRaw struct {
	SessionID            string  `json:"session_id"`
	AgentID              string  `json:"agent_id"`
	AgentType            string  `json:"agent_type"`
	TranscriptPath       *string `json:"transcript_path"`       // nullable; parent rollout
	AgentTranscriptPath  *string `json:"agent_transcript_path"` // nullable; subagent rollout
	LastAssistantMessage *string `json:"last_assistant_message"`
	CWD                  string  `json:"cwd"`
	HookEventName        string  `json:"hook_event_name"`
	Model                string  `json:"model"`
	PermissionMode       string  `json:"permission_mode"`
	TurnID               string  `json:"turn_id"`
}
