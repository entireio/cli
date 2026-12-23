package copilotcli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/logging"
)

// subagentSessionIDPrefix is the prefix older Copilot releases used when they
// reused a Task tool-use id as the sessionId on child lifecycle hooks. Current
// releases use a child UUID instead; buildAgentStop detects that shape from its
// parent transcript path.
const subagentSessionIDPrefix = "toolu_"

// isSubagentSessionID reports whether a Copilot sessionId uses the historical
// child tool-use-id shape rather than a real interactive session ID.
func isSubagentSessionID(sessionID string) bool {
	return strings.HasPrefix(sessionID, subagentSessionIDPrefix)
}

// Ensure CopilotCLIAgent implements HookSupport at compile time.
var (
	_ agent.HookSupport       = (*CopilotCLIAgent)(nil)
	_ agent.HookConfigLocator = (*CopilotCLIAgent)(nil)
)

// Copilot CLI hook names - these become subcommands under `entire hooks copilot-cli`
const (
	HookNameUserPromptSubmitted = "user-prompt-submitted"
	HookNameSessionStart        = "session-start"
	HookNameAgentStop           = "agent-stop"
	HookNameSessionEnd          = "session-end"
	HookNameSubagentStart       = "subagent-start"
	HookNameSubagentStop        = "subagent-stop"
	HookNamePreToolUse          = "pre-tool-use"
	HookNamePostToolUse         = "post-tool-use"
	HookNameErrorOccurred       = "error-occurred"
)

// HookNames returns all hook verbs Copilot CLI supports.
// These become subcommands: entire hooks copilot-cli <verb>
func (c *CopilotCLIAgent) HookNames() []string {
	return []string{
		HookNameUserPromptSubmitted,
		HookNameSessionStart,
		HookNameAgentStop,
		HookNameSessionEnd,
		HookNameSubagentStart,
		HookNameSubagentStop,
		HookNamePreToolUse,
		HookNamePostToolUse,
		HookNameErrorOccurred,
	}
}

// ParseHookEvent translates a Copilot CLI hook into a normalized lifecycle Event.
// Returns nil if the hook has no lifecycle significance (pass-through hooks).
//
// For VS Code payloads (detected via hookEventName), the event name is validated
// against the CLI subcommand. Mismatches are silently skipped to avoid processing
// a payload that doesn't match the hook being invoked.
func (c *CopilotCLIAgent) ParseHookEvent(ctx context.Context, hookName string, stdin io.Reader) (*agent.Event, error) {
	// Pass-through hooks: skip immediately without reading stdin.
	switch hookName {
	case HookNamePreToolUse, HookNamePostToolUse, HookNameErrorOccurred:
		return nil, nil //nolint:nilnil // Pass-through hooks have no lifecycle action
	}

	// For lifecycle hooks, read and parse the envelope first so we can
	// validate VS Code hookEventName before constructing an event.
	env, err := c.readHookEnvelope(stdin)
	if err != nil {
		return nil, err
	}

	// VS Code payloads: validate hookEventName matches the CLI subcommand.
	if env.Host == HostVSCode && env.HookEventName != "" {
		if !validateVSCodeEvent(env, hookName) {
			logging.Debug(ctx, "copilot-cli: skipping VS Code event with mismatched hookEventName",
				"hookEventName", env.HookEventName, "hookName", hookName)
			return nil, nil //nolint:nilnil // Mismatched VS Code event — skip silently.
		}
	}

	// Older Copilot releases fire per-turn/session lifecycle hooks for children
	// using the Task tool-use id (e.g. "toolu_…") as the sessionId.
	// Those must NOT spin up a top-level Entire session: the subagent never gets
	// a matching stop for that id, so the phantom session would stay "active"
	// forever after the user commits. The subagent's work is still captured via
	// the main session's subagentStop → task record path, so we drop only the
	// session-lifecycle hooks here and
	// leave subagentStop itself to run.
	if hookName != HookNameSubagentStop && hookName != HookNameSubagentStart && isSubagentSessionID(env.SessionID) {
		logging.Debug(ctx, "copilot-cli: skipping lifecycle event for subagent session",
			"sessionID", env.SessionID, "hook", hookName)
		return nil, nil //nolint:nilnil // Subagent lifecycle hook — no top-level session action.
	}

	switch hookName {
	case HookNameUserPromptSubmitted:
		return c.buildUserPromptSubmitted(ctx, env), nil
	case HookNameSessionStart:
		return c.buildSessionStart(env), nil
	case HookNameAgentStop:
		return c.buildAgentStop(ctx, env), nil
	case HookNameSessionEnd:
		return c.buildSessionEnd(env), nil
	case HookNameSubagentStart:
		// Current Copilot start payloads identify only the parent and agent type;
		// concurrent same-type children are indistinguishable until stop provides
		// agentId. The parent transcript then supplies the stable task ID.
		return nil, nil //nolint:nilnil // Start has no safe correlation identity.
	case HookNameSubagentStop:
		return c.buildSubagentStop(ctx, env), nil
	default:
		logging.Debug(ctx, "copilot-cli: ignoring unknown hook", "hook", hookName)
		return nil, nil //nolint:nilnil // Unknown hooks have no lifecycle action
	}
}

