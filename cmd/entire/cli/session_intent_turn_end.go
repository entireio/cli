package cli

import (
	"bytes"
	"context"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	transcriptlib "github.com/entireio/cli/transcript"
)

var sessionIntentMarkerBytes = []byte(transcriptlib.SessionIntentMarker)

// recordTurnSessionIntent records, at turn end, a session intent the agent
// stated this turn that its tool hook did not catch, because the hook is
// missing or broken. It records only what the hook would have: the agent reads
// it from the turn's own transcript lines (agent.TurnSessionIntentReader), and
// only when the turn start read where those lines begin and sharing was on
// then, so an echo from an earlier turn, or from before sharing was turned on,
// is never sent. It then goes through recordSessionIntent's opt-out,
// redaction and session checks, and leaves alone an intent recorded since the
// turn started: the hook caught that one, and a transcript read is no newer.
func recordTurnSessionIntent(ctx context.Context, ag agent.Agent, sessionID string, preState *PrePromptState, transcriptData []byte) {
	if sessionID == "" || sessionID == unknownSessionID || preState == nil ||
		!preState.TranscriptPositionKnown || !preState.SessionIntentOn ||
		!bytes.Contains(transcriptData, sessionIntentMarkerBytes) {
		return
	}
	reader, ok := agent.AsTurnSessionIntentReader(ag)
	if !ok {
		return
	}
	turnStart, err := time.Parse(time.RFC3339, preState.Timestamp)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "session-intent"), "turn session intent skipped: turn start unknown",
			slog.String("session_id", sessionID))
		return
	}
	intent, ok := reader.TurnSessionIntent(transcriptData, preState.TranscriptOffset)
	if !ok {
		return
	}
	storeSessionIntent(ctx, sessionID, intent, turnStart)
}
