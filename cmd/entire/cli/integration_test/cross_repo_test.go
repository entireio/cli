//go:build integration && (linux || darwin)

package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// Cross-repository linking: with global enable on, a session whose turn
// started in repository A links the commits its agent makes in repository B,
// at commit time, through B's own git hooks. The recorded session owner is the
// test binary, an ancestor of every hook it runs, which is what an agent's own
// commits look like. A and B share one user config directory.

type crossRepo struct {
	a, b      *TestEnv
	configDir string
	sess      *Session
}

func newCrossRepo(t *testing.T) *crossRepo {
	t.Helper()
	if _, ok := proclive.IdentityOf(os.Getpid()); !ok {
		t.Skip("process ancestry is not supported on this platform")
	}
	extra, _ := userTierEnv(t, `{"global_enable": true}`)
	x := &crossRepo{}
	for _, kv := range extra {
		if v, ok := strings.CutPrefix(kv, "ENTIRE_CONFIG_DIR="); ok {
			x.configDir = v
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	x.a = crossRepoEnv(t, filepath.Join(root, "a"), extra)
	x.b = crossRepoEnv(t, filepath.Join(root, "b"), extra)
	x.sess = x.a.NewSession()
	if err := x.a.SimulateUserPromptSubmitWithPromptAndTranscriptPath(x.sess.ID, "work in b", x.sess.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit: %v", err)
	}
	if len(x.pointerFiles(t)) == 0 {
		if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
			t.Skip("process liveness is unsupported on this platform")
		}
		t.Fatal("turn start recorded no session owner")
	}
	return x
}

// crossRepoEnv creates an Entire-enabled repository with one commit at dir.
func crossRepoEnv(t *testing.T, dir string, extra []string) *TestEnv {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	env := NewTestEnv(t)
	env.RepoDir = dir
	env.ExtraEnv = extra
	env.InitRepo()
	env.InitEntire()
	env.WriteFile("README.md", "# "+filepath.Base(dir))
	env.GitAdd("README.md")
	env.GitCommit("Initial commit")
	env.GitCheckoutNewBranch("feature/cross")
	return env
}

func (x *crossRepo) pointerFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(x.configDir, "session-owners", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// writePointer files a pointer for sessionID owned by owner.
func (x *crossRepo) writePointer(t *testing.T, sessionID string, owner proclive.Identity) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"session_id": sessionID, "owner": owner, "worktree": x.a.RepoDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(x.configDir, "session-owners", sessionID+"-extra.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// killOwners rewrites every pointer's owner to one proclive reports exited.
func (x *crossRepo) killOwners(t *testing.T) {
	t.Helper()
	for _, file := range x.pointerFiles(t) {
		var p map[string]any
		data, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(data, &p) != nil {
			t.Fatalf("read pointer %s: %v", file, err)
		}
		owner, ok := p["owner"].(map[string]any)
		if !ok {
			t.Fatalf("pointer %s has no owner", file)
		}
		owner["start"] = "exited-long-ago"
		if data, err = json.Marshal(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// editPointers applies edit to every pointer of sessionID, removing the
// pointer when edit returns false.
func (x *crossRepo) editPointers(t *testing.T, sessionID string, edit func(p map[string]any) bool) {
	t.Helper()
	found := false
	for _, file := range x.pointerFiles(t) {
		var p map[string]any
		data, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(data, &p) != nil {
			t.Fatalf("read pointer %s: %v", file, err)
		}
		if p["session_id"] != sessionID {
			continue
		}
		found = true
		if !edit(p) {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if data, err = json.Marshal(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !found {
		t.Fatalf("no pointer for session %s", sessionID)
	}
}

// commitInB commits file in B as the agent and returns the commit's
// checkpoint ID, or "" when the commit was not linked.
func (x *crossRepo) commitInB(t *testing.T, file string) (sha, cpID string) {
	t.Helper()
	x.b.WriteFile(file, "committed by the agent")
	x.b.GitCommitWithHooksAsAgent("agent commit "+file, file)
	sha = x.b.GetHeadHash()
	return sha, x.b.GetCheckpointIDFromCommitMessage(sha)
}

func (x *crossRepo) assertUnlinked(t *testing.T, file string) {
	t.Helper()
	if sha, cpID := x.commitInB(t, file); cpID != "" {
		t.Fatalf("commit in B linked (checkpoint %s):\n%s", cpID, x.b.GetCommitMessage(sha))
	}
}

// treeDigest hashes every file under dir, so a test can tell the home
// repository was not written.
func treeDigest(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write([]byte(path + "\x00"))
		h.Write(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestCrossRepo_AgentCommitLinksAndLeavesHomeUntouched(t *testing.T) {
	t.Parallel()
	x := newCrossRepo(t)
	before := treeDigest(t, x.a.RepoDir)

	sha, cpID := x.commitInB(t, "linked.txt")
	if cpID == "" {
		t.Fatalf("agent commit in B not linked:\n%s", x.b.GetCommitMessage(sha))
	}
	meta := readSessionMetadata(t, x.b, cpID)
	m := meta.CrossRepo
	if m == nil || m.CommitSHA != sha || m.SessionID != x.sess.ID || len(m.HomeRepoID) != 32 || m.Repo != "b" {
		t.Fatalf("checkpoint %s is not a marker of %s for %s: %+v", cpID, x.sess.ID, sha, m)
	}
	if meta.SessionID != x.sess.ID || meta.TokenUsage != nil {
		t.Errorf("marker metadata: session %q, tokens %+v", meta.SessionID, meta.TokenUsage)
	}
	wantLine := "Linked commit " + sha + "; session " + x.sess.ID + "'s log is in another repository (id " + m.HomeRepoID + ")"
	if out := x.b.RunCLI("checkpoint", "explain", cpID); !strings.Contains(out, wantLine) {
		t.Errorf("explain does not show the marker line %q:\n%s", wantLine, out)
	}
	assertMarkerJSONExport(t, x.b, cpID, sha, x.sess.ID)
	if after := treeDigest(t, x.a.RepoDir); after != before {
		t.Error("committing in B changed the home repository")
	}
}

func TestCrossRepo_RepositoryNotRecordedIsSkipped(t *testing.T) {
	t.Parallel()
	x := newCrossRepo(t)
	x.b.WriteFile(".entire/settings.local.json", `{"enabled": false}`)
	x.assertUnlinked(t, "skip.txt")
}

func TestCrossRepo_GlobalEnableOffIsSkipped(t *testing.T) {
	t.Parallel()
	x := newCrossRepo(t)
	if err := os.WriteFile(filepath.Join(x.configDir, usersettings.FileName), []byte(`{"global_enable": false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	x.assertUnlinked(t, "off.txt")
}

// A caller-session variable alone is no evidence: it names the session, whose
// only live pointer is owned by a process that is not an ancestor of the
// commit (its turn-start owner exited), so the commit stays unlinked.
func TestCrossRepo_EnvWithoutAncestorIsSkipped(t *testing.T) {
	t.Parallel()
	x := newCrossRepo(t)
	x.killOwners(t)
	sleeper := exec.CommandContext(t.Context(), "sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }) //nolint:errcheck // best-effort reap of the helper
	live, ok := proclive.IdentityOf(sleeper.Process.Pid)
	if !ok {
		t.Skip("process identity is not available")
	}
	x.writePointer(t, x.sess.ID, live)
	x.b.ExtraEnv = append(x.b.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+x.sess.ID)
	x.assertUnlinked(t, "env-only.txt")
}

// One owner hosting two sessions of A (OpenCode): only the active one counts.
// A second active session on that owner leaves the commit unlinked.
func TestCrossRepo_SharedOwner(t *testing.T) {
	t.Parallel()
	self, ok := proclive.IdentityOf(os.Getpid())
	if !ok {
		t.Skip("process identity is not available")
	}
	x := newCrossRepo(t)
	x.writePointer(t, "idle-on-same-owner", self)
	if _, cpID := x.commitInB(t, "one-active.txt"); cpID == "" {
		t.Fatal("the owner's one active session was not linked")
	}
	second := x.a.NewSession()
	if err := x.a.SimulateUserPromptSubmitWithPromptAndTranscriptPath(second.ID, "more", second.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit: %v", err)
	}
	x.assertUnlinked(t, "two-active.txt")
}

// Two sessions whose owners are both ancestors of the commit (nested agents):
// the commit is not guessed onto either.
func TestCrossRepo_AmbiguousAncestryIsSkipped(t *testing.T) {
	t.Parallel()
	x := newCrossRepo(t)
	self, ok := proclive.IdentityOf(os.Getpid())
	if !ok {
		t.Skip("process identity is not available")
	}
	parent, ok := proclive.IdentityOf(os.Getppid())
	if !ok {
		t.Skip("parent identity is not available")
	}
	x.writePointer(t, "other-self", self)
	x.writePointer(t, "other-parent", parent)
	x.assertUnlinked(t, "ambiguous.txt")
}

// A commit that belongs to one of B's own sessions links the normal way: no
// marker, no second link.
func TestCrossRepo_InRepoSessionWins(t *testing.T) {
	t.Parallel()
	x := newCrossRepo(t)
	own := x.b.NewSession()
	if err := x.b.SimulateUserPromptSubmitWithPromptAndTranscriptPath(own.ID, "write own.txt", own.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit in B: %v", err)
	}
	x.b.WriteFile("own.txt", "committed by the agent")
	own.CreateTranscript("write own.txt", []FileChange{{Path: "own.txt", Content: "committed by the agent"}})
	sha, cpID := x.commitInB(t, "own.txt")
	if cpID == "" {
		t.Fatalf("commit of B's own session not linked:\n%s", x.b.GetCommitMessage(sha))
	}
	meta := readSessionMetadata(t, x.b, cpID)
	if meta.CrossRepo != nil || meta.SessionID != own.ID {
		t.Fatalf("checkpoint %s: session %q, marker %+v; want B's own session %q and no marker", cpID, meta.SessionID, meta.CrossRepo, own.ID)
	}
}

// A session of B's whose agent is not making the commit (its owner is no
// ancestor of it) neither blocks the link nor receives the commit, even when
// it touched the committed file.
func TestCrossRepo_UnrelatedRepoSessionDoesNotBlock(t *testing.T) {
	t.Parallel()
	x := newCrossRepo(t)
	x.b.SessionCounter = 100 // an ID distinct from A's session
	other := x.b.NewSession()
	if err := x.b.SimulateUserPromptSubmitWithPromptAndTranscriptPath(other.ID, "write shared.txt", other.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit in B: %v", err)
	}
	other.CreateTranscript("write shared.txt", []FileChange{{Path: "shared.txt", Content: "committed by the agent"}})
	state, err := x.b.GetSessionState(other.ID)
	if err != nil || state == nil || state.Owner == nil {
		t.Fatalf("B's session state: %+v, %v", state, err)
	}
	sleeper := exec.CommandContext(t.Context(), "sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Wait() }) //nolint:errcheck // killed with the test context
	live, ok := proclive.IdentityOf(sleeper.Process.Pid)
	if !ok {
		t.Skip("process identity is not available")
	}
	state.Owner = &live // alive, and no ancestor of the commit
	if err := x.b.WriteSessionState(other.ID, state); err != nil {
		t.Fatal(err)
	}
	// B's turn start filed a pointer for B's session on the same owner beside
	// A's; a pointer homed in B is never a cross-repo candidate there.

	sha, cpID := x.commitInB(t, "shared.txt")
	if cpID == "" {
		t.Fatalf("agent commit in B not linked:\n%s", x.b.GetCommitMessage(sha))
	}
	meta := readSessionMetadata(t, x.b, cpID)
	if meta.CrossRepo == nil || meta.SessionID != x.sess.ID {
		t.Fatalf("checkpoint %s: session %q, marker %+v; want a marker of %q", cpID, meta.SessionID, meta.CrossRepo, x.sess.ID)
	}
	// HEAD moved under B's own session, so its base follows it.
	after, err := x.b.GetSessionState(other.ID)
	if err != nil || after == nil || after.BaseCommit != sha {
		t.Fatalf("B's session base after the linked commit = %+v, %v; want %s", after, err, sha)
	}
}

// A marker has no transcript, so JSON export must still succeed and carry
// the cross-repository link.
func assertMarkerJSONExport(t *testing.T, env *TestEnv, cpID, sha, sessionID string) {
	t.Helper()
	out, err := env.RunCLIWithError("checkpoint", "explain", cpID, "--json")
	if err != nil {
		t.Fatalf("explain --json of marker %s failed: %v\n%s", cpID, err, out)
	}
	start := strings.Index(out, "{")
	if start < 0 {
		t.Fatalf("explain --json printed no JSON:\n%s", out)
	}
	var export struct {
		CheckpointID string `json:"checkpoint_id"`
		Sessions     []struct {
			SessionID string `json:"session_id"`
			CrossRepo *struct {
				CommitSHA  string `json:"commit_sha"`
				HomeRepoID string `json:"home_repo_id"`
			} `json:"cross_repo"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(out[start:]), &export); err != nil {
		t.Fatalf("explain --json output is not JSON: %v\n%s", err, out)
	}
	if export.CheckpointID != cpID || len(export.Sessions) != 1 {
		t.Fatalf("export: checkpoint %q, %d sessions\n%s", export.CheckpointID, len(export.Sessions), out)
	}
	s := export.Sessions[0]
	if s.SessionID != sessionID || s.CrossRepo == nil || s.CrossRepo.CommitSHA != sha || len(s.CrossRepo.HomeRepoID) != 32 {
		t.Errorf("export session does not carry the marker:\n%s", out)
	}
}

// Nested agents that both publish a variable: an outer agent (here Codex,
// owned by the test binary's parent) runs an inner one (Claude, owned by the
// test binary), which commits in B. Both owners are ancestors of the commit
// hook, so the innermost session is the committer and is linked. When the
// inner session has no pointer, its claim cannot be placed and could be the
// nearer one, so the commit is not linked to the outer session either.
func TestCrossRepo_NestedClaimsLinkTheInnermost(t *testing.T) {
	t.Parallel()
	parent, ok := proclive.IdentityOf(os.Getppid())
	if !ok {
		t.Skip("parent identity is not available")
	}
	x := newCrossRepo(t)
	inner := x.sess
	outer := x.a.NewSession()
	if err := x.a.SimulateUserPromptSubmitWithPromptAndTranscriptPath(outer.ID, "run the inner agent", outer.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit: %v", err)
	}
	x.editPointers(t, outer.ID, func(p map[string]any) bool {
		p["owner"], p["agent"] = parent, "Codex"
		return true
	})
	// A real hook runs under git's hook shell, never as the agent's child.
	x.b.HooksViaShell = true
	x.b.ExtraEnv = append(x.b.ExtraEnv, "CODEX_SESSION_ID="+outer.ID, "CLAUDE_CODE_SESSION_ID="+inner.ID)

	sha, cpID := x.commitInB(t, "nested.txt")
	if cpID == "" {
		t.Fatalf("nested agent commit in B not linked:\n%s", x.b.GetCommitMessage(sha))
	}
	if meta := readSessionMetadata(t, x.b, cpID); meta.CrossRepo == nil || meta.SessionID != inner.ID {
		t.Fatalf("checkpoint %s: session %q, marker %+v; want a marker of the inner session %q", cpID, meta.SessionID, meta.CrossRepo, inner.ID)
	}

	x.editPointers(t, inner.ID, func(map[string]any) bool { return false })
	x.assertUnlinked(t, "inner-unplaced.txt")
}
