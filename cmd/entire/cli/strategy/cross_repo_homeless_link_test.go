package strategy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	_ "github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
)

// inTurn is a homeless pointer of sessionID on owner with a turn started at
// t0.
func inTurn(sessionID string, owner proclive.Identity) crossRepoPointer {
	return crossRepoPointer{
		SessionID: sessionID, AgentType: agent.AgentTypeClaudeCode, Owner: owner,
		UpdatedAt: t0, TurnState: homelessTurnInProgress, TurnStartedAt: t0, TurnID: "turn-" + sessionID,
	}
}

// The selection matrix for sessions started outside any repository: a
// homeless pointer links only when claimed, its owner made the commit, a
// fresh turn is in progress, and nothing else could have made it.
func TestSelect_HomelessMatrix(t *testing.T) {
	t.Parallel()
	now := t0.Add(time.Minute)
	ended := inTurn("h", ownerA)
	ended.Ended = true
	idle := inTurn("h", ownerA)
	idle.TurnState = homelessTurnIdle
	stale := inTurn("h", ownerA)
	stale.TurnStartedAt, stale.UpdatedAt = t0.Add(-homelessTurnMaxAge-time.Minute), t0.Add(-homelessTurnMaxAge-time.Minute)
	ide := inTurn("h", ownerA)
	ide.AgentType = agent.AgentTypeCursor
	homedSameOwner := crossRepoPointer{SessionID: "homed", Owner: ownerA, Worktree: "/home"}
	homedOuter := crossRepoPointer{SessionID: "homed", Owner: ownerB, Worktree: "/home"}
	otherInTurn := inTurn("h2", ownerA)
	otherInTurn.UpdatedAt, otherInTurn.TurnStartedAt = t0.Add(-time.Minute), t0.Add(-time.Minute)
	dead := func(proclive.Identity) proclive.Liveness { return proclive.LivenessDead }

	a0 := map[proclive.Identity]int{ownerA: 0}
	tests := map[string]struct {
		pointers []crossRepoPointer
		env      []string
		depths   map[proclive.Identity]int
		check    func(proclive.Identity) proclive.Liveness
		want     string
	}{
		"claimed in-progress turn links": {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"h"}, a0, allAlive, "h"},
		"owner not an ancestor":          {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"h"}, nil, allAlive, ""},
		"unclaimed is never linked":      {[]crossRepoPointer{inTurn("h", ownerA)}, nil, a0, allAlive, ""},
		"env names another session":      {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"zz"}, a0, allAlive, ""},
		"ended session":                  {[]crossRepoPointer{ended}, []string{"h"}, a0, allAlive, ""},
		"owner exited":                   {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"h"}, a0, dead, ""},
		"idle after turn end":            {[]crossRepoPointer{idle}, []string{"h"}, a0, allAlive, ""},
		"stale turn after a missed end":  {[]crossRepoPointer{stale}, []string{"h"}, a0, allAlive, ""},
		"IDE owner hosts user terminals": {[]crossRepoPointer{ide}, []string{"h"}, a0, allAlive, ""},
		// One process can run several sessions; the claim names which.
		"named session beside a homed one on its owner": {[]crossRepoPointer{inTurn("h", ownerA), homedSameOwner}, []string{"h"}, a0, allAlive, "h"},
		"two sessions on one owner, env names one":      {[]crossRepoPointer{inTurn("h", ownerA), otherInTurn}, []string{"h"}, a0, allAlive, "h"},
		"two sessions on one owner, no env":             {[]crossRepoPointer{inTurn("h", ownerA), otherInTurn}, nil, a0, allAlive, ""},
		"two sessions on one owner, env names unknown":  {[]crossRepoPointer{inTurn("h", ownerA), otherInTurn}, []string{"zz"}, a0, allAlive, ""},
		"tie between two claimed sessions":              {[]crossRepoPointer{inTurn("h", ownerA), inTurn("h2", ownerB)}, []string{"h", "h2"}, map[proclive.Identity]int{ownerA: 0, ownerB: 0}, allAlive, ""},
		// Homed and homeless sessions in one process tree: the claim picks the
		// homeless session nearest the commit...
		"homeless nearer than a homed outer session": {[]crossRepoPointer{inTurn("h", ownerA), homedOuter}, []string{"h"}, map[proclive.Identity]int{ownerA: 0, ownerB: 1}, allAlive, "h"},
		// ...never the homed one when a homeless owner is nearer...
		"homed claim with a nearer homeless owner": {[]crossRepoPointer{inTurn("h", ownerA), homedOuter}, []string{"homed"}, map[proclive.Identity]int{ownerA: 0, ownerB: 1}, allAlive, ""},
		// ...and, unclaimed, the homeless ancestor competes rather than
		// letting the homed session take the commit.
		"unclaimed homeless ancestor blocks a homed link": {[]crossRepoPointer{inTurn("h", ownerA), homedOuter}, nil, map[proclive.Identity]int{ownerA: 0, ownerB: 1}, allAlive, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ev := evidence(tc.env, tc.depths)
			ev.linkable = func(p crossRepoPointer) bool { return homelessLinkable(p, now, tc.check) }
			got := selectCrossRepoPointer(tc.pointers, ev)
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("got session %q, want no link", got.SessionID)
			case tc.want != "" && (got == nil || got.SessionID != tc.want):
				t.Fatalf("got %+v, want session %q", got, tc.want)
			}
		})
	}
}

