package strategy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	_ "github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

var (
	ownerA = proclive.Identity{PID: 101, Start: "a", Host: "h"}
	ownerB = proclive.Identity{PID: 102, Start: "b", Host: "h"}
	ownerC = proclive.Identity{PID: 103, Start: "c", Host: "h"}
)

// evidence builds commit evidence: env session IDs (claims of no particular
// agent) and the owners' ancestry depths.
func evidence(env []string, depths map[proclive.Identity]int) crossRepoEvidence {
	var claims []agent.CallerSessionCandidate
	for _, id := range env {
		claims = append(claims, agent.CallerSessionCandidate{SessionID: id})
	}
	return crossRepoEvidence{
		claims: claims,
		depth: func(id proclive.Identity) int {
			if d, ok := depths[id]; ok {
				return d
			}
			return -1
		},
	}
}

func TestSelectCrossRepoPointer(t *testing.T) {
	t.Parallel()
	pa := crossRepoPointer{SessionID: "sa", Owner: ownerA}
	pb := crossRepoPointer{SessionID: "sb", Owner: ownerB}
	ide := crossRepoPointer{SessionID: "sc", Owner: ownerC, AgentType: agent.AgentTypeCursor}
	both := map[proclive.Identity]int{ownerA: 1, ownerB: 0}
	tests := map[string]struct {
		pointers []crossRepoPointer
		ev       crossRepoEvidence
		want     string
	}{
		"no pointers":                       {nil, evidence([]string{"sa"}, nil), ""},
		"env picks among ancestor sessions": {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, both), "sb"},
		// An outer agent's variable inherited by a process it did not spawn.
		"env session not an ancestor is ignored": {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, nil), ""},
		// The variable names a session with no ancestor pointer: no fallback
		// to the one ancestor pointer there is.
		"env naming no ancestor does not fall back": {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, map[proclive.Identity]int{ownerA: 1}), ""},
		"env naming no pointer does not fall back":  {[]crossRepoPointer{pa}, evidence([]string{"zz"}, map[proclive.Identity]int{ownerA: 0}), ""},
		"env names no pointer":                      {[]crossRepoPointer{pa}, evidence([]string{"zz"}, nil), ""},
		"single ancestor links":                     {[]crossRepoPointer{pa, pb}, evidence(nil, map[proclive.Identity]int{ownerB: 0}), "sb"},
		"ambiguous ancestry is unlinked":            {[]crossRepoPointer{pa, pb}, evidence(nil, both), ""},
		// Claude (sa, outer) runs `codex exec` (sb, nearer); both publish a
		// variable and both owners are ancestors: the innermost made it.
		"nested claims link the innermost":        {[]crossRepoPointer{pa, pb}, evidence([]string{"sa", "sb"}, both), "sb"},
		"nested claims on one owner are unlinked": {[]crossRepoPointer{pa, {SessionID: "sb", Owner: ownerA}}, evidence([]string{"sa", "sb"}, both), ""},
		// The inner agent's claim names no pointer (untracked, or its first
		// turn has not landed): it may be the nearer one, so the outer
		// session's pointer is not linked in its place.
		"outer claim with an unplaced inner claim is unlinked": {[]crossRepoPointer{pa}, evidence([]string{"sa", "zz"}, both), ""},
		"inner claim without an ancestor pointer is unlinked":  {[]crossRepoPointer{pa, pb}, evidence([]string{"sa", "sb"}, map[proclive.Identity]int{ownerA: 1}), ""},
		// A session may have a stale pointer of an exited owner beside the
		// live one; any placed pointer places the claim.
		"claim placed by any of its pointers": {[]crossRepoPointer{{SessionID: "sb", Owner: ownerC}, pb, pa}, evidence([]string{"sa", "sb"}, both), "sb"},
		// Claude (sa, outer) runs OpenCode (sb, nearer), which inherits
		// Claude's variable: the claim is not evidence for sa.
		"env claim with a nearer owner is unlinked": {[]crossRepoPointer{pa, pb}, evidence([]string{"sa"}, both), ""},
		"env claim nearest owner links":             {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, both), "sb"},
		// An IDE owner also runs the user's terminals: ancestry alone proves
		// nothing for it, but its own variable does.
		"unclaimed IDE owner is unlinked":             {[]crossRepoPointer{ide}, evidence(nil, map[proclive.Identity]int{ownerC: 2}), ""},
		"IDE ancestor leaves a nearer agent linkable": {[]crossRepoPointer{ide, pb}, evidence(nil, map[proclive.Identity]int{ownerC: 2, ownerB: 0}), "sb"},
		"claimed IDE session links":                   {[]crossRepoPointer{ide}, evidence([]string{"sc"}, map[proclive.Identity]int{ownerC: 2}), "sc"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := selectCrossRepoPointer(tc.pointers, tc.ev)
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("got session %q, want no link", got.SessionID)
			case tc.want != "" && (got == nil || got.SessionID != tc.want):
				t.Fatalf("got %+v, want session %q", got, tc.want)
			}
		})
	}
}

