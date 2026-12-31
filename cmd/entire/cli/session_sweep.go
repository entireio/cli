package cli

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// endedSessionSweepAge is how long an ENDED-but-uncondensed session must sit
// before the background sweep may condense it. Condensing early would forfeit
// PostCommit's per-commit carry-forward linkage for sessions whose user is
// still about to commit — CondenseAndMarkFullyCondensed deliberately skips
// FilesTouched sessions for exactly that reason. 24h matches
// activeSessionInteractionThreshold: after a day with no commit, the linkage
// is clearly not coming and the session is just O(N) drag on every commit.
const endedSessionSweepAge = 24 * time.Hour

// isSweepableZombie reports whether the state marks this session as safe for
// the background sweep to fix. It deliberately needs no repository access —
// the priciest thing it does is OwnerExited()'s per-non-ended-state process
// probe, which the `entire status` path already pays per state — so the
// session-start hook caller stays cheap. The sweep itself re-validates
// before acting (see runSessionSweep's safety notes).
//
// Condense-only contract: this predicate only ever nominates sessions, it
// never acts.
func isSweepableZombie(st *session.State, now time.Time) bool {
	// Imported sessions are historical records: complete by design, never
	// condensable (no BaseCommit), and exempt from the stale purge — so they
	// may look like zombies forever. Nominating one would spawn a doomed sweep
	// on every session start, forever.
	if st.Kind.IsImported() {
		return false
	}
	if !st.IsEnded() {
		return st.OwnerExited()
	}
	// FullyCondensed sessions are excluded outright, as before: a task record
	// still in flight survives condensation (removeCompletedTaskRecords), so
	// the session would keep its pending work and nominate a sweep on every
	// session start.
	if st.Phase != session.PhaseEnded || st.FullyCondensed || !st.HasPendingWork() {
		return false
	}
	ref := st.EndedAt
	if ref == nil {
		ref = st.LastInteractionTime
	}
	if ref == nil {
		return false // legacy state without timestamps: leave it to doctor
	}
	return now.Sub(*ref) >= endedSessionSweepAge
}

