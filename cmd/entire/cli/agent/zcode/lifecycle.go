package zcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

var (
	_ agent.TranscriptPreparer = (*ZCodeAgent)(nil)
	_ agent.TranscriptFetcher  = (*ZCodeAgent)(nil)
)

// HookNames returns the CLI subcommand verbs supported under `entire hooks zcode`.
func (a *ZCodeAgent) HookNames() []string {
	return []string{
		HookNameSessionStart,
		HookNameUserPromptSubmit,
		HookNamePreToolUse,
		HookNamePostToolUse,
		HookNameStop,
	}
}

// ParseHookEvent translates a ZCode hook stdin payload into a normalized Entire Event.
//
// ZCode's hook payload carries an ephemeral 1-line `transcriptPath` inside `/tmp/zcode-hook-*`
// that ZCode deletes immediately after the hook returns. We therefore ignore that
// ephemeral path and resolve `SessionRef` to `.entire/tmp/zcode/<sessionID>.jsonl`,
// which `PrepareTranscript` populates from ZCode's SQLite session store.
func (a *ZCodeAgent) ParseHookEvent(ctx context.Context, hookName string, stdin io.Reader) (*agent.Event, error) {
	switch hookName {
	case HookNameSessionStart:
		return parseSessionStartEvent(ctx, stdin)
	case HookNameUserPromptSubmit:
		return parseUserPromptSubmitEvent(ctx, stdin)
	case HookNamePreToolUse:
		return parsePreToolUseEvent(ctx, stdin)
	case HookNamePostToolUse:
		return parsePostToolUseEvent(ctx, stdin)
	case HookNameStop:
		return parseStopEvent(ctx, stdin)
	default:
		return nil, nil //nolint:nilnil // Unknown hook verbs are harmless pass-throughs
	}
}

