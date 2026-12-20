package strategy

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
)

// findSessionsForCommitLinking resolves which sessions a commit belongs to:
// the union of the worktree-matched set (a commit captures the worktree's
// content, so every session with pending content here belongs in it —
// concurrent sessions interleave by design) and the identity-matched session
// when the committing process's ancestry names one that worktree matching
// missed. An identity hit never suppresses sessions homed in this worktree,
// or concurrent same-worktree sessions would drop out of the commit. It does
// replace the fallback's matches when no session is homed here: those belong
// to other worktrees, and a session there that edited this worktree through a
// shell command mid-turn (no record of it until turn end) is dropped too.
// Without an identified committer (no recorded owner, or a platform proclive
// cannot introspect) the fallback's matches still link. The identity union is what makes an
// agent-made commit immune to worktree bookkeeping drift: an agent
// committing in a sibling worktree still links to its own session
// (guest-linked), where path matching alone found nothing or declined as
// ambiguous.
//
// This is also the only place the multi-worktree ambiguity decline is
// surfaced to the user: the hint fires only when the FINAL set is empty, so
// a commit rescued by identity matching never sees a false "none was
// linked", and amend/post-rewrite paths (which call findSessionsForWorktree
// directly) stay silent.
func (s *ManualCommitStrategy) findSessionsForCommitLinking(ctx context.Context, worktreePath string) ([]*SessionState, error) {
	allStates, err := s.listAllSessionStates(ctx)
	if err != nil {
		// Identity matching below needs the same listing, so nothing can
		// rescue this; report it to the caller (hooks log and skip).
		return nil, err
	}
	sessions, ambiguous, fromFallback := s.worktreeSessionsForCommit(ctx, allStates, worktreePath)
	guest := s.findSessionByCommitAncestry(ctx, allStates)
	if guest != nil && fromFallback {
		// No session is homed here and ancestry names the committer: the
		// fallback's sessions belong to other worktrees, and one there that
		// is mid-turn would otherwise be condensed into this commit by the
		// shortcuts that skip content checks. A session that recorded edits
		// here still joins below, held to them.
		sessions = nil
	}
	if guest != nil && !linkingSetContains(sessions, guest.SessionID) {
		sessions = append(sessions, guest)
	}
	// A session homed elsewhere that recorded edits here, matched by the
	// sibling fallback rather than identified as the committer, is held to
	// those edits like one that joins below.
	for _, state := range sessions {
		if (guest == nil || state.SessionID != guest.SessionID) && hasWorktreeEntry(ctx, state, worktreePath) {
			state.LinkedByWorktreeEntry = true
		}
	}
	// A session that edited this worktree from elsewhere may link this
	// commit, but only one containing those edits.
	for _, state := range sessionsThatEditedWorktree(ctx, allStates, sessions, worktreePath) {
		state.LinkedByWorktreeEntry = true
		sessions = append(sessions, state)
	}
	// Every session judges this commit by what it recorded for this worktree.
	for _, state := range sessions {
		enterWorktreeView(ctx, state, worktreePath)
	}
	if ambiguous && len(sessions) == 0 && !isGitSequenceOperation(ctx) {
		fmt.Fprintln(stderrWriter,
			"[entire] Agent sessions in several other worktrees could match this commit; none was linked. Run 'entire session adopt' in this worktree to link future commits to your session.")
	}
	return sessions, nil
}

// worktreeSessionsForCommit is findSessionsForWorktreeFromStates as commit
// linking applies it: the fallback's matches lose the sessions idle beyond
// recentSessionWindow (withoutIdleSessions). The `checkpoint list --pending`
// preview selects through it and sessionsThatEditedWorktree too, so it lists
// the sessions a commit here would link.
func (s *ManualCommitStrategy) worktreeSessionsForCommit(ctx context.Context, allStates []*SessionState, worktreePath string) (sessions []*SessionState, ambiguous, fromFallback bool) {
	sessions, ambiguous, fromFallback = s.findSessionsForWorktreeFromStates(ctx, allStates, worktreePath)
	if fromFallback {
		sessions = withoutIdleSessions(ctx, worktreePath, sessions)
	}
	return sessions, ambiguous, fromFallback
}

