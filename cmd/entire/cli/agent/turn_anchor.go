package agent

import (
	"fmt"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	transcriptlib "github.com/entireio/cli/transcript"
)

// TurnAnchorInjector is a ContextInjector whose injected text the agent stores
// in its own transcript, as a separate entry, on every turn, and keeps through
// resume, fork and compaction. Only these agents get the per-turn anchor
// (FormatTurnAnchor): the anchor exists to be found again in the stored
// session log, so injecting it where the text is not kept would spend model
// context for nothing. (OpenCode 1 keeps its injection inside the user's message
// and drops it at compaction; OpenCode 2 keeps it in the session's
// instructions, outside the transcript.)
type TurnAnchorInjector interface {
	ContextInjector

	// StoresInjectedContext reports that the agent persists injected context
	// in its transcript on every turn.
	StoresInjectedContext() bool
}

// AsTurnAnchorInjector returns ag as a TurnAnchorInjector when it implements
// the interface. To decide whether ag gets the anchor, use StoresTurnAnchors.
func AsTurnAnchorInjector(ag Agent) (TurnAnchorInjector, bool) {
	return builtinCapability[TurnAnchorInjector](ag)
}

// StoresTurnAnchors reports whether ag gets the per-turn anchor: it is a
// TurnAnchorInjector that stores injected context. Callers check this alone.
func StoresTurnAnchors(ag Agent) bool {
	injector, ok := AsTurnAnchorInjector(ag)
	return ok && injector.StoresInjectedContext()
}

// FormatTurnAnchor renders the model-facing anchor that ties a turn in the
// agent's session log to Entire's session state (transcriptlib.FormatTurnAnchor
// owns the format, beside the parser that reads it back out of stored logs):
//
//	<entire-anchor v="1" session="claude-code:6f1d0c2e-…" turn="a1b2c3d4e5f6"/>
//
// session is `<agent name>:<agent session ID>` (session state is keyed by the
// agent session ID alone; the name keeps agents apart for readers), and turn
// is the TurnID that session state generated for the turn that is starting
// (the same value checkpoint metadata records as turn_id). Values that would
// need escaping are refused, and the caller injects no anchor for that turn.
func FormatTurnAnchor(agentName types.AgentName, agentSessionID, turnID string) (string, error) {
	anchor, err := transcriptlib.FormatTurnAnchor(string(agentName), agentSessionID, turnID)
	if err != nil {
		return "", fmt.Errorf("formatting turn anchor: %w", err)
	}
	return anchor, nil
}
