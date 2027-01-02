package grok

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	transcriptlib "github.com/entireio/cli/transcript"
)

// ParseHookEvent translates a Grok hook into a normalized lifecycle Event.
// Returns nil when the hook carries no lifecycle significance.
func (g *GrokAgent) ParseHookEvent(ctx context.Context, hookName string, stdin io.Reader) (*agent.Event, error) {
	switch hookName {
	case HookNameSessionStart:
		return g.parseSessionStart(ctx, stdin)
	case HookNameUserPromptSubmit:
		return g.parseTurnStart(ctx, stdin)
	case HookNameStop:
		return g.parseStop(stdin)
	case HookNameStopCancelled:
		return g.parseStopCancelled(stdin)
	case HookNameStopFailure:
		return g.parseStopFailure(stdin)
	case HookNameSessionEnd:
		return g.parseSessionEnd(stdin)
	case HookNamePreCompact:
		return g.parseCompaction(stdin)
	case HookNameSubagentStart:
		return g.parseSubagentStart(stdin)
	case HookNameSubagentStop:
		return g.parseSubagentStop(stdin)
	case HookNamePostToolUse:
		return g.parseToolUse(stdin)
	default:
		return nil, nil //nolint:nilnil // unknown hooks have no lifecycle action
	}
}

// parseTime converts Grok's RFC3339 timestamp, falling back to now.
func parseTime(s string) time.Time {
	if s == "" {
		return time.Now()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Now()
}

// sessionRef returns the transcript path. SessionStart and UserPromptSubmit
// payloads carry none, so it is derived from the launch directory (cwd, which
// names the session group; workspaceRoot can differ) and the session ID.
func (g *GrokAgent) sessionRef(ctx context.Context, in baseHookInput) string {
	if in.TranscriptPath != "" {
		return in.TranscriptPath
	}
	if in.CWD == "" || in.SessionID == "" {
		return ""
	}
	if runsAgentHost() {
		return g.agentHostSessionRef(in.CWD, in.SessionID, in.SubagentType != "")
	}
	store, err := agent.OpenSessionStore(g, in.CWD)
	if err != nil {
		logging.Warn(ctx, "grok: failed to resolve session directory", "err", err)
		return ""
	}
	_, path, err := store.SessionFile(in.SessionID)
	if err != nil {
		logging.Warn(ctx, "grok: refusing session ID", "err", err)
		return ""
	}
	return path
}

func (g *GrokAgent) parseSessionStart(ctx context.Context, stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[sessionStartInput](stdin)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.SessionStart,
		SessionID:  raw.SessionID,
		SessionRef: g.sessionRef(ctx, raw.baseHookInput),
		Timestamp:  parseTime(raw.Timestamp),
	}, nil
}

func (g *GrokAgent) parseTurnStart(ctx context.Context, stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[userPromptSubmitInput](stdin)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.TurnStart,
		SessionID:  raw.SessionID,
		SessionRef: g.sessionRef(ctx, raw.baseHookInput),
		Prompt:     transcriptlib.UnwrapGrokPrompt(raw.Prompt),
		Model:      g.agentHostModel(raw.SessionID),
		Timestamp:  parseTime(raw.Timestamp),
	}, nil
}

// isTeardownStop reports whether a Stop payload is the one Grok sends when the
// session shuts down, after SessionEnd, rather than when a turn ends. Only a
// turn's Stop carries a promptId.
func isTeardownStop(reason, promptID string) bool {
	return reason == "shutdown" || reason == "channel_closed" || promptID == ""
}

func (g *GrokAgent) parseStop(stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[stopInput](stdin)
	if err != nil {
		return nil, err
	}
	if isTeardownStop(raw.Reason, raw.PromptID) {
		return nil, nil //nolint:nilnil // teardown Stop is observe-only; SessionEnd covers it
	}
	return &agent.Event{
		Type:       agent.TurnEnd,
		SessionID:  raw.SessionID,
		SessionRef: raw.TranscriptPath,
		Timestamp:  parseTime(raw.Timestamp),
	}, nil
}