// sessionsThatEditedWorktree returns the sessions of allStates, other than
// those in matched, that recorded edits in worktreePath from elsewhere (an
// agent launched in another worktree writing here by path). However idle,
// they join a commit here, held to those edits.
func sessionsThatEditedWorktree(ctx context.Context, allStates, matched []*SessionState, worktreePath string) []*SessionState {
	var edited []*SessionState
	for _, state := range allStates {
		if state.Kind.IsImported() || state.AdoptedIntoWorktreePath != "" || linkingSetContains(matched, state.SessionID) {
			continue
		}
		if hasWorktreeEntry(ctx, state, worktreePath) {
			edited = append(edited, state)
		}
	}
	return edited
}

func linkingSetContains(states []*SessionState, id string) bool {
	for _, st := range states {
		if st.SessionID == id {
			return true
		}
	}
	return false
}

// findSessionByCommitAncestry attributes the running commit to the session
// whose recorded owner process is an ancestor of this hook process. The
// owner is the proclive.Identity that captureSessionOwner already persists
// on every turn start (SessionState.Owner) — the same fingerprint liveness
// checks use, carrying host, boot, and start-time guards so a recycled PID
// or an identity recorded on another machine can never match. A commit hook
// whose ancestry contains a session's owner was spawned (however indirectly)
// by that session's agent, in whatever worktree the commit happens.
//
// When owners at different depths of the ancestry both match — a nested
// agent and the outer agent that spawned it — the nearest ancestor wins: the
// process closest to the commit is its author. Recency only breaks ties
// within one depth (the same agent process hosting several sessions over its
// lifetime, e.g. after a resume): there the most recently interacting
// session wins — the one whose turn this commit concludes. Imported sessions
// are historical records and adopted-away tombstones belong to another
// store; neither ever matches. Returns nil when no session's owner is in our
// ancestry (the linking set is then the worktree-matched sessions alone) —
// including on platforms where proclive cannot introspect processes
// (anything but Linux, darwin and Windows), which deliberately fall back to
// worktree matching rather than trusting unverifiable ancestry.
//
// The ancestry is snapshotted once (proclive.CurrentAncestry) and every
// candidate matched in memory: this runs in the commit hook with one state
// file per session in the shared store, so a per-candidate walk would repeat
// the hostname/boot/proc reads dozens of times per commit.
func (s *ManualCommitStrategy) findSessionByCommitAncestry(ctx context.Context, states []*SessionState) *SessionState {
	ancestry, ok := commitAncestry(ctx)
	if !ok {
		return nil
	}
	var best *SessionState
	bestDepth := -1
	for _, state := range states {
		// WorktreePath is required here and NOT by caller resolution: a commit
		// is attributed in order to condense and link it, and both need
		// somewhere to do that, while resolving a caller only names a session.
		if state.Owner == nil || state.WorktreePath == "" || state.Kind.IsImported() || state.AdoptedIntoWorktreePath != "" {
			continue
		}
		depth := ancestry.Depth(*state.Owner)
		if depth < 0 {
			continue
		}
		if best == nil || isNearerOwner(depth, bestDepth, state, best) {
			best, bestDepth = state, depth
		}
	}
	if best != nil {
		logging.Debug(logging.WithComponent(ctx, "checkpoint"),
			"commit attributed to session by process ancestry",
			slog.String("session_id", best.SessionID),
			slog.Int("owner_pid", best.Owner.PID),
			slog.String("owner_name", best.Owner.Name),
		)
	}
	return best
}

