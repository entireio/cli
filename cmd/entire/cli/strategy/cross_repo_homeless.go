package strategy

import (
	"context"
	"errors"
	"io/fs"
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
)

// Sessions started outside any repository (global enable only). Their agent
// hooks find no repository, so no session state is kept anywhere; the only
// record is a homeless pointer (Worktree ""), written by the agent's own
// hooks on session start, turn start, turn end and session end. A commit in a
// recorded repository links to such a session only while one of its turns is
// in progress (homelessLinkable), with a marker checkpoint carrying its
// session ID. Its transcript is kept only in the personal store
// (WriteSessionRefFor), never in the repository.

// crossRepoHomelessDir holds the homeless pointers, apart from
// crossRepoPointersDir: binaries that predate them (v0.13.7 and older) read
// that directory to link commits and rewrite its files with their own
// pointer struct, which would drop the homeless fields.
const crossRepoHomelessDir = "session-owners-homeless"

const (
	// homelessPointerMaxAge is how long an untouched homeless pointer is
	// kept when its owner's liveness cannot be judged.
	homelessPointerMaxAge = 30 * 24 * time.Hour
	// homelessReadMaxFiles bounds the homeless pointers one commit-time
	// selection reads.
	homelessReadMaxFiles = 4 * crossRepoGCMaxFiles
	// homelessTurnMaxAge bounds how long a turn counts as in progress
	// without a turn end, so a missed turn end does not keep linking
	// commits.
	homelessTurnMaxAge = 6 * time.Hour
	// homelessLockName is the lock file in crossRepoHomelessDir: a pointer's
	// read-modify-write and GC's removals hold it, so GC removes only the
	// pointer state it judged.
	homelessLockName = ".lock"
)

// Homeless turn states.
const (
	homelessTurnInProgress = "in_progress"
	homelessTurnIdle       = "idle"
)

// homelessLockTimeout bounds the wait for homelessLockName, so a hook never
// hangs on it; a variable for tests.
var homelessLockTimeout = 2 * time.Second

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
	// Now is the event time; zero means time.Now.
	Now time.Time
}

