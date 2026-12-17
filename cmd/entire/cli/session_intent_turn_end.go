package cli

import (
	"context"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/logging"
)

// recordTurnSessionIntent records, at turn end, a session intent the agent
// stated this turn that its tool hook did not catch, because the hook is
// missing or broken. It records only what the hook would have: the agent reads
// it from the turn's own transcript lines (agent.TurnSessionIntentReader), and
// only when the turn start read where those lines begin and sharing was on
// then, so an echo from an earlier turn, or from before sharing was turned on,
// is never sent. It then goes through recordSessionIntent's opt-out,
// redaction and session checks, and never replaces an intent a tool hook
// recorded (see storeSessionIntent).
func recordTurnSessionIntent(ctx context.Context, ag agent.Agent, sessionID string, preState *PrePromptState, transcriptData []byte) {
	reader, ok := agent.AsTurnSessionIntentReader(ag)
	if !ok || sessionID == "" || sessionID == unknownSessionID || preState == nil ||
		!preState.TranscriptPositionKnown || !preState.SessionIntentOn {
		return
	}
	turnStart, err := time.Parse(time.RFC3339, preState.Timestamp)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "session-intent"), "turn session intent skipped: turn start unknown",
			slog.String("session_id", sessionID))
		return
	}
	stated, ok := reader.TurnSessionIntent(transcriptData, agent.TranscriptTurn{
		SessionID: sessionID, FromOffset: preState.TranscriptOffset, StartedAt: turnStart,
	})
	// A zero StatedAt would read as the hook's path to storeSessionIntent.
	if !ok || stated.StatedAt.IsZero() {
		return
	}
	storeSessionIntent(ctx, sessionID, stated.Text, stated.StatedAt)
}
