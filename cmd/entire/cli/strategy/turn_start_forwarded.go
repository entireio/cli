package strategy

import (
	"context"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// Some agents run other agents' hooks as well as their own: Cursor and Devin
// both run the hooks in .claude/settings.json. When Entire is installed for
// both, each prompt is reported twice for one session, by hooks that name
// different agents, in either order.

// promptReportedByOther reports whether another agent's hook reported the
// prompt with this key just now.
func promptReportedByOther(state *SessionState, promptKey string, agentType types.AgentType) bool {
	return promptKey != "" && state.LastPromptKey == promptKey && state.LastPromptAgent != agentType &&
		state.LastTurnStartAt != nil && time.Since(*state.LastTurnStartAt) < turnStartDedupeWindow
}

// claimPrompt reports whether another agent's hook already reported this
// prompt, and otherwise remembers it as the last one reported. Call it before
// claimTurnStart, which updates the time it reads. The same agent reporting the
// same prompt again is the user repeating it.
func claimPrompt(state *SessionState, dedupe turnDedupe) bool {
	if promptReportedByOther(state, dedupe.promptKey, dedupe.agentType) {
		return true
	}
	if dedupe.promptKey != "" {
		state.LastPromptKey = dedupe.promptKey
		state.LastPromptAgent = dedupe.agentType
	}
	return false
}

// IsForwardedTurnStart reports whether a turn start only repeats, from another
// agent's hook, the one the session's owner reported for the turn now running.
// Handling it would replace the owner's transcript position with that of an
// agent that has no transcript here. A hook whose transcript path proves its
// agent owns the session is never forwarded.
func IsForwardedTurnStart(ctx context.Context, sessionID string, agentType types.AgentType, transcriptPath, prompt string) bool {
	state, err := LoadSessionState(ctx, sessionID)
	if err != nil || state == nil || state.AgentType == "" || state.AgentType == agentType {
		return false
	}
	if owner, changed := correctSessionAgentType(ctx, state.AgentType, transcriptPath); changed && owner == agentType {
		return false
	}
	return state.Phase.IsActive() && state.LastPromptAgent == state.AgentType &&
		promptReportedByOther(state, turnStartKey(sessionID, prompt, ""), agentType)
}