// Unclaimed, a homeless session on the same owner as an active homed one
// competes with it: one owner running both proves neither made the commit,
// so it stays unlinked rather than going to the homed session.
func TestSelect_UnclaimedHomelessBlocksActiveHomedOnSameOwner(t *testing.T) {
	t.Parallel()
	now := t0.Add(time.Minute)
	homed := crossRepoPointer{SessionID: "homed", Owner: ownerA, Worktree: "/home"}
	ev := evidence(nil, map[proclive.Identity]int{ownerA: 0})
	ev.active = func(p crossRepoPointer) bool { return p.SessionID == homed.SessionID }
	ev.linkable = func(p crossRepoPointer) bool { return homelessLinkable(p, now, allAlive) }
	if got := selectCrossRepoPointer([]crossRepoPointer{inTurn("h", ownerA), homed}, ev); got != nil {
		t.Fatalf("got session %q, want no link", got.SessionID)
	}
	// Beside an idle homed session instead, the active homed one is picked.
	idle := crossRepoPointer{SessionID: "idle", Owner: ownerA, Worktree: "/home"}
	if got := selectCrossRepoPointer([]crossRepoPointer{homed, idle}, ev); got == nil || got.SessionID != homed.SessionID {
		t.Fatalf("got %+v, want the active homed session", got)
	}
}

// A claim names a session and its agent: another agent's variable carrying
// the same ID does not link it.
func TestSelect_HomelessClaimMatchesAgent(t *testing.T) {
	t.Parallel()
	now := t0.Add(time.Minute)
	pointers := []crossRepoPointer{inTurn("h", ownerA), inTurn("h2", ownerA)}
	for agentType, want := range map[types.AgentType]string{agent.AgentTypeClaudeCode: "h", agent.AgentTypeCodex: ""} {
		ev := evidence(nil, map[proclive.Identity]int{ownerA: 0})
		ev.envClaims = []agent.CallerSessionCandidate{{SessionID: "h", AgentType: agentType}}
		ev.linkable = func(p crossRepoPointer) bool { return homelessLinkable(p, now, allAlive) }
		got := selectCrossRepoPointer(pointers, ev)
		if (want == "" && got != nil) || (want != "" && (got == nil || got.SessionID != want)) {
			t.Errorf("claim by %s: got %+v, want %q", agentType, got, want)
		}
	}
}

// Codex app-server runs concurrent threads in one process: every git
// process has the app-server as its parent, and only CODEX_SESSION_ID (the
// thread's own ID, which Codex hooks also report as the session ID) tells
// them apart. Each commit links to the thread its variable names.
func TestSelect_HomelessCodexThreadsInOneProcess(t *testing.T) {
	t.Parallel()
	now := t0.Add(time.Minute)
	const threadA, threadB = "01a2817d-4688-7431-9732-d5e8f48c6d55", "01a2817d-46ff-78f1-9785-6b88ed64e255"
	codexThread := func(id string) crossRepoPointer {
		p := inTurn(id, ownerA)
		p.AgentType = agent.AgentTypeCodex
		return p
	}
	pointers := []crossRepoPointer{codexThread(threadA), codexThread(threadB)}
	for _, want := range []string{threadA, threadB} {
		ev := evidence(nil, map[proclive.Identity]int{ownerA: 0})
		ev.envClaims = []agent.CallerSessionCandidate{{SessionID: want, AgentType: agent.AgentTypeCodex}}
		ev.linkable = func(p crossRepoPointer) bool { return homelessLinkable(p, now, allAlive) }
		if got := selectCrossRepoPointer(pointers, ev); got == nil || got.SessionID != want {
			t.Errorf("CODEX_SESSION_ID=%s: got %+v", want, got)
		}
	}
}