// runSessionSweep is the detached background pass that fixes zombie sessions:
// Non-ended sessions whose owning agent process is gone are finalized exactly
// as a clean SessionStop would (finalizeExitedSessions, which re-validates
// OwnerExited under the per-session lock), and ENDED sessions past the
// carry-forward window with condensable data are condensed via the same
// engine `entire doctor --force` uses.
//
// Safety contract: condense-only, enforced by OUR pre-checks, not by the
// engine.
// CondenseSessionByID's locked closure re-checks only that work is pending
// (State.HasPendingWork); we therefore re-load each candidate and re-run the full zombie
// predicate immediately before condensing. That narrows — does not close —
// the window in which a resumed (ENDED→ACTIVE) session gets condensed
// anyway: acceptable, because the precondition is >24h idle (a seconds-wide
// race against a day-old zombie) and a condense of a just-resumed session is
// coherent. The cost of losing that race: the resumed turn's phase is reset to
// IDLE — recoverable, and acceptable at a seconds-vs-24h race. If the pending
// work disappears between our check and the engine's lock, the engine clears
// the state — correct cleanup, since in practice that happens when a
// concurrent condense already succeeded. The reverse
// direction is also safe: an ACTIVE session with a dead owner that is being
// resumed right now can be finalized by the sweep mid-resume, because
// finalizeExitedSessions re-validates under the per-session lock and the
// resume's first TurnStart re-establishes state — owner capture happens at
// TurnStart, not SessionStart. Everything is best-effort: a failed session is
// logged and retried by the next sweep.
//
// It first reaps interrupted-write temps from every session directory in this
// worktree (runSessionTempSweep), which touches no session state and so needs
// none of the contract above. With sweepTempsOnlyFlag the command runs only
// that pass.
func runSessionSweep(ctx context.Context) error {
	logCtx := logging.WithComponent(ctx, "session-sweep")

	runSessionTempSweep(ctx)

	// Both passes below write checkpoints. finalizeExitedSessions configures
	// redaction only when it has a candidate, and an ENDED zombie never is one.
	redactionErr := strategy.EnsureRedactionConfigured(ctx)

	states, err := strategy.ListSessionStates(ctx)
	if err != nil {
		return fmt.Errorf("failed to list session states: %w", err)
	}

	// Non-ended sessions with a dead owner: finalize + eager condense. This
	// command is detached, so a zero deadline lets the backlog drain in one pass
	// instead of inheriting the interactive status/doctor budget. This also
	// refreshes the matched entries in `states` from disk. On a scanner-config
	// failure it still marks them ended but skips their condense.
	if n := finalizeExitedSessions(ctx, states, time.Time{}); n > 0 {
		logging.Info(logCtx, "sweep finalized exited sessions", slog.Int("count", n))
	}

	// Condensing now would scan with a scanner set the settings did not
	// choose. Leave the zombies for a sweep that can configure redaction.
	if redactionErr != nil {
		return fmt.Errorf("skipping ended-session condense: %w", redactionErr)
	}

	repo, err := openRepository(ctx)
	if err != nil {
		return err
	}
	defer repo.Close()

	store, err := session.NewStateStore(ctx)
	if err != nil {
		return fmt.Errorf("failed to open session state store: %w", err)
	}

	now := time.Now()
	for _, st := range states {
		// ENDED-only here: non-ended zombies were finalizeExitedSessions' job
		// above. isSweepableZombie returns true for a non-ended dead-owner
		// session (its finalize failed above), so this phase check is what
		// keeps those out of the condense path — and skips their pointless
		// re-load.
		if st.Phase != session.PhaseEnded || !isSweepableZombie(st, now) {
			continue
		}
		// Re-load and re-check right before acting: the snapshot may be stale
		// (a resumed session flips ENDED→ACTIVE; a concurrent sweep may have
		// condensed it). See the safety contract above for the residual race.
		fresh, lerr := store.Load(ctx, st.SessionID)
		if lerr != nil {
			logging.Debug(logCtx, "sweep re-load failed",
				slog.String("session_id", st.SessionID),
				slog.String("error", lerr.Error()))
			continue
		}
		if fresh == nil {
			continue // benign: state removed/cleaned up between list and load
		}
		if fresh.Phase != session.PhaseEnded || !isSweepableZombie(fresh, now) {
			continue
		}
		if !strategy.IsCondensableEndedSession(fresh) {
			continue
		}
		if condErr := GetStrategy(ctx).CondenseSessionByID(ctx, fresh.SessionID); condErr != nil {
			logging.Warn(logCtx, "sweep condense failed",
				slog.String("session_id", fresh.SessionID),
				slog.String("error", condErr.Error()))
			continue
		}
		logging.Info(logCtx, "sweep condensed ended zombie session",
			slog.String("session_id", fresh.SessionID))
	}
	return nil
}

// countSweepableZombies counts the sessions in states that nominate a
// background sweep. Pure so the spawn decision is unit-testable.
func countSweepableZombies(states []*session.State, now time.Time) int {
	n := 0
	for _, st := range states {
		if isSweepableZombie(st, now) {
			n++
		}
	}
	return n
}

// sweepSpawn is the process-spawn seam used by maybeSpawnSessionSweep.
// Swapped in tests so they can assert the spawn decision (including the
// throttle) without forking a real subprocess (a real `go test` binary doesn't
// understand `__sweep_sessions` as an argument). Production code always uses
// spawnDetachedSessionSweepProcess.
var sweepSpawn = spawnDetachedSessionSweepProcess

// sweepGitCommonDir is the repository-scope seam used by
// maybeSpawnSessionSweep. Swapped in tests to prove a throttle-key failure
// fails closed without depending on a malformed repository fixture.
var sweepGitCommonDir = session.GetGitCommonDir

// spawnDetachedSessionSweepProcess starts `entire __sweep_sessions` as a
// detached child so the sweep's repo work can't add latency to the
// session-start hook that spawned it. The child runs from the worktree root
// because the sweep resolves the repo and session-state directory from its
// working directory. tempsOnly passes sweepTempsOnlyFlag.
func spawnDetachedSessionSweepProcess(worktreeRoot string, tempsOnly bool) {
	args := []string{"__sweep_sessions"}
	if tempsOnly {
		args = append(args, "--"+sweepTempsOnlyFlag)
	}
	execx.SpawnDetached(worktreeRoot, args...)
}

