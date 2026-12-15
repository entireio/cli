package strategy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	_ "github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
)

// inTurn is a homeless pointer of sessionID on owner with a turn started at
// t0 and nothing recorded since.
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
	touched := inTurn("h", ownerA)
	touched.UpdatedAt = t0.Add(time.Second)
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
		"claimed in-progress turn links":    {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"h"}, a0, allAlive, "h"},
		"owner not an ancestor":             {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"h"}, nil, allAlive, ""},
		"unclaimed is never linked":         {[]crossRepoPointer{inTurn("h", ownerA)}, nil, a0, allAlive, ""},
		"env names another session":         {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"zz"}, a0, allAlive, ""},
		"ended session":                     {[]crossRepoPointer{ended}, []string{"h"}, a0, allAlive, ""},
		"owner exited":                      {[]crossRepoPointer{inTurn("h", ownerA)}, []string{"h"}, a0, dead, ""},
		"idle after turn end":               {[]crossRepoPointer{idle}, []string{"h"}, a0, allAlive, ""},
		"stale turn after a missed end":     {[]crossRepoPointer{stale}, []string{"h"}, a0, allAlive, ""},
		"activity recorded after turn":      {[]crossRepoPointer{touched}, []string{"h"}, a0, allAlive, ""},
		"IDE owner hosts user terminals":    {[]crossRepoPointer{ide}, []string{"h"}, a0, allAlive, ""},
		"owner shared with a homed session": {[]crossRepoPointer{inTurn("h", ownerA), homedSameOwner}, []string{"h"}, a0, allAlive, ""},
		// The older session of one owner ended with /clear; the newer links.
		"older session of the owner ended": {[]crossRepoPointer{inTurn("h", ownerA), otherInTurn}, []string{"h"}, a0, allAlive, "h"},
		"tie between two claimed sessions": {[]crossRepoPointer{inTurn("h", ownerA), inTurn("h2", ownerB)}, []string{"h", "h2"}, map[proclive.Identity]int{ownerA: 0, ownerB: 0}, allAlive, ""},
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
			ev.linkable = func(p crossRepoPointer) bool { return homelessLinkable(p, tc.pointers, now, tc.check) }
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

// Turn start records an in-progress turn with an ID and the transcript; turn
// end and session start leave it idle, so a commit after either is unlinked.
func TestHomelessRecorder_TurnState(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessSessionStart, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0})
	if p := readHomeless(t)[0]; p.TurnState != homelessTurnIdle {
		t.Fatalf("after session start: %+v", p)
	}
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessTurnStart, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0.Add(time.Minute), TranscriptPath: "/t.jsonl"})
	p := readHomeless(t)[0]
	if p.TurnState != homelessTurnInProgress || p.TurnID == "" || !p.TurnStartedAt.Equal(t0.Add(time.Minute)) || p.TranscriptPath != "/t.jsonl" {
		t.Fatalf("after turn start: %+v", p)
	}
	if !homelessLinkable(p, []crossRepoPointer{p}, t0.Add(2*time.Minute), allAlive) {
		t.Fatal("a recorded turn start is not linkable")
	}
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessTurnEnd, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0.Add(3 * time.Minute)})
	p = readHomeless(t)[0]
	if p.TurnState != homelessTurnIdle || p.TranscriptPath != "/t.jsonl" {
		t.Fatalf("after turn end: %+v", p)
	}
	if homelessLinkable(p, []crossRepoPointer{p}, t0.Add(4*time.Minute), allAlive) {
		t.Fatal("a session after turn end is linkable")
	}
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: HomelessTurnStart, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0.Add(5 * time.Minute), TurnID: "agent-turn"})
	if p = readHomeless(t)[0]; p.TurnID != "agent-turn" {
		t.Fatalf("the agent's turn ID was not kept: %+v", p)
	}
}

// Checkpoint IDs appended after marker writes survive every later event,
// session end included (garbage collection of an ended pointer is separate).
func TestPointer_CheckpointIDsSurviveLaterEvents(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	record(ctx, HomelessTurnStart, ownerA, t0)
	for _, cp := range []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb", "aaaaaaaaaaaa"} {
		if err := appendHomelessCheckpointID("s1", ownerA, cp); err != nil {
			t.Fatal(err)
		}
	}
	for i, kind := range []HomelessEventKind{HomelessTurnEnd, HomelessSessionStart, HomelessTurnStart, HomelessSessionEnd} {
		record(ctx, kind, ownerA, t0.Add(time.Duration(i+1)*time.Minute))
	}
	got := readHomeless(t)
	if len(got) != 1 || !slices.Equal(got[0].CheckpointIDs, []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb"}) {
		t.Fatalf("checkpoint IDs after later events: %+v", got)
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

// The checkpoint ID goes to the selected owner's pointer only.
func TestAppendHomelessCheckpointID_SelectedPointerOnly(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	record(ctx, HomelessTurnStart, ownerA, t0)
	record(ctx, HomelessTurnStart, ownerB, t0.Add(time.Minute))
	if err := appendHomelessCheckpointID("s1", ownerA, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	for _, p := range readHomeless(t) {
		want := p.Owner == ownerA
		if slices.Contains(p.CheckpointIDs, "aaaaaaaaaaaa") != want {
			t.Errorf("pointer of %+v: checkpoint IDs %v", p.Owner, p.CheckpointIDs)
		}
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