func parseSessionStartEvent(ctx context.Context, stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[sessionStartInput](stdin)
	if err != nil {
		return nil, err
	}
	sessionID := raw.resolvedSessionID()
	if sessionID == "" {
		return nil, nil //nolint:nilnil // Sessionless hook payload has no session to track
	}
	sessionRef, err := sessionTranscriptPath(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	eventType := agent.SessionStart
	if raw.Source == "compact" {
		eventType = agent.Compaction
	}
	return &agent.Event{
		Type:       eventType,
		SessionID:  sessionID,
		SessionRef: sessionRef,
		Model:      raw.Model,
		TurnID:     raw.TurnID,
		Timestamp:  time.Now(),
	}, nil
}

func parseUserPromptSubmitEvent(ctx context.Context, stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[userPromptSubmitInput](stdin)
	if err != nil {
		return nil, err
	}
	sessionID := raw.resolvedSessionID()
	if sessionID == "" {
		return nil, nil //nolint:nilnil // Sessionless hook payload has no session to track
	}
	sessionRef, err := sessionTranscriptPath(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.TurnStart,
		SessionID:  sessionID,
		SessionRef: sessionRef,
		Prompt:     raw.Prompt,
		TurnID:     raw.TurnID,
		Timestamp:  time.Now(),
	}, nil
}

func parsePreToolUseEvent(ctx context.Context, stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[toolUseInput](stdin)
	if err != nil {
		return nil, err
	}
	sessionID := raw.resolvedSessionID()
	if sessionID == "" {
		return nil, nil //nolint:nilnil // sessionless payload requires no lifecycle action
	}
	toolName := raw.resolvedToolName()
	if toolName != ToolAgent && toolName != ToolTask {
		return nil, nil //nolint:nilnil // Non-subagent PreToolUse requires no lifecycle action
	}
	toolCallID := safeToolUseID(raw.resolvedToolCallID())
	if toolCallID == "" {
		return nil, nil //nolint:nilnil // subagent start without toolCallId cannot bind a task record
	}
	sessionRef, err := sessionTranscriptPath(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.SubagentStart,
		SessionID:  sessionID,
		SessionRef: sessionRef,
		ToolUseID:  toolCallID,
		ToolInput:  raw.resolvedToolInput(),
		TurnID:     raw.TurnID,
		Timestamp:  time.Now(),
	}, nil
}

func parsePostToolUseEvent(ctx context.Context, stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[toolUseInput](stdin)
	if err != nil {
		return nil, err
	}
	sessionID := raw.resolvedSessionID()
	if sessionID == "" {
		return nil, nil //nolint:nilnil // sessionless payload requires no lifecycle action
	}
	toolName := raw.resolvedToolName()
	if toolName == ToolAgent || toolName == ToolTask {
		return parseSubagentPostToolUse(ctx, sessionID, raw)
	}
	if !slices.Contains(FileModificationTools, toolName) {
		return nil, nil //nolint:nilnil // Read-only or non-file tool
	}

	modified, created, deleted := extractToolUseFiles(toolName, raw.resolvedToolInput(), raw.resolvedToolResponse())
	if len(modified) == 0 && len(created) == 0 && len(deleted) == 0 {
		return nil, nil //nolint:nilnil // tool touched no identifiable file paths
	}
	sessionRef, err := sessionTranscriptPath(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:          agent.ToolUse,
		SessionID:     sessionID,
		SessionRef:    sessionRef,
		ModifiedFiles: modified,
		NewFiles:      created,
		DeletedFiles:  deleted,
		CWD:           raw.CWD,
		TurnID:        raw.TurnID,
		Timestamp:     time.Now(),
	}, nil
}

type agentToolOutput struct {
	Status    string `json:"status"`
	AgentID   string `json:"agentId"`
	AgentType string `json:"agentType"`
}

func parseSubagentPostToolUse(ctx context.Context, sessionID string, raw *toolUseInput) (*agent.Event, error) {
	var out agentToolOutput
	if resp := raw.resolvedToolResponse(); len(resp) > 0 {
		_ = json.Unmarshal(resp, &out) //nolint:errcheck // best-effort metadata decode
	}
	// ZCode P0 hooks have no SubagentStop event yet; skip async launch stubs so
	// they do not leave permanently in-flight task records.
	if out.Status == "async_launched" {
		return nil, nil //nolint:nilnil // async launch stub has no completion hook in ZCode P0
	}
	toolCallID := safeToolUseID(raw.resolvedToolCallID())
	subagentID := safeAgentID(out.AgentID)
	if toolCallID == "" && subagentID == "" {
		return nil, nil //nolint:nilnil // subagent completion without identifier cannot be recorded
	}
	sessionRef, err := sessionTranscriptPath(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:                          agent.SubagentEnd,
		SessionID:                     sessionID,
		SessionRef:                    sessionRef,
		ToolUseID:                     toolCallID,
		SubagentID:                    subagentID,
		SubagentType:                  out.AgentType,
		ToolInput:                     raw.resolvedToolInput(),
		SubagentLaunch:                agent.SubagentLaunchForeground,
		SubagentTranscriptUnavailable: true,
		TurnID:                        raw.TurnID,
		Timestamp:                     time.Now(),
	}, nil
}

func parseStopEvent(ctx context.Context, stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[stopInput](stdin)
	if err != nil {
		return nil, err
	}
	sessionID := raw.resolvedSessionID()
	if sessionID == "" {
		return nil, nil //nolint:nilnil // sessionless payload requires no lifecycle action
	}
	sessionRef, err := sessionTranscriptPath(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.TurnEnd,
		SessionID:  sessionID,
		SessionRef: sessionRef,
		TurnID:     raw.TurnID,
		Timestamp:  time.Now(),
	}, nil
}

// PrepareTranscript implements agent.TranscriptPreparer by exporting the latest
// full session transcript from ZCode's SQLite database into sessionRef.
func (a *ZCodeAgent) PrepareTranscript(ctx context.Context, sessionRef string) error {
	if _, err := agent.StatTranscriptFile(sessionRef); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to stat zcode transcript path %s: %w", sessionRef, err)
	}
	base := filepath.Base(sessionRef)
	if !strings.HasSuffix(base, ".jsonl") {
		return fmt.Errorf("invalid zcode transcript path (expected .jsonl): %s", sessionRef)
	}
	sessionID := strings.TrimSuffix(base, ".jsonl")
	if sessionID == "" {
		return fmt.Errorf("empty session ID in zcode transcript path: %s", sessionRef)
	}
	_, err := a.exportAndCacheSession(ctx, sessionID)
	return err
}

