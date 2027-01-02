package cli

import (
	"context"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// Codex may run inside another Codex process. Describe the recorded session,
// without claiming the cloud coordinator necessarily executed its hooks.
type codexCloudReport struct {
	State   string `json:"state"`
	Message string `json:"message"`
}

func inspectCodexCloud(ctx context.Context, enabled bool) *codexCloudReport {
	if !enabled || !cloudsession.CodexCloudHint() {
		return codexCloudStatus(ctx, enabled, nil, nil)
	}
	states, err := statusSessionSnapshot(ctx)
	return codexCloudStatus(ctx, enabled, states, err)
}

func codexCloudStatus(ctx context.Context, enabled bool, states []*session.State, err error) *codexCloudReport {
	switch {
	case !cloudsession.CodexCloudHint():
		return nil
	case !enabled:
		return &codexCloudReport{"disabled", "Capture is disabled for this checkout."}
	case err != nil:
		return &codexCloudReport{"unavailable", "Cannot check recorded sessions. Run entire doctor."}
	default:
		return codexCloudCaller(ctx, states)
	}
}

func codexCloudCaller(ctx context.Context, states []*session.State) *codexCloudReport {
	caller := strategy.ResolveCallerSessionFromStates(ctx, states)
	if !caller.Resolution.IsCaller() || caller.AgentType != agent.AgentTypeCodex {
		return &codexCloudReport{"unidentified", "Cannot identify a unique Codex caller. Check from the original session."}
	}
	if caller.Tracked {
		for _, state := range states {
			if state.SessionID == caller.SessionID && state.AgentType == agent.AgentTypeCodex {
				return codexCloudEvidence(ctx, state)
			}
		}
	}
	return &codexCloudReport{"unobserved", "No session record for this Codex caller. Check the running profile and /hooks where available. Hosted tasks may not deliver hooks."}
}

func codexCloudEvidence(ctx context.Context, state *session.State) *codexCloudReport {
	root, err := paths.WorktreeRoot(ctx)
	switch {
	case err != nil || !strategy.SessionMatchesWorktree(ctx, state, root):
		return &codexCloudReport{"worktree_mismatch", "The caller's record cannot be matched to this worktree."}
	case state.IsEnded():
		return &codexCloudReport{"ended", "This session previously ended. Capture after resume is unconfirmed."}
	case state.IsStale():
		return &codexCloudReport{"stale", "Only an old session record was found. Check hook delivery."}
	case state.CaptureDegradedAt != nil:
		return &codexCloudReport{"degraded", "Capture is degraded. Check entire doctor before relying on this session."}
	}
	if state.AgentHome != "" && !agent.MatchesActiveHome(&codex.CodexAgent{}, state.AgentHome) {
		return &codexCloudReport{"profile_mismatch", "The recorded Codex home does not match the current profile. Check CODEX_HOME and /hooks."}
	}
	if state.Phase.IsActive() && state.LastTurnStartAt != nil {
		return &codexCloudReport{"active", "Entire recorded a turn start for this Codex session. Verify the completed turn with entire session current."}
	}
	if state.SessionTurnCount > 0 {
		return &codexCloudReport{"recorded", "Entire has recorded turns for this session. Current turn capture is unconfirmed."}
	}
	return &codexCloudReport{"no_turn", "Session found without a recorded turn. Check /hooks where available and retry after a prompt."}
}

func (report *codexCloudReport) statusLine() string {
	if report == nil {
		return ""
	}
	return "\n  Codex Cloud · " + report.Message
}