// parseStopCancelled maps an interrupted turn to TurnEnd: Grok sends
// StopCancelled instead of Stop when the user interrupts, declines a
// permission or a turn limit is hit.
func (g *GrokAgent) parseStopCancelled(stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[stopCancelledInput](stdin)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.TurnEnd,
		SessionID:  raw.SessionID,
		SessionRef: raw.TranscriptPath,
		Timestamp:  parseTime(raw.Timestamp),
	}, nil
}

// parseStopFailure maps an API-errored turn to TurnEnd, for the same reason as
// parseStopCancelled: Stop does not fire.
func (g *GrokAgent) parseStopFailure(stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[stopFailureInput](stdin)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.TurnEnd,
		SessionID:  raw.SessionID,
		SessionRef: raw.TranscriptPath,
		Timestamp:  parseTime(raw.Timestamp),
	}, nil
}

func (g *GrokAgent) parseSessionEnd(stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[sessionEndInput](stdin)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.SessionEnd,
		SessionID:  raw.SessionID,
		SessionRef: raw.TranscriptPath,
		Timestamp:  parseTime(raw.Timestamp),
	}, nil
}

func (g *GrokAgent) parseCompaction(stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[compactInput](stdin)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:       agent.Compaction,
		SessionID:  raw.SessionID,
		SessionRef: raw.TranscriptPath,
		Timestamp:  parseTime(raw.Timestamp),
	}, nil
}

// parseSubagentStart yields no event. The hook fires in the parent without a
// tool-use ID, and the child is a session of its own whose work is recorded at
// its own turn end (see ResolveSubagentSession).
func (g *GrokAgent) parseSubagentStart(stdin io.Reader) (*agent.Event, error) {
	if _, err := agent.ReadAndParseHookInput[subagentInput](stdin); err != nil {
		return nil, err
	}
	return nil, nil //nolint:nilnil // valid payload, no lifecycle action
}

// parseSubagentStop maps subagent_stop to the child's TurnEnd. It fires in the
// child, with the child's session ID, in place of Stop. Turn end then records
// the work as a task of the parent.
func (g *GrokAgent) parseSubagentStop(stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[subagentInput](stdin)
	if err != nil {
		return nil, err
	}
	return &agent.Event{
		Type:         agent.TurnEnd,
		SessionID:    raw.SessionID,
		SessionRef:   raw.TranscriptPath,
		SubagentType: raw.SubagentType,
		Timestamp:    parseTime(raw.Timestamp),
	}, nil
}

// parseToolUse reports mid-turn file writes so the framework can attribute
// files to a commit the agent makes before its turn ends.
//
// Returns nil for tools that touched no file, which is most of them.
func (g *GrokAgent) parseToolUse(stdin io.Reader) (*agent.Event, error) {
	raw, err := agent.ReadAndParseHookInput[toolUseInput](stdin)
	if err != nil {
		return nil, err
	}
	path := toolUsePath(raw)
	if path == "" {
		return nil, nil //nolint:nilnil // no file touched, no lifecycle action
	}
	// Grok 2 joins two IDs for the call with a newline; the first identifies it.
	toolUseID, _, _ := strings.Cut(raw.ToolUseID, "\n")
	return &agent.Event{
		Type:          agent.ToolUse,
		SessionID:     raw.SessionID,
		SessionRef:    raw.TranscriptPath,
		ToolUseID:     toolUseID,
		CWD:           raw.CWD,
		ModifiedFiles: []string{path},
		Timestamp:     parseTime(raw.Timestamp),
	}, nil
}

// toolUsePath returns the file a tool call changed. Tools that only read name
// a file in their input too, so the input counts only for a tool that writes.
func toolUsePath(raw *toolUseInput) string {
	var result toolResultPaths
	if json.Unmarshal(raw.ToolResult, &result) == nil && result.EditsApplied.AbsolutePath != "" {
		return result.EditsApplied.AbsolutePath
	}
	switch raw.ToolName {
	case "write", "search_replace", "hashline_edit":
		var input toolInputPaths
		if json.Unmarshal(raw.ToolInput, &input) == nil {
			return input.FilePath
		}
	}
	return ""
}