// FetchTranscript implements agent.TranscriptFetcher for on-demand session attachment.
func (a *ZCodeAgent) FetchTranscript(ctx context.Context, sessionID string) (string, error) {
	return a.exportAndCacheSession(ctx, sessionID)
}

func safeToolUseID(callID string) string {
	if callID == "" || validation.ValidateToolUseID(callID) == nil {
		return callID
	}
	return sanitizeIdentifier(callID)
}

func safeAgentID(agentID string) string {
	if agentID == "" || validation.ValidateAgentID(agentID) == nil {
		return agentID
	}
	return sanitizeIdentifier(agentID)
}

func sanitizeIdentifier(raw string) string {
	sanitized := strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '_'
	}, raw)
	sum := sha256.Sum256([]byte(raw))
	return sanitized + "-" + hex.EncodeToString(sum[:])[:12]
}

type writeOrEditResponse struct {
	Type     string           `json:"type"`
	FilePath string           `json:"filePath"`
	Files    []ToolFileChange `json:"files"`
}

func extractToolUseFiles(toolName string, inputRaw, responseRaw json.RawMessage) (modified, created, deleted []string) {
	addUnique := func(dst *[]string, rawPath string) {
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			return
		}
		resolved := resolveExistingAncestorSymlinks(trimmed)
		if !slices.Contains(*dst, resolved) {
			*dst = append(*dst, resolved)
		}
	}

	var resp writeOrEditResponse
	if len(responseRaw) > 0 && json.Unmarshal(responseRaw, &resp) == nil {
		if len(resp.Files) > 0 {
			for _, f := range resp.Files {
				switch f.Type {
				case "add", "create":
					addUnique(&created, f.FilePath)
				case "delete":
					addUnique(&deleted, f.FilePath)
				case "move":
					if f.MovePath != "" {
						addUnique(&created, f.MovePath)
						addUnique(&deleted, f.FilePath)
					} else {
						addUnique(&modified, f.FilePath)
					}
				default:
					addUnique(&modified, f.FilePath)
				}
			}
			return modified, created, deleted
		}
		if resp.FilePath != "" {
			if resp.Type == "create" {
				addUnique(&created, resp.FilePath)
			} else {
				addUnique(&modified, resp.FilePath)
			}
			return modified, created, deleted
		}
	}

	var inputMap map[string]any
	if len(inputRaw) > 0 && json.Unmarshal(inputRaw, &inputMap) == nil {
		for _, key := range []string{"file_path", "filePath", "notebook_path", "path"} {
			if s, ok := inputMap[key].(string); ok && s != "" {
				addUnique(&modified, s)
				return modified, created, deleted
			}
		}
		if (toolName == ToolApplyPatch || toolName == "apply_patch") && inputMap["patch_text"] != nil {
			if patchText, ok := inputMap["patch_text"].(string); ok {
				for _, p := range extractPathsFromPatchText(patchText) {
					addUnique(&modified, p)
				}
			}
		}
	}
	return modified, created, deleted
}

func extractPathsFromPatchText(patchText string) []string {
	var out []string
	for line := range strings.SplitSeq(patchText, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
			if after, ok := strings.CutPrefix(trimmed, prefix); ok {
				if p := strings.TrimSpace(after); p != "" && !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// resolveExistingAncestorSymlinks resolves symlinks on the deepest existing ancestor
// of an absolute path so macOS `/var/folders/...` matches `/private/var/folders/...`.
func resolveExistingAncestorSymlinks(p string) string {
	if !filepath.IsAbs(p) {
		return p
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	suffix := filepath.Base(p)
	dir := filepath.Dir(p)
	for {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		suffix = filepath.Join(filepath.Base(dir), suffix)
		dir = parent
	}
}