// isNearerOwner reports whether an owner match at depth beats the incumbent at
// bestDepth. A depth of -1 means the owner could not be placed in our
// ancestry at all. The contract, for any pair of inputs:
//
//   - exactly one placed — the placed one wins, at any depth;
//   - both placed — the nearer wins, and an exact tie goes to the more
//     recently interacting session;
//   - neither placed — the more recently interacting session wins.
//
// Recency therefore only ever breaks a tie between equals, never across
// depths, where the nearer process is the answer whatever the clocks say. Two
// equal placed depths means one agent process hosting several sessions over
// its lifetime, e.g. after a resume. Two unplaced depths means nothing located
// either, and recency is the last thing left — deliberate rather than a
// fallthrough, though a caller that treats the result as an identification
// must not use it (see claimsRuledOut, which is why resolveCallerIdentity
// reports caller-ambiguous in exactly that case).
//
// The one shared piece between commit attribution
// (findSessionByCommitAncestry, above) and caller resolution
// (resolveCallerIdentity in caller_session.go). Their loops differ in what
// they admit as a candidate, so only the comparison is common — an earlier
// revision extracted the whole loop, which stopped paying for itself the
// moment caller resolution merged its ancestry pass into the environment one
// and left the extraction with a single caller. Attribution never passes an
// unplaced depth today; the contract above holds regardless, so a future
// caller that does needs no change here.
func isNearerOwner(depth, bestDepth int, state, best *SessionState) bool {
	if (depth >= 0) != (bestDepth >= 0) {
		return depth >= 0
	}
	if depth >= 0 {
		return depth < bestDepth || (depth == bestDepth && interactedAfter(state, best))
	}
	return interactedAfter(state, best)
}

// isSessionHomeWorktree reports whether worktreePath — the commit's worktree,
// already resolved by the hook entry point — is the one the session is
// recorded in. Worktree-coupled state (BaseCommit, pending files and their
// recorded hashes) may only be mutated from the session's home worktree; a
// guest-linked commit elsewhere condenses and links without moving it. A
// pure comparison by design: an earlier version re-resolved the worktree
// here and read resolution failure as "home", which would have mutated a
// guest session's state in exactly the way the gate exists to prevent.
func isSessionHomeWorktree(worktreePath string, state *SessionState) bool {
	return worktreePath != "" && state.WorktreePath != "" && filepath.Clean(state.WorktreePath) == filepath.Clean(worktreePath)
}

// committedAtHome is isSessionHomeWorktree for a commit hook that has also
// checked the session's home marker (homeAt): a worktree git re-added at the
// recorded path after removing the home is not it (State.HomeNotHere).
func committedAtHome(repoDir string, state *SessionState) bool {
	return !state.HomeNotHere && isSessionHomeWorktree(repoDir, state)
}

// HookInSessionHome is isSessionHomeWorktree for an agent hook running in
// worktreeRoot: a turn can end in another worktree of the repository (the
// agent resumed there). Such a turn records its tokens, and its changes in
// that worktree's own entry when it can have one (SaveStep), but nothing that
// reads the worktree to update what the session did at home:
// that tree's absence of the home's untracked files is not a deletion, and its
// HEAD and branch are not the session's. A state with no recorded worktree
// (written before WorktreePath existed) counts as home, as before.
func HookInSessionHome(worktreeRoot string, state *SessionState) bool {
	return state.WorktreePath == "" || isSessionHomeWorktree(worktreeRoot, state)
}

func interactedAfter(a, b *SessionState) bool {
	if a.LastInteractionTime == nil {
		return false
	}
	if b.LastInteractionTime == nil {
		return true
	}
	return a.LastInteractionTime.After(*b.LastInteractionTime)
}

// commitOrigin is what a commit hook can prove about who made the commit,
// judged per session.
type commitOrigin int

const (
	// originUnknown: nothing proves either way; today's linking applies.
	originUnknown commitOrigin = iota
	// originAgentMade: the session's agent made the commit (its caller-session
	// variable names the session, or its owner is in the commit's ancestry).
	originAgentMade
	// originForeign: the session's agent provably did not make the commit.
	originForeign
	// originAgentShared: the session's owner is in the commit's ancestry, but
	// so is the owner of another ACTIVE session (one OpenCode service hosts
	// several sessions). It links like agent-made but earns no whole-commit
	// credit, since nothing tells which session committed.
	originAgentShared
)

