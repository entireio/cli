package strategy

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// globalOn points the user config at a fresh directory with global enable on
// and returns it.
func globalOn(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, dir)
	if err := os.WriteFile(filepath.Join(dir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func claim(sessionID string, agentType types.AgentType, name types.AgentName) agent.CallerSessionCandidate {
	return agent.CallerSessionCandidate{SessionID: sessionID, AgentType: agentType, AgentName: name}
}

// testResolver resolves local sessions, homed pointers (with their home
// state) and homeless refs from fixed sets.
func testResolver(local []string, homes map[string]string, homeless []string) claimResolver {
	var pointers []crossRepoPointer
	for sessionID, worktree := range homes {
		pointers = append(pointers, crossRepoPointer{SessionID: sessionID, AgentType: agent.AgentTypeClaudeCode, Worktree: worktree})
	}
	return claimResolver{
		local:    func(sessionID string) bool { return slices.Contains(local, sessionID) },
		pointers: pointers,
		home: func(p *crossRepoPointer) *SessionState {
			return &SessionState{SessionID: p.SessionID, AgentType: p.AgentType, WorktreePath: p.Worktree}
		},
		homeless: func(claims []agent.CallerSessionCandidate) map[string]bool {
			found := make(map[string]bool)
			for _, c := range claims {
				if slices.Contains(homeless, c.SessionID) {
					found[string(c.AgentName)+":"+c.SessionID] = true
				}
			}
			return found
		},
	}
}

// Every claimed session that lives outside this repository and is known gets
// a source: no ancestry, no turn, no tie-break. A session live here is the
// normal path's; an unknown one is skipped.
func TestResolveClaims(t *testing.T) {
	t.Parallel()
	cc, codex := claim("homed", agent.AgentTypeClaudeCode, "claude-code"), claim("free", agent.AgentTypeCodex, "codex")
	tests := map[string]struct {
		claims   []agent.CallerSessionCandidate
		resolver claimResolver
		want     []crossRepoSource
	}{
		"no claims": {nil, testResolver(nil, nil, nil), nil},
		"unknown session is skipped": {
			[]agent.CallerSessionCandidate{claim("zz", agent.AgentTypeClaudeCode, "claude-code")},
			testResolver(nil, map[string]string{"homed": "/a"}, []string{"free"}), nil,
		},
		"homed session": {
			[]agent.CallerSessionCandidate{cc}, testResolver(nil, map[string]string{"homed": "/a"}, nil),
			[]crossRepoSource{{SessionID: "homed", Agent: agent.AgentTypeClaudeCode, HomeWorktree: "/a"}},
		},
		"homeless session": {
			[]agent.CallerSessionCandidate{codex}, testResolver(nil, nil, []string{"free"}),
			[]crossRepoSource{{SessionID: "free", Agent: agent.AgentTypeCodex, AgentName: "codex"}},
		},
		// Nested agents each claim their own session: both link.
		"homed and homeless both link": {
			[]agent.CallerSessionCandidate{cc, codex}, testResolver(nil, map[string]string{"homed": "/a"}, []string{"free"}),
			[]crossRepoSource{
				{SessionID: "homed", Agent: agent.AgentTypeClaudeCode, HomeWorktree: "/a"},
				{SessionID: "free", Agent: agent.AgentTypeCodex, AgentName: "codex"},
			},
		},
		"session live here is left to the normal path": {
			[]agent.CallerSessionCandidate{cc, codex}, testResolver([]string{"homed"}, map[string]string{"homed": "/a"}, []string{"free"}),
			[]crossRepoSource{{SessionID: "free", Agent: agent.AgentTypeCodex, AgentName: "codex"}},
		},
		// A pointer of another agent's session with the same ID is not it.
		"pointer of another agent is not the claim": {
			[]agent.CallerSessionCandidate{claim("homed", agent.AgentTypeCodex, "codex")},
			testResolver(nil, map[string]string{"homed": "/a"}, nil), nil,
		},
		// A homed session has a pointer and maybe a ref of a homeless past:
		// its home wins.
		"homed wins over a session ref": {
			[]agent.CallerSessionCandidate{cc}, testResolver(nil, map[string]string{"homed": "/a"}, []string{"homed"}),
			[]crossRepoSource{{SessionID: "homed", Agent: agent.AgentTypeClaudeCode, HomeWorktree: "/a"}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := resolveClaims(tc.claims, tc.resolver)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A pointer whose home no longer holds the session is no source; the
// session's ref, if any, still is.
func TestResolveClaims_PointerWithoutHomeFallsBackToRef(t *testing.T) {
	t.Parallel()
	r := testResolver(nil, map[string]string{"s": "/gone"}, []string{"s"})
	r.home = func(*crossRepoPointer) *SessionState { return nil }
	got := resolveClaims([]agent.CallerSessionCandidate{claim("s", agent.AgentTypeClaudeCode, "claude-code")}, r)
	want := []crossRepoSource{{SessionID: "s", Agent: agent.AgentTypeClaudeCode, AgentName: "claude-code"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// The personal store is asked only about claims no pointer or local state
// resolved, and not at all when none is left.
func TestResolveClaims_AsksTheStoreOnlyForTheRest(t *testing.T) {
	t.Parallel()
	r := testResolver([]string{"local"}, map[string]string{"homed": "/a"}, nil)
	var asked [][]string
	r.homeless = func(claims []agent.CallerSessionCandidate) map[string]bool {
		var ids []string
		for _, c := range claims {
			ids = append(ids, c.SessionID)
		}
		asked = append(asked, ids)
		return nil
	}
	resolveClaims([]agent.CallerSessionCandidate{
		claim("local", agent.AgentTypeClaudeCode, "claude-code"), claim("homed", agent.AgentTypeClaudeCode, "claude-code"),
	}, r)
	if len(asked) != 0 {
		t.Fatalf("store asked %v with every claim resolved", asked)
	}
	resolveClaims([]agent.CallerSessionCandidate{
		claim("homed", agent.AgentTypeClaudeCode, "claude-code"), claim("other", agent.AgentTypePi, "pi"),
	}, r)
	if len(asked) != 1 || !slices.Equal(asked[0], []string{"other"}) {
		t.Fatalf("store asked %v, want once about [other]", asked)
	}
}

// `entire disable --global` removes the pointers and the legacy homeless
// ones.
func TestClearCrossRepoPointers_RemovesLegacyHomelessDir(t *testing.T) {
	cfg := globalOn(t)
	if err := writeCrossRepoPointer(crossRepoPointer{SessionID: "s2", Owner: ownerB, Worktree: "/repo"}); err != nil {
		t.Fatal(err)
	}
	writeLegacyHomelessPointer(t, cfg)
	if err := ClearCrossRepoPointers(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{crossRepoPointersDir, legacyHomelessPointersDir} {
		if _, err := os.Stat(filepath.Join(cfg, dir)); !os.IsNotExist(err) {
			t.Errorf("%s survived: %v", dir, err)
		}
	}
}

// A homeless session start removes what older binaries left in the legacy
// homeless pointer directory, and leaves the homed pointers alone.
func TestRemoveLegacyHomelessPointers(t *testing.T) {
	cfg := globalOn(t)
	RemoveLegacyHomelessPointers(t.Context()) // nothing there: no error, nothing created
	if _, err := os.Stat(filepath.Join(cfg, legacyHomelessPointersDir)); !os.IsNotExist(err) {
		t.Fatalf("legacy directory created: %v", err)
	}
	writeLegacyHomelessPointer(t, cfg)
	if err := writeCrossRepoPointer(crossRepoPointer{SessionID: "s2", Owner: ownerB, Worktree: "/repo"}); err != nil {
		t.Fatal(err)
	}
	RemoveLegacyHomelessPointers(t.Context())
	if _, err := os.Stat(filepath.Join(cfg, legacyHomelessPointersDir)); !os.IsNotExist(err) {
		t.Errorf("legacy directory survived: %v", err)
	}
	if got := len(readCrossRepoPointers()); got != 1 {
		t.Errorf("%d homed pointers left, want 1", got)
	}
}

func writeLegacyHomelessPointer(t *testing.T, cfg string) {
	t.Helper()
	dir := filepath.Join(cfg, legacyHomelessPointersDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := `{"session_id":"s1","owner":{"pid":1},"worktree":"","started_at":"2026-12-01T12:00:00Z","ended":true}`
	if err := os.WriteFile(filepath.Join(dir, "0123.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A GC pass reads a bounded sample of the pointer directory, and repeated
// passes reach every entry.
func TestSampleDirNames_BoundedAndCovering(t *testing.T) {
	globalOn(t)
	root, err := openCrossRepoPointers(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const total = 3 * crossRepoGCMaxFiles
	for i := range total {
		p := crossRepoPointer{SessionID: "s-" + strconv.Itoa(i), Owner: proclive.Identity{PID: 1000 + i, Host: "h"}, Worktree: "/repo"}
		if err := writeCrossRepoPointerIn(root, p); err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[string]bool)
	for range 60 {
		names := sampleDirNames(root, crossRepoGCMaxFiles)
		if len(names) != crossRepoGCMaxFiles {
			t.Fatalf("sample holds %d names, want %d", len(names), crossRepoGCMaxFiles)
		}
		for _, name := range names {
			seen[name] = true
		}
	}
	if len(seen) != total {
		t.Fatalf("60 passes saw %d of %d entries", len(seen), total)
	}
}