// --- Internal event builders (envelope already parsed) ---

func (c *CopilotCLIAgent) buildUserPromptSubmitted(ctx context.Context, env *hookEnvelope) *agent.Event {
	transcriptRef := env.TranscriptPath
	if transcriptRef == "" {
		transcriptRef = c.resolveTranscriptRef(ctx, env.SessionID)
	}

	return &agent.Event{
		Type:       agent.TurnStart,
		SessionID:  env.SessionID,
		SessionRef: transcriptRef,
		Prompt:     env.Prompt,
		Timestamp:  env.Timestamp,
	}
}

func (c *CopilotCLIAgent) buildSessionStart(env *hookEnvelope) *agent.Event {
	return &agent.Event{
		Type:      agent.SessionStart,
		SessionID: env.SessionID,
		Timestamp: env.Timestamp,
	}
}

func (c *CopilotCLIAgent) buildAgentStop(ctx context.Context, env *hookEnvelope) *agent.Event {
	// Current Copilot children emit their own agentStop with the child UUID as
	// sessionId but the parent's transcriptPath. A child userPromptSubmitted may
	// already have created transient Entire state; end that state without
	// scanning the parent transcript as if it belonged to the child.
	if c.isSubagentAgentStop(env) {
		return &agent.Event{
			Type:      agent.SessionEnd,
			SessionID: env.SessionID,
			Timestamp: env.Timestamp,
		}
	}

	var model string
	if env.TranscriptPath != "" {
		model = ExtractModelFromTranscript(ctx, env.TranscriptPath)
	}

	return &agent.Event{
		Type:       agent.TurnEnd,
		SessionID:  env.SessionID,
		SessionRef: env.TranscriptPath,
		Model:      model,
		Timestamp:  env.Timestamp,
	}
}

func (c *CopilotCLIAgent) isSubagentAgentStop(env *hookEnvelope) bool {
	if env.SessionID == "" || env.TranscriptPath == "" {
		return false
	}
	store, err := agent.OpenSessionStore(c, env.CWD)
	if err != nil {
		return false
	}
	actualName, err := store.Name(env.TranscriptPath)
	if err != nil {
		return false
	}
	expectedName, _, err := store.SessionFile(env.SessionID)
	return err == nil && actualName != expectedName
}

func (c *CopilotCLIAgent) buildSessionEnd(env *hookEnvelope) *agent.Event {
	return &agent.Event{
		Type:      agent.SessionEnd,
		SessionID: env.SessionID,
		Timestamp: env.Timestamp,
	}
}

func (c *CopilotCLIAgent) buildSubagentStop(ctx context.Context, env *hookEnvelope) *agent.Event {
	evidence, ok := c.readSubagentEvidence(ctx, env)
	if !ok {
		return nil
	}
	subagentType := env.AgentType
	if subagentType == "" {
		subagentType = env.AgentName
	}
	if subagentType == "" {
		subagentType = evidence.SubagentType
	}
	description := env.AgentDescription
	if description == "" {
		description = evidence.TaskDescription
	}
	return &agent.Event{
		Type:                          agent.SubagentEnd,
		SessionID:                     env.SessionID,
		SessionRef:                    env.TranscriptPath,
		Timestamp:                     env.Timestamp,
		ToolUseID:                     evidence.ToolUseID,
		SubagentID:                    evidence.AgentID,
		SubagentType:                  subagentType,
		TaskDescription:               description,
		ModifiedFiles:                 evidence.Files,
		Final:                         true,
		CompletionWithoutLaunch:       true,
		SubagentTranscriptUnavailable: true,
	}
}