// One owner hosting several sessions (OpenCode): only its active sessions
// count, and more than one leaves the commit unlinked.
func TestSelectCrossRepoPointer_SharedOwner(t *testing.T) {
	t.Parallel()
	s1 := crossRepoPointer{SessionID: "s1", Owner: ownerA}
	s2 := crossRepoPointer{SessionID: "s2", Owner: ownerA}
	other := crossRepoPointer{SessionID: "s3", Owner: ownerB}
	activeSet := func(ids ...string) func(crossRepoPointer) bool {
		return func(p crossRepoPointer) bool { return slices.Contains(ids, p.SessionID) }
	}
	tests := map[string]struct {
		pointers []crossRepoPointer
		active   func(crossRepoPointer) bool
		depths   map[proclive.Identity]int
		want     string
	}{
		"one active session links":         {[]crossRepoPointer{s1, s2}, activeSet("s2"), map[proclive.Identity]int{ownerA: 0}, "s2"},
		"two active sessions are unlinked": {[]crossRepoPointer{s1, s2}, activeSet("s1", "s2"), map[proclive.Identity]int{ownerA: 0}, ""},
		"no active session is unlinked":    {[]crossRepoPointer{s1, s2}, activeSet(), map[proclive.Identity]int{ownerA: 0}, ""},
		// Activity never breaks a tie between different owners.
		"two owners are unlinked": {[]crossRepoPointer{s1, other}, activeSet("s1"), map[proclive.Identity]int{ownerA: 0, ownerB: 1}, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ev := evidence(nil, tc.depths)
			ev.active = tc.active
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

// Pointers are per session, so a second session of one owner does not
// replace the first.
func TestCrossRepoPointers_OneOwnerKeepsEverySession(t *testing.T) {
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	for _, id := range []string{"s1", "s2"} {
		if err := writeCrossRepoPointer(crossRepoPointer{SessionID: id, Owner: ownerA}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(readCrossRepoPointers()); got != 2 {
		t.Fatalf("read %d pointers, want 2", got)
	}
	// A pointer of the same owner whose session state is gone is dropped
	// when the owner records another; a file under any name is reachable.
	dir := filepath.Join(os.Getenv("ENTIRE_CONFIG_DIR"), crossRepoPointersDir)
	home := t.TempDir()
	testutil.InitRepo(t, home)
	legacy := `{"session_id":"old","owner":{"pid":101,"start":"a","host":"h"},"worktree":"` + filepath.ToSlash(home) + `"}`
	if err := os.WriteFile(filepath.Join(dir, "legacy-name.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	gcCrossRepoPointers(context.Background(), crossRepoPointer{SessionID: "s2", Owner: ownerA})
	for _, p := range readCrossRepoPointers() {
		if p.SessionID == "old" {
			t.Fatal("the ended session's pointer under a legacy name survived gc")
		}
	}
}

func TestCrossRepoPointers_WriteReadAndGC(t *testing.T) {
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	self, ok := proclive.IdentityOf(os.Getpid())
	if !ok {
		t.Skip("process identity is not available on this platform")
	}
	dead := self
	dead.Start = "exited-long-ago"
	for _, p := range []crossRepoPointer{{SessionID: "live", Owner: self}, {SessionID: "dead", Owner: dead}} {
		if err := writeCrossRepoPointer(p); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(readCrossRepoPointers()); got != 2 {
		t.Fatalf("read %d pointers, want 2", got)
	}
	gcCrossRepoPointers(context.Background(), crossRepoPointer{SessionID: "live", Owner: self})
	got := readCrossRepoPointers()
	if len(got) != 1 || got[0].SessionID != "live" {
		t.Fatalf("after gc: %+v, want only the live owner's pointer", got)
	}
	if err := ClearCrossRepoPointers(); err != nil {
		t.Fatal(err)
	}
	if got := readCrossRepoPointers(); len(got) != 0 {
		t.Fatalf("after clear: %+v", got)
	}
}

// A pointer naming this repository is its own session's: the normal path
// links it, never a marker.
func TestLoadCrossRepoHome_SameRepositoryIsNotCrossRepo(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "x")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	t.Chdir(dir)
	if _, err := loadCrossRepoHome(context.Background(), "sess", dir); !errors.Is(err, errNotCrossRepo) {
		t.Fatalf("got %v, want errNotCrossRepo", err)
	}
	if _, err := loadCrossRepoHome(context.Background(), "sess", "relative"); err == nil {
		t.Fatal("relative home worktree accepted")
	}
}

func TestPublicRepoKey_NeverALocalPath(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "myrepo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.InitRepo(t, dir)
	if got := publicRepoKey(context.Background(), dir); got != "myrepo" {
		t.Errorf("no origin: got %q, want the directory name", got)
	}
	if got := publicRepoKey(context.Background(), ""); got != "" {
		t.Errorf("empty worktree: got %q", got)
	}
}

// The marker is pushed with the repository it is in, so the home repository
// is stored as an opaque, stable ID, never its name.
func TestCrossRepoHomeID_DoesNotNameTheRepository(t *testing.T) {
	t.Parallel()
	const key = "gh/corp/private-repo"
	got := crossRepoHomeID(key)
	if len(got) != 32 || strings.Contains(got, "corp") || strings.Contains(got, "private") {
		t.Fatalf("home ID %q is not an opaque hash", got)
	}
	if crossRepoHomeID(key) != got || crossRepoHomeID("gh/corp/other") == got {
		t.Fatal("home ID is not a stable per-repository hash")
	}
	if crossRepoHomeID("") != "" {
		t.Fatal("empty key must give an empty ID")
	}
}

// A claim is evidence only for a pointer of the claiming agent.
func TestSelectCrossRepoPointer_ClaimMatchesAgentType(t *testing.T) {
	t.Parallel()
	pa := crossRepoPointer{SessionID: "sa", Owner: ownerA, AgentType: agent.AgentTypeClaudeCode, Worktree: "/w"}
	pb := crossRepoPointer{SessionID: "sb", Owner: ownerB, AgentType: agent.AgentTypeClaudeCode, Worktree: "/w"}
	depths := map[proclive.Identity]int{ownerA: 2, ownerB: 1}
	claim := func(id string, at types.AgentType) agent.CallerSessionCandidate {
		return agent.CallerSessionCandidate{SessionID: id, AgentType: at}
	}
	tests := map[string]struct {
		claims []agent.CallerSessionCandidate
		want   string
	}{
		"matching agent links":           {[]agent.CallerSessionCandidate{claim("sb", agent.AgentTypeClaudeCode)}, "sb"},
		"another agent's claim is not":   {[]agent.CallerSessionCandidate{claim("sb", agent.AgentTypeCodex)}, ""},
		"mismatched inner blocks outer":  {[]agent.CallerSessionCandidate{claim("sa", agent.AgentTypeClaudeCode), claim("sb", agent.AgentTypeCodex)}, ""},
		"nested matching claims link in": {[]agent.CallerSessionCandidate{claim("sa", agent.AgentTypeClaudeCode), claim("sb", agent.AgentTypeClaudeCode)}, "sb"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ev := evidence(nil, depths)
			ev.claims = tc.claims
			got := selectCrossRepoPointer([]crossRepoPointer{pa, pb}, ev)
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("got session %q, want no link", got.SessionID)
			case tc.want != "" && (got == nil || got.SessionID != tc.want):
				t.Fatalf("got %+v, want session %q", got, tc.want)
			}
		})
	}
}

// One owner hosting the claimed session and another: the claim links only
// when its session is also the most recent there, as in caller resolution.
func TestSelectCrossRepoPointer_SharedOwnerClaimNeedsRecency(t *testing.T) {
	t.Parallel()
	now := time.Now()
	older := now.Add(-time.Hour)
	s1 := crossRepoPointer{SessionID: "s1", Owner: ownerA, Worktree: "/w"}
	s2 := crossRepoPointer{SessionID: "s2", Owner: ownerA, Worktree: "/w"}
	last := func(times map[string]time.Time) func(crossRepoPointer) *time.Time {
		return func(p crossRepoPointer) *time.Time {
			if at, ok := times[p.SessionID]; ok {
				return &at
			}
			return nil
		}
	}
	tests := map[string]struct {
		last func(crossRepoPointer) *time.Time
		want string
	}{
		"claimed and newest links":        {last(map[string]time.Time{"s1": now, "s2": older}), "s1"},
		"claimed but older is unlinked":   {last(map[string]time.Time{"s1": older, "s2": now}), ""},
		"unreadable homes keep the claim": {last(nil), "s1"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ev := evidence([]string{"s1"}, map[proclive.Identity]int{ownerA: 1})
			ev.lastInteraction = tc.last
			got := selectCrossRepoPointer([]crossRepoPointer{s1, s2}, ev)
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("got session %q, want no link", got.SessionID)
			case tc.want != "" && (got == nil || got.SessionID != tc.want):
				t.Fatalf("got %+v, want session %q", got, tc.want)
			}
		})
	}
}