// RecordHomelessOwner updates the homeless pointer of sessionID, a session
// started outside any repository, with ev. Only with global enable on.
// Session start and end also collect old pointers. Best effort: failures are
// logged. It returns the session's start time, saved on its first event, or
// zero when nothing is recorded, and whether the session has ended: the
// pointer's sticky flag, not this event's kind.
func RecordHomelessOwner(ctx context.Context, sessionID string, ev HomelessEvent) (started time.Time, ended bool) {
	if !crossRepoRecording(ctx, sessionID) {
		return time.Time{}, false
	}
	logCtx := logging.WithComponent(ctx, "cross-repo")
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		logging.Debug(logCtx, "could not open the homeless session pointers",
			slog.String("error", err.Error()))
		return time.Time{}, false
	}
	defer root.Close()
	now := ev.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// Without the lock (another holder past homelessLockTimeout), the event is
	// still written: losing it is worse than racing GC, which removes nothing
	// unlocked.
	release, err := lockHomeless(ctx, root)
	if err != nil {
		logging.Debug(logCtx, "could not lock the homeless session pointers; writing without it",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
		release = func() {}
	}
	p := crossRepoPointer{SessionID: sessionID, AgentType: ev.AgentType, Owner: ev.Owner}
	if prev, ok := readCrossRepoPointerIn(root, crossRepoPointerName(p)); ok {
		p = prev
	}
	applyHomelessEvent(&p, ev, now)
	if p.StartedAt.IsZero() {
		p.StartedAt = now
	}
	started = p.StartedAt
	if err := writeCrossRepoPointerIn(root, p); err != nil {
		logging.Debug(logCtx, "could not record a session started outside a repository",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
		started = time.Time{}
	}
	release()
	if ev.Kind == HomelessSessionStart || ev.Kind == HomelessSessionEnd {
		gcHomelessPointers(ctx, root, p, now, proclive.NewChecker())
	}
	return started, p.Ended
}

// SyncHomelessPointerFromRepo applies a turn start, turn end or session end
// that fired inside a repository to the homeless pointer of sessionID, when
// the session has one: agents fire hooks in their current directory, so a
// session started outside any repository that moved into one sends these
// events there. It only updates the pointer of the hook's owner
// (resolveOwner, called only when the session has a homeless pointer) and
// never creates one. It writes no session ref: that needs the start
// directory, which the pointer does not keep. Global enable only. Best
// effort.
func SyncHomelessPointerFromRepo(ctx context.Context, sessionID string, ev HomelessEvent, resolveOwner func() (proclive.Identity, bool)) {
	if ev.Kind != HomelessTurnStart && ev.Kind != HomelessTurnEnd && ev.Kind != HomelessSessionEnd {
		return
	}
	if !crossRepoRecording(ctx, sessionID) {
		return
	}
	if !slices.ContainsFunc(readHomelessPointers(), func(p crossRepoPointer) bool { return p.SessionID == sessionID }) {
		return
	}
	owner, ok := resolveOwner()
	if !ok {
		return
	}
	root, err := openCrossRepoPointers(crossRepoHomelessDir, false)
	if err != nil {
		return
	}
	defer root.Close()
	logCtx := logging.WithComponent(ctx, "cross-repo")
	release, err := lockHomeless(ctx, root)
	if err != nil {
		logging.Debug(logCtx, "could not lock the homeless session pointers; writing without it",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
		release = func() {}
	}
	defer release()
	p, ok := readCrossRepoPointerIn(root, crossRepoPointerName(crossRepoPointer{SessionID: sessionID, Owner: owner}))
	if !ok {
		return
	}
	now := ev.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ev.AgentType == "" {
		ev.AgentType = p.AgentType
	}
	applyHomelessEvent(&p, ev, now)
	if err := writeCrossRepoPointerIn(root, p); err != nil {
		logging.Debug(logCtx, "could not record a repository hook on a homeless session pointer",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
}

// applyHomelessEvent records ev, at now, in p. ended is sticky: hooks run in
// separate processes, so a turn event can land after the session end. Only a
// session start (a resume) reopens the session. A session start leaves the
// turn state alone: Claude Code fires one after auto-compaction, mid-turn,
// and a new process or a /clear gets a new pointer that starts with no turn.
func applyHomelessEvent(p *crossRepoPointer, ev HomelessEvent, now time.Time) {
	p.AgentType, p.UpdatedAt = ev.AgentType, now
	switch ev.Kind {
	case HomelessSessionEnd:
		p.Ended = true
	case HomelessSessionStart:
		p.Ended = false
	case HomelessTurnStart, HomelessTurnEnd:
	}
	if ev.Kind == HomelessSessionStart {
		return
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
// p beyond the selection rules every pointer meets (ancestry, the
// caller-session variable naming it): its owner is not an IDE that hosts the
// user's terminals, its session has not ended, a turn is in progress (a
// commit after turn end, from a watcher, a tmux pane or background work,
// stays unlinked) and that turn is fresh (started within
// homelessTurnMaxAge). Other sessions on the same owner do not matter: the
// claim names the session (one process can run several).
func homelessLinkable(p crossRepoPointer, now time.Time, check func(proclive.Identity) proclive.Liveness) bool {
	if ownerHostsUserTerminals(p.AgentType) || p.TurnState != homelessTurnInProgress {
		return false
	}
	if now.Sub(p.TurnStartedAt) > homelessTurnMaxAge {
		return false
	}
	return !homelessPointerEnded(p, check)
}

// homelessSessionEnded reports whether the homeless pointer of sessionID and
// owner now says the session has ended: the sticky flag a session end sets
// and only a session start (a resume) clears. A pointer that is gone counts
// as ended: its hook wrote it before starting the write, and GC removes only
// an ended session's, a dead owner's or a long-untouched one's (which the
// hook would have rewritten). ok is false when it cannot tell (no owner, an
// unreadable pointer): the caller keeps what its hook saw.
func homelessSessionEnded(sessionID string, owner proclive.Identity) (ended, ok bool) {
	if owner == (proclive.Identity{}) {
		return false, false
	}
	root, err := openCrossRepoPointers(crossRepoHomelessDir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return true, true
	}
	if err != nil {
		return false, false
	}
	defer root.Close()
	name := crossRepoPointerName(crossRepoPointer{SessionID: sessionID, Owner: owner})
	if _, err := osroot.LstatNoSymlinks(root, name); errors.Is(err, fs.ErrNotExist) {
		return true, true
	}
	p, ok := readCrossRepoPointerIn(root, name)
	if !ok || p.SessionID != sessionID {
		return false, false
	}
	return p.Ended, true
}

// lockHomeless takes the homeless pointers' lock, waiting at most
// homelessLockTimeout.
func lockHomeless(ctx context.Context, root *os.Root) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, homelessLockTimeout)
	defer cancel()
	return flock.AcquireContextIn(ctx, root, homelessLockName) //nolint:wrapcheck // flock names the lock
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
// pass. Pointers are judged unlocked and removed under the lock, only if
// unchanged since (removeUnchangedHomeless).
func gcHomelessPointers(ctx context.Context, root *os.Root, current crossRepoPointer, now time.Time, check func(proclive.Identity) proclive.Liveness) {
	removeUnchangedHomeless(ctx, root, homelessGCCandidates(root, current, now, check))
}

// homelessGCCandidates returns the pointers gcHomelessPointers would remove,
// as read, and removes stale files that hold no pointer (never the lock).
func homelessGCCandidates(root *os.Root, current crossRepoPointer, now time.Time, check func(proclive.Identity) proclive.Liveness) []namedCrossRepoPointer {
	named, unreadable := readCrossRepoDirIn(root, crossRepoGCMaxFiles)
	removeStaleUnreadable(root, slices.DeleteFunc(unreadable, func(name string) bool { return name == homelessLockName }), now)
	var candidates []namedCrossRepoPointer
	for _, p := range named {
		if p.SessionID == current.SessionID && p.Owner == current.Owner {
			continue
		}
		if now.Sub(p.UpdatedAt) > homelessPointerMaxAge || homelessPointerEnded(p.crossRepoPointer, check) {
			candidates = append(candidates, p)
		}
	}
	return candidates
}

// removeUnchangedHomeless removes each candidate whose file still holds the
// pointer as judged. A pointer rewritten since (a resume, a turn event) is
// kept. Without the lock it removes nothing.
func removeUnchangedHomeless(ctx context.Context, root *os.Root, candidates []namedCrossRepoPointer) {
	if len(candidates) == 0 {
		return
	}
	release, err := lockHomeless(ctx, root)
	if err != nil {
		return
	}
	defer release()
	for _, judged := range candidates {
		if cur, ok := readCrossRepoPointerIn(root, judged.name); ok && samePointer(cur, judged.crossRepoPointer) {
			_ = osroot.RemoveNoSymlinks(root, judged.name) //nolint:errcheck // the next pass retries
		}
	}
}

// samePointer reports whether a and b hold the same pointer state.
func samePointer(a, b crossRepoPointer) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) || !a.StartedAt.Equal(b.StartedAt) || !a.TurnStartedAt.Equal(b.TurnStartedAt) {
		return false
	}
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	a.StartedAt, b.StartedAt = time.Time{}, time.Time{}
	a.TurnStartedAt, b.TurnStartedAt = time.Time{}, time.Time{}
	return a == b
}

// removeStaleUnreadable removes the entries among names (none of which holds
// a pointer) untouched for homelessPointerMaxAge, so they do not stay forever
// and take GC sample slots. A directory stays.
func removeStaleUnreadable(root *os.Root, names []string, now time.Time) {
	for _, name := range names {
		info, err := osroot.LstatNoSymlinks(root, name)
		if err != nil || info.IsDir() || now.Sub(info.ModTime()) <= homelessPointerMaxAge {
			continue
		}
		_ = osroot.RemoveNoSymlinks(root, name) //nolint:errcheck // the next pass retries
	}
}