// Turn start records an in-progress turn with an ID; turn
// end leaves it idle, so a commit after it is unlinked; a session start mid-turn
// (Claude Code's after auto-compaction) keeps the turn.
func TestHomelessRecorder_TurnState(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessSessionStart, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0})
	if p := readHomeless(t)[0]; p.TurnState == homelessTurnInProgress {
		t.Fatalf("after session start: %+v", p)
	}
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessTurnStart, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0.Add(time.Minute)})
	p := readHomeless(t)[0]
	if p.TurnState != homelessTurnInProgress || p.TurnID == "" || !p.TurnStartedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("after turn start: %+v", p)
	}
	if !homelessLinkable(p, t0.Add(2*time.Minute), allAlive) {
		t.Fatal("a recorded turn start is not linkable")
	}
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessTurnEnd, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0.Add(3 * time.Minute)})
	p = readHomeless(t)[0]
	if p.TurnState != homelessTurnIdle {
		t.Fatalf("after turn end: %+v", p)
	}
	if homelessLinkable(p, t0.Add(4*time.Minute), allAlive) {
		t.Fatal("a session after turn end is linkable")
	}
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessTurnStart, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0.Add(5 * time.Minute), TurnID: "agent-turn"})
	if p = readHomeless(t)[0]; p.TurnID != "agent-turn" {
		t.Fatalf("the agent's turn ID was not kept: %+v", p)
	}
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessSessionStart, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0.Add(6 * time.Minute)})
	if p = readHomeless(t)[0]; p.TurnState != homelessTurnInProgress || p.TurnID != "agent-turn" {
		t.Fatalf("a session start mid-turn ended the turn: %+v", p)
	}
}

// Post-commit uses the pointer selection chose: for a resumed session with
// pointers from two owners, the one in the commit's ancestry, not the newest.
func TestStampedHomelessPointer_UsesSelectedOwner(t *testing.T) {
	t.Parallel()
	older := inTurn("s", ownerA)
	newer := inTurn("s", ownerB)
	newer.UpdatedAt, newer.TurnID = t0.Add(time.Hour), "turn-newer"
	pointers := []crossRepoPointer{older, newer}
	got := stampedHomelessPointer(pointers, "s", evidence(nil, map[proclive.Identity]int{ownerA: 0}).depth)
	if got == nil || got.Owner != ownerA || got.TurnID != older.TurnID {
		t.Fatalf("got %+v, want the ancestor owner's pointer", got)
	}
	nearest := stampedHomelessPointer(pointers, "s", evidence(nil, map[proclive.Identity]int{ownerA: 2, ownerB: 1}).depth)
	if nearest == nil || nearest.Owner != ownerB {
		t.Fatalf("got %+v, want the nearest owner's pointer", nearest)
	}
	if stampedHomelessPointer(pointers, "s", evidence(nil, nil).depth) != nil {
		t.Fatal("picked a pointer whose owner is no ancestor")
	}
}

// Post-commit applies selection's ancestry rule to homed pointers too: a
// session homed under an owner that has since exited and resumed outside any
// repository links through the pointer of the owner making the commit, not
// the stale homed one, whose home and turn would be wrong.
func TestStampedPointer_HomedNeedsAncestorOwner(t *testing.T) {
	t.Parallel()
	staleHomed := crossRepoPointer{SessionID: "s", Owner: ownerA, Worktree: "/home", TurnID: "turn-old"}
	resumed := inTurn("s", ownerB)
	depth := evidence(nil, map[proclive.Identity]int{ownerB: 0}).depth
	got := stampedPointer([]crossRepoPointer{staleHomed}, []crossRepoPointer{resumed}, "s", depth)
	if got == nil || got.Owner != ownerB || got.Worktree != "" {
		t.Fatalf("got %+v, want the resumed homeless pointer", got)
	}
	// A homed pointer whose owner is making the commit is still the one used.
	homed := stampedPointer([]crossRepoPointer{staleHomed}, []crossRepoPointer{resumed}, "s",
		evidence(nil, map[proclive.Identity]int{ownerA: 0, ownerB: 1}).depth)
	if homed == nil || homed.Owner != ownerA || homed.Worktree == "" {
		t.Fatalf("got %+v, want the ancestor's homed pointer", homed)
	}
}

// firstDirNames stops at its limit across batches and lists a small
// directory whole.
func TestFirstDirNames_Bounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for i := range crossRepoGCMaxFiles + 10 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("p%d.json", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if got := len(firstDirNames(root, crossRepoGCMaxFiles+5)); got != crossRepoGCMaxFiles+5 {
		t.Errorf("limited listing = %d names", got)
	}
	if got := len(firstDirNames(root, 4*crossRepoGCMaxFiles)); got != crossRepoGCMaxFiles+10 {
		t.Errorf("full listing = %d names", got)
	}
}
