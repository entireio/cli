package strategy

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/session"
)

// newTokenLedger returns the token ledger for a session starting now, or nil
// when the agent reports no running totals. Whatever the transcript already
// holds (a resumed conversation whose earlier turns another session state
// counted) is treated as already checkpointed, so only usage from this turn on
// is counted.
func newTokenLedger(ctx context.Context, agentType types.AgentType, sessionID, transcriptPath string) *session.TokenLedger {
	ag, err := agent.GetByAgentType(agentType)
	if err != nil || transcriptPath == "" {
		return nil
	}
	if _, ok := agent.AsUsageCounterSource(ag); !ok || isSubagentSession(ag, transcriptPath) {
		return nil
	}
	ledger := &session.TokenLedger{}
	observeTokenLedger(ctx, ag, ledger, agent.CumulativeTokenInput{SessionID: sessionID, TranscriptPath: transcriptPath})
	ledger.MarkCheckpointed()
	ledger.Active = ledger.Total() != nil
	return ledger
}

// ObserveTokenLedger reads the session's running totals from its live
// transcript into its token ledger and reports whether the ledger is the
// session's token source; when it is, TokenUsage is set from it. Callers hold
// the session lock, which orders readings. The first reading that finds usage
// activates the ledger, taking over from the per-turn accounting: what that
// accounting already checkpointed counts as checkpointed. false for a session
// without a ledger.
func ObserveTokenLedger(ctx context.Context, state *SessionState) bool {
	if state == nil || state.TokenLedger == nil {
		return false
	}
	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		return state.TokenLedger.IsActive()
	}
	if _, ok := agent.AsUsageCounterSource(ag); !ok {
		// The session's agent changed to one that reports no running totals:
		// hand back to the per-turn accounting rather than freeze the total.
		state.TokenLedger = nil
		return false
	}
	if isSubagentSession(ag, state.TranscriptPath) {
		// A subagent's own session (a Droid Worker) reaches the parent as one
		// of the parent's children; a total of its own would count it twice.
		state.TokenLedger = nil
		return false
	}
	observeTokenLedger(ctx, ag, state.TokenLedger, agent.CumulativeTokenInput{
		SessionID:      state.SessionID,
		TranscriptPath: state.TranscriptPath,
		Subagents:      SubagentReferences(state),
		Home:           state.AgentHome,
	})
	ledger := state.TokenLedger
	if !ledger.Active && ledger.Total() != nil {
		// Activate keeps only the main counters; the subagent baseline is what
		// checkpoints hold of subagents.
		checkpointed := types.SubtractTokenUsage(state.TokenUsage, state.CheckpointTokenUsage)
		ledger.Activate(checkpointed, state.SubagentTokensBaseline)
		state.CheckpointTokenUsage = nil
	}
	if !ledger.Active {
		return false
	}
	state.TokenUsage = ledger.Total()
	return true
}

// recordLateUsageCheckpoint notes, at turn end, the last checkpoint the turn
// committed when its agent has yet to write the turn's usage.
func recordLateUsageCheckpoint(state *SessionState) {
	if len(state.TurnCheckpointIDs) == 0 || state.TokenLedger == nil {
		return
	}
	if ag, err := agent.GetByAgentType(state.AgentType); err == nil && agent.WritesUsageAfterTurnEnd(ag) {
		state.LateUsageCheckpointID = state.TurnCheckpointIDs[len(state.TurnCheckpointIDs)-1]
	}
}

// SettleLateUsage is ObserveTokenLedger for the hooks that follow a turn: usage
// the agent wrote after the turn ended is added to the checkpoint the turn
// committed (State.LateUsageCheckpointID) instead of waiting for the next one.
// If it cannot be added it stays pending, so the next checkpoint stores it.
func (s *ManualCommitStrategy) SettleLateUsage(ctx context.Context, state *SessionState) bool {
	active := ObserveTokenLedger(ctx, state)
	if !active || state.LateUsageCheckpointID == "" || !state.TokenLedger.HasPending() {
		return active
	}
	checkpointID := state.LateUsageCheckpointID
	state.LateUsageCheckpointID = ""
	logCtx := logging.WithComponent(ctx, "tokens")
	if err := s.addLateUsage(ctx, state, checkpointID); err != nil {
		logging.Warn(logCtx, "could not add a finished turn's tokens to its checkpoint; the next one stores them",
			slog.String("session_id", state.SessionID),
			slog.String("checkpoint_id", checkpointID),
			slog.String("error", err.Error()))
		return active
	}
	state.TokenLedger.MarkCheckpointed()
	logging.Info(logCtx, "added a finished turn's tokens to its checkpoint",
		slog.String("session_id", state.SessionID),
		slog.String("checkpoint_id", checkpointID))
	return active
}

func (s *ManualCommitStrategy) addLateUsage(ctx context.Context, state *SessionState, checkpointID string) error {
	cpID, err := id.NewCheckpointID(checkpointID)
	if err != nil {
		return fmt.Errorf("checkpoint ID: %w", err)
	}
	repo, err := OpenRepository(ctx)
	if err != nil {
		return fmt.Errorf("open repository: %w", err)
	}
	defer repo.Close()
	stores, err := checkpoint.Open(ctx, repo, s.hookCheckpointStoreOptions(ctx))
	if err != nil {
		return fmt.Errorf("open checkpoint store: %w", err)
	}
	if err := stores.Persistent.Write(ctx, checkpoint.SessionTranscript(checkpoint.UpdateOptions{
		CheckpointID:      cpID,
		SessionID:         state.SessionID,
		LateTokenUsage:    state.TokenLedger.Pending(),
		SessionTokenUsage: SessionTokenUsage(state),
	})); err != nil {
		return fmt.Errorf("update checkpoint: %w", err)
	}
	return nil
}

// observeTokenLedger folds one reading of the session's running totals into
// ledger. A transcript that cannot be read is skipped rather than read as
// empty: a missing file is not a rewrite to nothing.
func observeTokenLedger(ctx context.Context, ag agent.Agent, ledger *session.TokenLedger, in agent.CumulativeTokenInput) {
	if in.TranscriptPath == "" {
		return
	}
	obs, ok, err := agent.ReadCumulativeUsage(ctx, ag, in, ledger.Cursor)
	if !ok {
		return
	}
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "tokens"), "token ledger: reading running totals failed",
			slog.String("session_id", in.SessionID),
			slog.String("error", err.Error()))
		return
	}
	ledger.Observe(obs)
}

// SubagentReferences returns the session's Codex child inventory in the shape
// agents read it.
func SubagentReferences(state *SessionState) []agent.SubagentReference {
	if len(state.SubagentInventory) == 0 {
		return nil
	}
	refs := make([]agent.SubagentReference, 0, len(state.SubagentInventory))
	for _, entry := range state.SubagentInventory {
		refs = append(refs, agent.SubagentReference{
			ObservedTurnIDs:        entry.ObservedTurnIDs,
			AgentID:                entry.AgentID,
			DeclaredTranscriptPath: entry.DeclaredTranscriptPath,
			ResolvedTranscriptPath: entry.ResolvedTranscriptPath,
		})
	}
	return refs
}

// isSubagentSession reports whether the session behind transcriptPath is a
// subagent's own session, linked to a parent that counts it.
func isSubagentSession(ag agent.Agent, transcriptPath string) bool {
	resolver, ok := agent.AsSubagentSessionResolver(ag)
	if !ok || transcriptPath == "" {
		return false
	}
	_, isSubagent := resolver.ResolveSubagentSession(transcriptPath)
	return isSubagent
}