// commitProvenance records, per session, whether its agent provably made the
// commit a hook is running for, provably did not, or neither. Built once per
// hook from the same listing the hook links against.
//
// Commit linking trusts recency where content detection cannot help: with no
// TTY, prepare-commit-msg stamps any ACTIVE session without checking what the
// commit contains, and post-commit condenses ACTIVE sessions without an
// overlap check. That trust is meant for the agent's own commit. A commit from
// a process outside the agent (a hookless agent, a script or queue job, a GUI
// client) would otherwise carry a mid-turn session that never touched it.
// Linking treats a foreign session like a human commit treats any session: it
// links only on file overlap.
//
// The agent-made side lets post-commit credit every committed file to the
// session whose agent made the commit (condenseOpts.agentCommitFiles).
type commitProvenance struct {
	foreign   map[string]bool
	agentMade map[string]bool
	shared    map[string]bool
	// creditWithheld is set when the commit folds in other commits' work (a
	// squash, or inherited trailers; see linkedTrailersOf): agent-made
	// sessions then link as originAgentShared, without whole-commit credit.
	creditWithheld bool
}

// newCommitProvenance judges each session on positive evidence only.
//
// Agent-made: an agent's caller-session variable names one of the listed
// sessions and claimIsLive holds for it: its owner is alive, or, on a
// platform that cannot introspect processes, the session is ACTIVE (checked before the ancestry
// walk, so it holds when the walk fails or is truncated), or the session's
// recorded owner is in a complete ancestry walk. Nested agents (codex exec run
// by Claude) export both variables, so both sessions count. OpenCode exports
// no caller-session variable and relies on the walk. An IDE-hosted agent's
// owner (agent.IDEHostedAgent) also hosts the user's terminals, so for it the
// walk proves nothing and only the variable counts.
//
// Foreign: the recorded owner is alive and absent from an ancestry walked all
// the way to init, and no caller-session variable names the session.
// Everything else (no owner, a dead or unverifiable owner, a truncated walk, a
// platform that cannot introspect processes) is unknown and keeps today's
// linking.
func newCommitProvenance(ctx context.Context, states []*SessionState) commitProvenance {
	// An agent's shell tool exports its session ID, so a claim is positive
	// evidence the commit runs under that agent even when its recorded owner
	// is not in the walk (hooks spawned by a different long-lived process
	// than the one running commands). A stale variable inherited by a later
	// process must not credit an ended session, so only a live owner counts,
	// except on platforms that cannot introspect processes (Windows), where an
	// active session counts.
	claimed := make(map[string]bool)
	for _, c := range agent.CallerSessionCandidates() {
		claimed[c.SessionID] = true
	}
	p := commitProvenance{agentMade: make(map[string]bool)}
	for _, state := range states {
		if claimed[state.SessionID] && claimIsLive(state) {
			p.agentMade[state.SessionID] = true
		}
	}
	ancestry, ok := commitAncestry(ctx)
	if !ok || !ancestry.Complete() {
		return p
	}
	p.shared, p.foreign = make(map[string]bool), make(map[string]bool)
	// Keyed by Identity.Key: an owner recorded before Identity.OS existed and
	// the same owner recorded since are one owner, not two.
	activeByOwner := make(map[proclive.Identity]int)
	for _, state := range states {
		if state.Owner != nil && state.Phase.IsActive() {
			activeByOwner[state.Owner.Key()]++
		}
	}
	for _, state := range states {
		if state.Owner == nil || claimed[state.SessionID] {
			continue
		}
		p.judgeByAncestry(ctx, state, ancestry, activeByOwner[state.Owner.Key()] > 1)
	}
	return p
}

// claimIsLive reports whether a caller-session claim on state may earn
// credit: its recorded owner is alive. Only where the platform cannot
// introspect processes (Windows), so no owner is ever recorded, does an
// active session count instead. An unrecorded owner or unknown liveness on a
// platform that can introspect earns nothing.
func claimIsLive(state *SessionState) bool {
	if !proclive.Supported() {
		return state.Phase.IsActive()
	}
	return state.Owner != nil && proclive.Check(*state.Owner) == proclive.LivenessAlive
}