// sweepTempsOnlyFlag limits __sweep_sessions to runSessionTempSweep. A spawn
// whose only reason is the daily temp sweep passes it, so the child neither
// configures redaction, lists session states nor opens the repo for zombie
// passes the zombie throttle did not ask for.
const sweepTempsOnlyFlag = "temps-only"

// sessionSweepSpawnThrottle bounds how often the session-start hook forks a
// detached sweep child for a given repo. A zombie that persistently fails to
// condense re-nominates a spawn on every session start; without this guard a
// burst of hooks (or an agent that restarts sessions rapidly) would fork one
// child per hook, each re-opening the repo just to fail the same way. 15
// minutes comfortably covers a burst and a slow in-flight sweep while still
// retrying a transient failure within the same working session.
const sessionSweepSpawnThrottle = 15 * time.Minute

// sweepRecentlySpawned reports whether a detached sweep was spawned for this
// repo within sessionSweepSpawnThrottle and, when it wasn't, records now as
// the most recent spawn. Same flock-serialized marker mechanism as the
// trail-enablement refresh (see recentlySpawnedMarker), with its own marker.
func sweepRecentlySpawned(commonDir string, now time.Time) bool {
	return recentlySpawnedMarker(commonDir, "session-sweep-spawn", sessionSweepSpawnThrottle, now)
}

// maybeSpawnSessionSweep fires one detached __sweep_sessions child when the
// session states nominate a zombie, or when this worktree's daily temp sweep
// is due. Called from the session-start hook with the states it listed (a
// small shared-directory read); the sweep itself runs detached, so the hook's
// latency budget is untouched. Best-effort throughout — a failure here must
// never fail the hook.
//
// Each reason has its own flock-serialized, check-and-record marker in the
// shared git common dir. Zombie spawns are throttled by sweepRecentlySpawned,
// so a burst of concurrent or rapid session starts collapses to one zombie
// sweep per sessionSweepSpawnThrottle window. Redundant sweeps re-check under
// the per-session lock and no-op once one has succeeded; a zombie that
// persistently fails to condense is retried — and fails — once per throttle
// window, which we accept. The temp sweep is throttled by sessionTempSweepDue
// to once a day per worktree, and when it is the only reason the child runs
// with sweepTempsOnlyFlag, so it never adds a zombie pass the zombie throttle
// held back.
func maybeSpawnSessionSweep(ctx context.Context, states []*strategy.SessionState) {
	logCtx := logging.WithComponent(ctx, "session-sweep")
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		logging.Debug(logCtx, "skipping sweep spawn: could not resolve worktree root",
			slog.String("error", err.Error()))
		return
	}
	commonDir, err := sweepGitCommonDir(ctx)
	if err != nil {
		logging.Debug(logCtx, "skipping sweep spawn: could not resolve git common dir",
			slog.String("error", err.Error()))
		return
	}
	// Zombie discovery deliberately precedes the zombie throttle check. That
	// marker is check-and-record, so consulting it before discovery would burn
	// the whole throttle window on the overwhelmingly common no-zombie case. A
	// read-only marker check would permit reordering if this scan becomes a
	// measurable hook-latency cost.
	now := time.Now()
	n := countSweepableZombies(states, now)
	zombiesDue := n > 0 && !sweepRecentlySpawned(commonDir, now)
	// The daily temp sweep is a reason of its own to spawn: it must reach a
	// worktree that has no zombies, which is the common case. So unlike the
	// zombie marker, its marker is consulted on every session start: one
	// small lock and read in the git common dir.
	tempsDue := sessionTempSweepDue(root, commonDir, now)
	if !zombiesDue && !tempsDue {
		return
	}
	sweepSpawn(root, !zombiesDue)
	logging.Info(logCtx, "spawned detached sweep",
		slog.Int("zombies", n),
		slog.Bool("temp_sweep_due", tempsDue))
}
