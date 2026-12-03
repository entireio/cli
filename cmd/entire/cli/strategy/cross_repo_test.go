package strategy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

var (
	ownerA = proclive.Identity{PID: 101, Start: "a", Host: "h"}
	ownerB = proclive.Identity{PID: 102, Start: "b", Host: "h"}
)

// evidence builds commit evidence: env session IDs and the owners' ancestry
// depths.
func evidence(env []string, depths map[proclive.Identity]int) crossRepoEvidence {
	return crossRepoEvidence{
		envSessionIDs: env,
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
	pa := crossRepoPointer{SessionID: "sa", Owner: ownerA, Worktree: "/repos/a"}
	pb := crossRepoPointer{SessionID: "sb", Owner: ownerB, Worktree: "/repos/b"}
	both := map[proclive.Identity]int{ownerA: 1, ownerB: 0}
	// Sessions started outside any repository (no worktree): Claude Code
	// publishes its session ID, OpenCode does not, so it never links.
	homelessClaude := crossRepoPointer{SessionID: "hc", Owner: ownerA, AgentType: agent.AgentTypeClaudeCode}
	homelessOpenCode := crossRepoPointer{SessionID: "ho", Owner: ownerA, AgentType: agent.AgentTypeOpenCode}
	ended := crossRepoPointer{SessionID: "se", Owner: ownerA, Worktree: "/repos/a", Ended: true}
	onlyA := map[proclive.Identity]int{ownerA: 0}
	tests := map[string]struct {
		pointers []crossRepoPointer
		ev       crossRepoEvidence
		want     string
	}{
		"no pointers":                       {nil, evidence([]string{"sa"}, nil), ""},
		"env picks among ancestor sessions": {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, both), "sb"},
		// An outer agent's variable inherited by a process it did not spawn.
		"env session not an ancestor is ignored": {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, nil), ""},
		"inherited env falls to ancestry":        {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, map[proclive.Identity]int{ownerA: 1}), "sa"},
		"env names no pointer":                   {[]crossRepoPointer{pa}, evidence([]string{"zz"}, nil), ""},
		"single ancestor links":                  {[]crossRepoPointer{pa, pb}, evidence(nil, map[proclive.Identity]int{ownerB: 0}), "sb"},
		"ambiguous ancestry is unlinked":         {[]crossRepoPointer{pa, pb}, evidence(nil, both), ""},
		"ambiguous env is unlinked":              {[]crossRepoPointer{pa, pb}, evidence([]string{"sa", "sb"}, both), ""},
		"ended session links nothing":            {[]crossRepoPointer{ended}, evidence([]string{"se"}, onlyA), ""},
		// One IDE or agent process can run several sessions: ancestry alone
		// cannot tell which one made the commit.
		"homeless session needs its session ID":         {[]crossRepoPointer{homelessClaude}, evidence(nil, onlyA), ""},
		"homeless session named by env links":           {[]crossRepoPointer{homelessClaude}, evidence([]string{"hc"}, onlyA), "hc"},
		"homeless env naming another session":           {[]crossRepoPointer{homelessClaude}, evidence([]string{"other"}, onlyA), ""},
		"homeless agent without session ID is unlinked": {[]crossRepoPointer{homelessOpenCode}, evidence([]string{"ho"}, onlyA), ""},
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
	gcCrossRepoPointers()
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

// A session started outside any repository has no home to load: it must
// resolve without reaching loadPointerHome, which rejects an empty worktree,
// and only with a transcript in its agent's session store.
func TestResolveCrossRepoSession_Homeless(t *testing.T) {
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	transcript := filepath.Join(claudeDir, "projects", "-work", "hc.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &crossRepoPointer{SessionID: "hc", Owner: ownerA, AgentType: agent.AgentTypeClaudeCode, Transcript: transcript}
	got := resolveCrossRepoSession(t.Context(), p)
	if got == nil || got.home != nil || got.sessionID() != "hc" {
		t.Fatalf("resolveCrossRepoSession = %+v, want a homeless session hc", got)
	}
	for name, mutate := range map[string]func(*crossRepoPointer){
		"ended":                func(p *crossRepoPointer) { p.Ended = true },
		"no transcript":        func(p *crossRepoPointer) { p.Transcript = "" },
		"transcript elsewhere": func(p *crossRepoPointer) { p.Transcript = filepath.Join(t.TempDir(), "x.jsonl") },
	} {
		q := *p
		mutate(&q)
		if got := resolveCrossRepoSession(t.Context(), &q); got != nil {
			t.Errorf("%s: resolved %+v", name, got)
		}
	}
}
