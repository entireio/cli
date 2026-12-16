package strategy

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
)

// Sessions started outside any repository (global enable only). Their agent
// hooks find no repository, so no session state is kept anywhere; the only
// record is a homeless pointer (Worktree ""), written by the agent's own
// hooks on session start, turn start, turn end and session end. Nothing
// links commits to these sessions yet.

// crossRepoHomelessDir holds the homeless pointers, apart from
// crossRepoPointersDir: binaries that predate them (v0.13.7 and older) read
// that directory to link commits and rewrite its files with their own
// pointer struct, which would drop the homeless fields.
const crossRepoHomelessDir = "session-owners-homeless"

const (
	// homelessPointerMaxAge is how long an untouched homeless pointer is
	// kept when its owner's liveness cannot be judged.
	homelessPointerMaxAge = 30 * 24 * time.Hour
	// crossRepoGCMaxFiles bounds the pointers one GC pass examines, so a
	// hook never pays for an arbitrarily large directory.
	crossRepoGCMaxFiles = 256
)

// HomelessEventKind is the lifecycle event a homeless pointer records.
type HomelessEventKind int

const (
	HomelessSessionStart HomelessEventKind = iota + 1
	HomelessTurnStart
	HomelessTurnEnd
	HomelessSessionEnd
)

// HomelessEvent is one lifecycle event of a session started outside any
// repository.
type HomelessEvent struct {
	Kind      HomelessEventKind
	AgentType types.AgentType
	// Owner is the agent process (proclive.ResolveOwner).
	Owner proclive.Identity
	// Now is the event time; zero means time.Now.
	Now time.Time
}

// RecordHomelessOwner updates the homeless pointer of sessionID, a session
// started outside any repository, with ev. Only with global enable on.
// Session start and end also collect old pointers. Best effort: failures are
// logged.
func RecordHomelessOwner(ctx context.Context, sessionID string, ev HomelessEvent) {
	if !crossRepoRecording(ctx, sessionID) {
		return
	}
	logCtx := logging.WithComponent(ctx, "cross-repo")
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		logging.Debug(logCtx, "could not open the homeless session pointers",
			slog.String("error", err.Error()))
		return
	}
	defer root.Close()
	now := ev.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	p := crossRepoPointer{SessionID: sessionID, AgentType: ev.AgentType, Owner: ev.Owner}
	if prev, ok := readCrossRepoPointerIn(root, crossRepoPointerName(p)); ok {
		p = prev
	}
	p.AgentType, p.UpdatedAt = ev.AgentType, now
	// Sticky: hooks run in separate processes, so a turn event can land after
	// the session end. Only a session start (a resume) reopens the session.
	switch ev.Kind {
	case HomelessSessionEnd:
		p.Ended = true
	case HomelessSessionStart:
		p.Ended = false
	case HomelessTurnStart, HomelessTurnEnd:
	}
	if err := writeCrossRepoPointerIn(root, p); err != nil {
		logging.Debug(logCtx, "could not record a session started outside a repository",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	if ev.Kind == HomelessSessionStart || ev.Kind == HomelessSessionEnd {
		gcHomelessPointers(root, p, now, proclive.NewChecker())
	}
}

// homelessPointerEnded reports whether p's session is over: its session end
// was recorded or its owner exited. A newer session of the same owner proves
// nothing: one process can run several sessions at once (Cursor IDE chats,
// the Codex app-server, Copilot in VS Code). A session end that never landed
// leaves the pointer until its owner exits or homelessPointerMaxAge passes.
func homelessPointerEnded(p crossRepoPointer, check func(proclive.Identity) proclive.Liveness) bool {
	return p.Ended || check(p.Owner) == proclive.LivenessDead
}

// gcHomelessPointers removes, among at most crossRepoGCMaxFiles homeless
// pointers, those of ended sessions and those untouched for
// homelessPointerMaxAge, and files holding no pointer untouched that long.
// current (just written) stays, so a session end is visible until the next
// pass.
func gcHomelessPointers(root *os.Root, current crossRepoPointer, now time.Time, check func(proclive.Identity) proclive.Liveness) {
	named, unreadable := readCrossRepoDirIn(root, crossRepoGCMaxFiles)
	removeStaleUnreadable(root, unreadable, now)
	for _, p := range named {
		if p.SessionID == current.SessionID && p.Owner == current.Owner {
			continue
		}
		if now.Sub(p.UpdatedAt) > homelessPointerMaxAge || homelessPointerEnded(p.crossRepoPointer, check) {
			_ = osroot.RemoveNoSymlinks(root, p.name) //nolint:errcheck // the next pass retries
		}
	}
}
