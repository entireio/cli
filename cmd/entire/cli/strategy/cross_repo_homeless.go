package strategy

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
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
// pointer struct, which would drop the turn fields.
const crossRepoHomelessDir = "session-owners-homeless"

// homelessPointerSchema is the Schema of a homeless pointer.
const homelessPointerSchema = 1

// Turn states of a homeless pointer.
const (
	TurnStateInProgress = "in_progress"
	TurnStateIdle       = "idle"
)

const (
	// homelessTurnLimit bounds how long a turn counts as in progress
	// without a turn end: an agent that crashed or missed its turn-end hook
	// must not stay active.
	homelessTurnLimit = 6 * time.Hour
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
	Owner  proclive.Identity
	TurnID string
	// Now is the event time; zero means time.Now.
	Now time.Time
}

// recordHomelessPointer updates the homeless pointer of sessionID with ev,
// keeping the fields earlier events recorded. Session start and end also
// collect old pointers. Best effort: failures are logged.
func recordHomelessPointer(ctx context.Context, sessionID string, ev HomelessEvent) {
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
	if prev, ok := readCrossRepoPointerIn(root, crossRepoPointerName(p)); ok && prev.SessionID == sessionID && prev.Owner == ev.Owner {
		p = prev
	}
	p.Schema, p.Worktree, p.AgentType, p.UpdatedAt = homelessPointerSchema, "", ev.AgentType, now
	switch ev.Kind {
	case HomelessSessionStart:
		p.TurnState, p.Ended = TurnStateIdle, false
	case HomelessTurnStart:
		p.TurnID, p.TurnState, p.TurnStartedAt, p.Ended = ev.TurnID, TurnStateInProgress, now, false
	case HomelessTurnEnd:
		p.TurnState = TurnStateIdle
	case HomelessSessionEnd:
		p.TurnState, p.Ended = TurnStateIdle, true
	}
	if err := writeCrossRepoPointerIn(root, p); err != nil {
		logging.Debug(logCtx, "could not record a session started outside a repository",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	if ev.Kind == HomelessSessionStart || ev.Kind == HomelessSessionEnd {
		gcHomelessPointers(root, p, now, proclive.NewChecker())
	}
}

// ownerHostsSeveralSessions reports whether one process of the agent runs
// several sessions at once (OpenCode's server), so a newer pointer of the
// same owner does not end an older session.
func ownerHostsSeveralSessions(agentType types.AgentType) bool {
	return agentType == agent.AgentTypeOpenCode
}

// homelessPointerEnded reports whether p's session is over: its session end
// was recorded, its owner exited, or (for an owner that runs one session at a
// time) the owner recorded another session since, as Claude Code does on
// /clear without a session end. all is every homeless pointer read.
func homelessPointerEnded(p crossRepoPointer, all []crossRepoPointer, check func(proclive.Identity) proclive.Liveness) bool {
	if p.Ended || check(p.Owner) == proclive.LivenessDead {
		return true
	}
	if ownerHostsSeveralSessions(p.AgentType) {
		return false
	}
	return slices.ContainsFunc(all, func(q crossRepoPointer) bool {
		return q.Owner == p.Owner && q.SessionID != p.SessionID && q.UpdatedAt.After(p.UpdatedAt)
	})
}

// homelessPointerActive reports whether p's session is in a turn now: not
// ended, its last event a turn start (no later activity), and that turn no
// older than homelessTurnLimit, so a missed turn end goes stale.
func homelessPointerActive(p crossRepoPointer, all []crossRepoPointer, check func(proclive.Identity) proclive.Liveness, now time.Time) bool {
	if homelessPointerEnded(p, all, check) || p.TurnState != TurnStateInProgress || p.TurnStartedAt.IsZero() {
		return false
	}
	return !p.UpdatedAt.After(p.TurnStartedAt) && now.Sub(p.TurnStartedAt) <= homelessTurnLimit
}

// gcHomelessPointers removes, among at most crossRepoGCMaxFiles homeless
// pointers, those of ended sessions and those untouched for
// homelessPointerMaxAge. current (just written) stays, so a session end is
// visible until the next pass. A pointer with a worktree does not belong
// here and is removed.
func gcHomelessPointers(root *os.Root, current crossRepoPointer, now time.Time, check func(proclive.Identity) proclive.Liveness) {
	named := readNamedCrossRepoPointersIn(root, crossRepoGCMaxFiles)
	all := plainPointers(named)
	for _, p := range named {
		if p.SessionID == current.SessionID && p.Owner == current.Owner {
			continue
		}
		if p.Worktree != "" || now.Sub(p.UpdatedAt) > homelessPointerMaxAge || homelessPointerEnded(p.crossRepoPointer, all, check) {
			_ = osroot.RemoveNoSymlinks(root, p.name) //nolint:errcheck // the next pass retries
		}
	}
}
