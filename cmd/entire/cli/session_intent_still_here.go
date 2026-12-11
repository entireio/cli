package cli

import (
	"context"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// sendSessionIntentIfDue starts a sender from a tool call when one is due, so a
// long turn keeps telling entire-api the session is still here. Tool hooks run
// on every tool call, and Codex waits on its hook, so the check reads session
// state without the lock and leaves the locked re-check to
// maybeSendSessionIntent only when a send is due.
func sendSessionIntentIfDue(ctx context.Context, sessionID string) {
	st, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "session-intent"), "session intent tool check failed",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
		return
	}
	if st == nil || st.Kind != "" || st.SessionIntent == nil {
		return
	}
	si, now := st.SessionIntent, time.Now()
	// A session that ended, by its agent or by `entire session stop`, is no
	// longer here, whatever a late tool hook says; only a pending end is sent.
	if (st.Phase == session.PhaseEnded || st.EndedAt != nil) && !si.EndedDue() {
		return
	}
	if !si.SendDue(now) || (si.SpawnedAt != nil && now.Sub(*si.SpawnedAt) < sessionIntentRespawnAfter) {
		return
	}
	maybeSendSessionIntent(ctx, sessionID, false)
}
