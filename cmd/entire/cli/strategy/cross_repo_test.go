package strategy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

var (
	ownerA = proclive.Identity{PID: 101, Start: "a", Host: "h"}
	ownerB = proclive.Identity{PID: 102, Start: "b", Host: "h"}
)

// evidence builds commit evidence: env session IDs, the owners that are
// alive, and the owners' ancestry depths.
func evidence(env []string, alive []proclive.Identity, depths map[proclive.Identity]int) crossRepoEvidence {
	return crossRepoEvidence{
		envSessionIDs: env,
		liveness: func(id proclive.Identity) proclive.Liveness {
			for _, a := range alive {
				if a == id {
					return proclive.LivenessAlive
				}
			}
			return proclive.LivenessDead
		},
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
	tests := map[string]struct {
		pointers []crossRepoPointer
		ev       crossRepoEvidence
		want     string
	}{
		"no pointers":                        {nil, evidence([]string{"sa"}, nil, nil), ""},
		"live env session links":             {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, []proclive.Identity{ownerB}, nil), "sb"},
		"dead env session is ignored":        {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, nil, nil), ""},
		"dead env session falls to ancestry": {[]crossRepoPointer{pa, pb}, evidence([]string{"sb"}, nil, map[proclive.Identity]int{ownerA: 1}), "sa"},
		"env names no pointer":               {[]crossRepoPointer{pa}, evidence([]string{"zz"}, []proclive.Identity{ownerA}, nil), ""},
		"single ancestor links":              {[]crossRepoPointer{pa, pb}, evidence(nil, nil, map[proclive.Identity]int{ownerB: 0}), "sb"},
		"ambiguous ancestry is unlinked":     {[]crossRepoPointer{pa, pb}, evidence(nil, nil, map[proclive.Identity]int{ownerA: 0, ownerB: 2}), ""},
		"ambiguous env falls to ancestry": {
			[]crossRepoPointer{pa, pb},
			evidence([]string{"sa", "sb"}, []proclive.Identity{ownerA, ownerB}, map[proclive.Identity]int{ownerA: 0}), "sa",
		},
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
