package agent

import (
	"errors"
	"fmt"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// TurnAnchorVersion is the version written into every turn anchor. Bump it
// only for a change a v1 parser would misread; adding a format means parsers
// accept both, since old anchors stay in stored session logs forever.
const TurnAnchorVersion = 1

// TurnAnchorInjector is a ContextInjector whose injected text the agent stores
// in its own transcript, as a separate entry, on every turn, and keeps through
// resume, fork and compaction. Only these agents get the per-turn anchor
// (FormatTurnAnchor): the anchor exists to be found again in the stored
// session log, so injecting it where the text is not stored (OpenCode applies
// its injection to the system prompt) would spend model context for nothing.
//
// Verified 2026-11-24 for Claude Code (an `attachment` of type
// `hook_additional_context` with a `uuid`), Codex (a developer message) and Pi
// (a `custom_message` of type `entire-context`).
type TurnAnchorInjector interface {
	ContextInjector

	// StoresInjectedContext reports that the agent persists injected context
	// in its transcript on every turn.
	StoresInjectedContext() bool
}

// AsTurnAnchorInjector returns ag as a TurnAnchorInjector when it implements
// the interface. Callers still check StoresInjectedContext.
func AsTurnAnchorInjector(ag Agent) (TurnAnchorInjector, bool) {
	return builtinCapability[TurnAnchorInjector](ag)
}

// FormatTurnAnchor renders the model-facing anchor that ties a turn in the
// agent's session log to Entire's session state:
//
//	<entire-anchor v="1" session="claude-code:6f1d0c2e-…" turn="a1b2c3d4e5f6"/>
//
// session is `<agent name>:<agent session ID>` (session state is keyed by the
// agent session ID alone; the name keeps agents apart for readers), and turn
// is the TurnID that session state generated for the turn that is starting
// (the same value checkpoint metadata records as turn_id). The anchor is a
// single line with a fixed attribute order and no escaping, so a parser can
// match it exactly; values that would need escaping are refused instead, and
// the caller injects no anchor for that turn.
func FormatTurnAnchor(agentName types.AgentName, agentSessionID, turnID string) (string, error) {
	if !isTurnAnchorToken(string(agentName)) {
		return "", fmt.Errorf("agent name %q cannot be used in a turn anchor", agentName)
	}
	if !isTurnAnchorToken(agentSessionID) {
		return "", errors.New("agent session ID cannot be used in a turn anchor")
	}
	if !isTurnAnchorToken(turnID) {
		return "", errors.New("turn ID cannot be used in a turn anchor")
	}
	return fmt.Sprintf(`<entire-anchor v="%d" session="%s:%s" turn="%s"/>`,
		TurnAnchorVersion, agentName, agentSessionID, turnID), nil
}

// isTurnAnchorToken reports whether s is non-empty and made only of characters
// that need no escaping inside a double-quoted attribute and cannot end the
// anchor's line: ASCII letters, digits, '.', '_' and '-'.
func isTurnAnchorToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