func (c *CopilotCLIAgent) readSubagentEvidence(ctx context.Context, env *hookEnvelope) (subagentEvidence, bool) {
	if env.SessionID == "" || (env.AgentID == "" && env.AgentName == "") || env.TranscriptPath == "" {
		return subagentEvidence{}, false
	}
	// No ValidateSessionID here: store.SessionFile below validates as its first
	// statement, and a second copy reads as "the store does not" — the belief
	// TestResolveSessionFileCallersAreSanctioned exists to remove.
	store, err := agent.OpenSessionStore(c, env.CWD)
	if err != nil {
		logging.Warn(ctx, "copilot-cli: cannot open session store for subagent stop", "err", err)
		return subagentEvidence{}, false
	}
	name, err := store.Name(env.TranscriptPath)
	if err != nil {
		logging.Warn(ctx, "copilot-cli: rejecting subagent stop transcript outside session store", "err", err)
		return subagentEvidence{}, false
	}
	expectedName, _, err := store.SessionFile(env.SessionID)
	if err != nil || name != expectedName {
		logging.Warn(ctx, "copilot-cli: rejecting subagent stop transcript with unexpected layout",
			"sessionID", env.SessionID)
		return subagentEvidence{}, false
	}
	raw, err := store.ReadFile(name)
	if err != nil {
		logging.Warn(ctx, "copilot-cli: cannot read parent transcript for subagent stop", "err", err)
		return subagentEvidence{}, false
	}
	events, err := parseEventsFromBytes(raw)
	if err != nil {
		logging.Warn(ctx, "copilot-cli: cannot parse parent transcript for subagent stop", "err", err)
		return subagentEvidence{}, false
	}
	return extractSubagentEvidence(events, env.AgentID, env.AgentName)
}

func (c *CopilotCLIAgent) readHookEnvelope(stdin io.Reader) (*hookEnvelope, error) {
	// Stream one JSON value rather than io.ReadAll so the hook never blocks
	// waiting for stdin EOF that some agents don't send on Windows (issue #1398).
	raw, err := agent.ReadHookInputRaw(stdin)
	if err != nil {
		return nil, fmt.Errorf("read hook input: %w", err)
	}
	return parseHookEnvelope(raw)
}

// resolveTranscriptRef computes the transcript path from the session ID.
// Copilot CLI stores transcripts at ~/.copilot/session-state/<sessionId>/events.jsonl.
// The userPromptSubmitted hook does not include a transcriptPath field, so we compute it.
func (c *CopilotCLIAgent) resolveTranscriptRef(ctx context.Context, sessionID string) string {
	// GetSessionDir ignores the repoPath parameter for Copilot CLI since session
	// state is always in ~/.copilot/session-state/ (not repo-specific).
	//
	// Through the store, not c.ResolveSessionFile directly: sessionID is the raw
	// hook payload's, Copilot's resolver puts it in a DIRECTORY position, and
	// SessionFile is where that ID is validated and the result confirmed to be
	// inside the store. See the contract on agent.Agent.ResolveSessionFile.
	store, err := agent.OpenSessionStore(c, "")
	if err != nil {
		logging.Warn(ctx, "copilot-cli: failed to resolve transcript path", "sessionID", sessionID, "err", err)
		return ""
	}
	_, absPath, err := store.SessionFile(sessionID)
	if err != nil {
		logging.Warn(ctx, "copilot-cli: refusing unsafe transcript path", "sessionID", sessionID, "err", err)
		return ""
	}
	return absPath
}

// HookParseIsReadOnly implements agent.ReadOnlyHookParser: ParseHookEvent
// reads the hook payload and the agent's own files only.
func (c *CopilotCLIAgent) HookParseIsReadOnly() {}

var _ agent.ReadOnlyHookParser = (*CopilotCLIAgent)(nil)