// judgeByAncestry records an unclaimed session with an owner as agent-made
// (and shared when sharedOwner) when its owner is in the commit's ancestry,
// or foreign when a live owner is provably absent from it.
func (p commitProvenance) judgeByAncestry(ctx context.Context, state *SessionState, ancestry proclive.Ancestry, sharedOwner bool) {
	if ancestry.Depth(*state.Owner) >= 0 {
		if ownerHostsUserTerminals(state.AgentType) {
			return
		}
		p.agentMade[state.SessionID] = true
		if sharedOwner {
			p.shared[state.SessionID] = true
		}
		return
	}
	if !ancestry.Excludes(*state.Owner) || proclive.Check(*state.Owner) != proclive.LivenessAlive {
		return
	}
	p.foreign[state.SessionID] = true
	logging.Debug(logging.WithComponent(ctx, "checkpoint"),
		"commit is not from this session's agent; linking needs file overlap",
		slog.String("session_id", state.SessionID),
		slog.Int("owner_pid", state.Owner.PID),
		slog.String("owner_name", state.Owner.Name),
	)
}

// ownerHostsUserTerminals reports whether the agent's session owner may be an
// IDE app that also runs the user's terminals (agent.IDEHostedAgent). The
// capability is built-in only, so an unregistered agent type declares none.
func ownerHostsUserTerminals(agentType types.AgentType) bool {
	ag, err := agent.GetByAgentType(agentType)
	if err != nil {
		return false
	}
	ide, ok := agent.AsIDEHostedAgent(ag)
	return ok && ide.OwnerHostsUserTerminals()
}

// origin reports what the hook proved about the session's part in the commit.
func (p commitProvenance) origin(sessionID string) commitOrigin {
	switch {
	case p.shared[sessionID], p.creditWithheld && p.agentMade[sessionID]:
		return originAgentShared
	case p.agentMade[sessionID]:
		return originAgentMade
	case p.foreign[sessionID]:
		return originForeign
	default:
		return originUnknown
	}
}

// isForeign reports whether the session's agent provably did not make the
// commit.
func (p commitProvenance) isForeign(sessionID string) bool {
	return p.foreign[sessionID]
}

// withoutForeign returns sessions minus the foreign ones, preserving order.
func (p commitProvenance) withoutForeign(sessions []*SessionState) []*SessionState {
	if len(p.foreign) == 0 {
		return sessions
	}
	kept := make([]*SessionState, 0, len(sessions))
	for _, state := range sessions {
		if !p.isForeign(state.SessionID) {
			kept = append(kept, state)
		}
	}
	return kept
}

// currentAncestry walks this process's ancestry; a variable so tests can
// count the walks.
var currentAncestry = proclive.CurrentAncestry

// commitAncestryKey holds a commit hook's ancestry snapshot (withCommitAncestry).
type commitAncestryKey struct{}

type commitAncestrySnapshot struct {
	once     sync.Once
	ancestry proclive.Ancestry
	ok       bool
}

// withCommitAncestry gives a commit hook one ancestry snapshot for every
// identity decision it makes (findSessionByCommitAncestry, newCommitProvenance):
// the walk reads the hostname, boot ID and up to maxAncestryDepth processes,
// and each decision describes the same process tree.
func withCommitAncestry(ctx context.Context) context.Context {
	if _, ok := ctx.Value(commitAncestryKey{}).(*commitAncestrySnapshot); ok {
		return ctx
	}
	return context.WithValue(ctx, commitAncestryKey{}, &commitAncestrySnapshot{})
}

// commitAncestry returns the hook's snapshot, walking on first use; without
// one (a caller outside a commit hook) it walks every time.
func commitAncestry(ctx context.Context) (proclive.Ancestry, bool) {
	snap, ok := ctx.Value(commitAncestryKey{}).(*commitAncestrySnapshot)
	if !ok {
		return currentAncestry()
	}
	snap.once.Do(func() { snap.ancestry, snap.ok = currentAncestry() })
	return snap.ancestry, snap.ok
}
