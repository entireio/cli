package strategy

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// Sessions started outside any repository (global enable only). Their agent
// hooks find no repository, so no session state is kept anywhere; the only
// record is a homeless pointer (Worktree ""), written by the agent's own
// hooks on session start, turn start, turn end and session end. A commit in a
// recorded repository links to such a session only while one of its turns is
// in progress (homelessLinkable), with a marker checkpoint, and its redacted
// transcript goes to the personal checkpoint store (personal_store.go).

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
	// homelessReadMaxFiles bounds the homeless pointers one commit-time
	// selection reads.
	homelessReadMaxFiles = 4 * crossRepoGCMaxFiles
	// homelessTurnMaxAge bounds how long a turn counts as in progress
	// without a turn end, so a missed turn end does not keep linking
	// commits.
	homelessTurnMaxAge = 6 * time.Hour
	// homelessLockName, beside crossRepoHomelessDir in the user config root,
	// serializes read-modify-write of homeless pointers between the agent
	// hooks and post-commit, which appends checkpoint IDs.
	homelessLockName = crossRepoHomelessDir + ".lock"
)

// Homeless turn states.
const (
	homelessTurnInProgress = "in_progress"
	homelessTurnIdle       = "idle"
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
	// TurnID is the agent's turn ID on a turn start, if it sends one; else
	// one is generated.
	TurnID string
	// TranscriptPath is the agent's transcript, when the event names it.
	TranscriptPath string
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
	err = updateHomelessPointer(root, p, func(p *crossRepoPointer) {
		applyHomelessEvent(p, ev, now)
	})
	if err != nil {
		logging.Debug(logCtx, "could not record a session started outside a repository",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	if ev.Kind == HomelessSessionStart || ev.Kind == HomelessSessionEnd {
		gcHomelessPointers(root, p, now, proclive.NewChecker())
	}
}

// applyHomelessEvent records ev, at now, in p.
func applyHomelessEvent(p *crossRepoPointer, ev HomelessEvent, now time.Time) {
	p.AgentType, p.UpdatedAt = ev.AgentType, now
	p.Ended = ev.Kind == HomelessSessionEnd
	if ev.TranscriptPath != "" {
		p.TranscriptPath = ev.TranscriptPath
	}
	if ev.Kind != HomelessTurnStart {
		p.TurnState = homelessTurnIdle
		return
	}
	p.TurnState, p.TurnStartedAt, p.TurnID = homelessTurnInProgress, now, ev.TurnID
	if p.TurnID == "" {
		if turnID, err := id.Generate(); err == nil {
			p.TurnID = turnID.String()
		}
	}
}

// updateHomelessPointer applies change to the homeless pointer named by p
// (its session and owner), starting from p when there is none yet, under the
// homeless lock.
func updateHomelessPointer(root *os.Root, p crossRepoPointer, change func(*crossRepoPointer)) error {
	parent, err := userdirs.ConfigRoot()
	if err != nil {
		return fmt.Errorf("open the user config directory: %w", err)
	}
	release, err := flock.AcquireIn(parent, homelessLockName)
	if err != nil {
		return fmt.Errorf("lock the homeless pointers: %w", err)
	}
	defer release()
	if prev, ok := readCrossRepoPointerIn(root, crossRepoPointerName(p)); ok {
		p = prev
	}
	change(&p)
	return writeCrossRepoPointerIn(root, p)
}

// readHomelessPointers returns the readable homeless pointers, reading at
// most homelessReadMaxFiles entries in batches so a commit hook never lists
// an arbitrarily large directory (GC keeps it far smaller in practice).
func readHomelessPointers() []crossRepoPointer {
	root, err := openCrossRepoPointers(crossRepoHomelessDir, false)
	if err != nil {
		return nil
	}
	defer root.Close()
	names := firstDirNames(root, homelessReadMaxFiles)
	pointers := make([]crossRepoPointer, 0, len(names))
	for _, name := range names {
		if p, ok := readCrossRepoPointerIn(root, name); ok {
			pointers = append(pointers, p)
		}
	}
	return pointers
}

// homelessLinkable reports whether a commit may link to the homeless pointer
// p, given every pointer read (homed and homeless), beyond the selection
// rules every pointer meets (ancestry, the caller-session variable naming
// it): its owner is not an IDE that hosts the user's terminals, its session
// has not ended, a turn is in progress (a commit after turn end, from a
// watcher, a tmux pane or background work, stays unlinked) and that turn is
// fresh (started within homelessTurnMaxAge, nothing recorded since), and no
// other live session shares its owner.
func homelessLinkable(p crossRepoPointer, all []crossRepoPointer, now time.Time, check func(proclive.Identity) proclive.Liveness) bool {
	if ownerHostsUserTerminals(p.AgentType) || p.TurnState != homelessTurnInProgress {
		return false
	}
	if now.Sub(p.TurnStartedAt) > homelessTurnMaxAge || p.UpdatedAt.After(p.TurnStartedAt) {
		return false
	}
	homeless := slices.DeleteFunc(slices.Clone(all), func(q crossRepoPointer) bool { return q.Worktree != "" })
	if homelessPointerEnded(p, homeless, check) {
		return false
	}
	return !slices.ContainsFunc(all, func(q crossRepoPointer) bool {
		if q.Owner != p.Owner || q.SessionID == p.SessionID {
			return false
		}
		return q.Worktree != "" || !homelessPointerEnded(q, homeless, check)
	})
}

// appendHomelessCheckpointID appends cpID to the CheckpointIDs of the
// homeless pointer of sessionID and owner.
func appendHomelessCheckpointID(sessionID string, owner proclive.Identity, cpID string) error {
	root, err := openCrossRepoPointers(crossRepoHomelessDir, false)
	if err != nil {
		return err
	}
	defer root.Close()
	p := crossRepoPointer{SessionID: sessionID, Owner: owner}
	if _, ok := readCrossRepoPointerIn(root, crossRepoPointerName(p)); !ok {
		return fmt.Errorf("no homeless pointer for session %s", sessionID)
	}
	return updateHomelessPointer(root, p, func(p *crossRepoPointer) {
		if !slices.Contains(p.CheckpointIDs, cpID) {
			p.CheckpointIDs = append(p.CheckpointIDs, cpID)
		}
	})
}

// homelessPointerEnded reports whether p's session is over: its session end
// was recorded, its owner exited, or (for an owner that runs one session at a
// time) the owner recorded another session since. Claude Code fires a session
// end on /clear, so the last rule is not for that; it covers a session end
// that never landed (the hook was killed or timed out) and an agent that
// switches sessions in one process without a session end hook, so a stale
// pointer does not stay live until its owner exits. all is the pointers the
// caller read, not every pointer: gcHomelessPointers passes at most
// crossRepoGCMaxFiles, so a newer session outside that sample does not end p
// in that pass.
func homelessPointerEnded(p crossRepoPointer, all []crossRepoPointer, check func(proclive.Identity) proclive.Liveness) bool {
	if p.Ended || check(p.Owner) == proclive.LivenessDead {
		return true
	}
	return slices.ContainsFunc(all, func(q crossRepoPointer) bool {
		return q.Owner == p.Owner && q.SessionID != p.SessionID && q.UpdatedAt.After(p.UpdatedAt)
	})
}

// gcHomelessPointers removes, among at most crossRepoGCMaxFiles homeless
// pointers, those of ended sessions and those untouched for
// homelessPointerMaxAge. current (just written) stays, so a session end is
// visible until the next pass.
func gcHomelessPointers(root *os.Root, current crossRepoPointer, now time.Time, check func(proclive.Identity) proclive.Liveness) {
	named := readNamedCrossRepoPointersIn(root, crossRepoGCMaxFiles)
	all := plainPointers(named)
	for _, p := range named {
		if p.SessionID == current.SessionID && p.Owner == current.Owner {
			continue
		}
		if now.Sub(p.UpdatedAt) > homelessPointerMaxAge || homelessPointerEnded(p.crossRepoPointer, all, check) {
			_ = osroot.RemoveNoSymlinks(root, p.name) //nolint:errcheck // the next pass retries
		}
	}
}
