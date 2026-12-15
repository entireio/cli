package cli

import (
	"context"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/logging"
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
	if !hookShouldStartSender(st, time.Now(), false) {
		return
	}
	maybeSendSessionIntent(ctx, sessionID, false)
}

// hookShouldStartSender reports whether a hook should start a sender for st,
// whose SessionIntent is set, at now: a send is due, no sender started in the
// last sessionIntentRespawnAfter, and the session is not gone. A resumed
// session (revived) always starts one; see maybeSendSessionIntent.
func hookShouldStartSender(st *strategy.SessionState, now time.Time, revived bool) bool {
	si := st.SessionIntent
	if !si.SendDue(now) {
		return false
	}
	if revived {
		return true
	}
	throttled := si.SpawnedAt != nil && now.Sub(*si.SpawnedAt) < sessionIntentRespawnAfter
	return !throttled && !sessionGoneWithNoEndToSend(st)
}

// sessionGoneWithNoEndToSend reports whether st's session has ended, by its
// agent or by `entire session stop` (which leaves the intent's own end unset),
// with no "ended" left to send. Such a session is no longer here, whatever a
// late hook says.
func sessionGoneWithNoEndToSend(st *strategy.SessionState) bool {
	return st.IsEnded() && !st.SessionIntent.EndedDue()
}
