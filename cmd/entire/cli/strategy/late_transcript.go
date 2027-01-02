package strategy

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/session"
)

// lateTranscriptBudget bounds the store writes of SettleLateTranscript. The
// hooks that call it start a turn or end the session and have far less time
// than the one that ends a turn (30 seconds for Grok), and what they record
// matters more than the end of the last turn's transcript.
const lateTranscriptBudget = 10 * time.Second

// recordLateTranscript notes, at turn end, the checkpoints the turn committed
// when its agent has yet to write the end of the turn's transcript.
func recordLateTranscript(state *SessionState) {
	if len(state.TurnCheckpointIDs) == 0 || state.TranscriptPath == "" {
		return
	}
	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		return
	}
	if _, ok := agent.AsLateTranscriptEnder(ag); !ok {
		return
	}
	info, err := os.Stat(state.TranscriptPath)
	if err != nil {
		return
	}
	state.LateTranscript = &session.LateTranscript{
		// A copy: finalizing edits TurnCheckpointIDs.
		CheckpointIDs: append([]string(nil), state.TurnCheckpointIDs...),
		Size:          info.Size(),
	}
}

// SettleLateTranscript stores the whole of the last turn's transcript in the
// checkpoints that turn committed, for an agent that wrote its end after the
// turn's last hook. It is tried once: on failure the checkpoints keep what the
// turn's end stored, and the session's next checkpoint has the rest.
func (s *ManualCommitStrategy) SettleLateTranscript(ctx context.Context, state *SessionState) {
	late := state.LateTranscript
	state.LateTranscript = nil
	if late == nil || len(late.CheckpointIDs) == 0 {
		return
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		return
	}
	ender, ok := agent.AsLateTranscriptEnder(ag)
	if !ok {
		return
	}
	transcript, err := agent.ReadTranscriptFile(state.TranscriptPath)
	if err != nil {
		logging.Warn(logCtx, "could not read the end of a finished turn's transcript",
			slog.String("session_id", state.SessionID), slog.String("error", err.Error()))
		return
	}
	end, ok := ender.LateTurnEnd(transcript, late.Size)
	if !ok {
		return
	}

	// Finalizing works on the turn's own list and reports a failure as degraded
	// capture of the running turn, which this is not.
	turnCheckpoints, degradedAt := state.TurnCheckpointIDs, state.CaptureDegradedAt
	state.TurnCheckpointIDs = late.CheckpointIDs
	errCount := s.finalizeTurnCheckpoints(ctx, state, time.Now().Add(lateTranscriptBudget), func(current []byte) []byte {
		return current[:min(end, int64(len(current)))]
	})
	left := len(state.TurnCheckpointIDs)
	state.TurnCheckpointIDs, state.CaptureDegradedAt = turnCheckpoints, degradedAt
	if errCount > 0 || left > 0 {
		logging.Warn(logCtx, "could not add the end of a finished turn's transcript to its checkpoints",
			slog.String("session_id", state.SessionID), slog.Int("checkpoint_count", left))
	}
}
