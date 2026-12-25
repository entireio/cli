//go:build integration && (linux || darwin)

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
)

// Sessions started outside any repository (global enable): the agent's hooks
// fire in a plain directory and record a homeless pointer. A commit its agent
// makes in a recorded repository during a turn gets a trailer and a marker
// checkpoint carrying the session ID, with no transcript.

type homelessEnv struct {
	configDir, claudeDir, startDir string
	extra                          []string
	a, b                           *TestEnv
}

func newHomelessEnv(t *testing.T) *homelessEnv {
	t.Helper()
	if _, ok := proclive.IdentityOf(os.Getpid()); !ok {
		t.Skip("process ancestry is not supported on this platform")
	}
	h := &homelessEnv{}
	h.extra, h.claudeDir = userTierEnv(t, `{"global_enable": true}`)
	for _, kv := range h.extra {
		if v, ok := strings.CutPrefix(kv, "ENTIRE_CONFIG_DIR="); ok {
			h.configDir = v
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.startDir = filepath.Join(root, "start")
	if err := os.MkdirAll(h.startDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.a = crossRepoEnv(t, filepath.Join(root, "a"), h.extra)
	h.b = crossRepoEnv(t, filepath.Join(root, "b"), h.extra)
	return h
}

// hook runs a Claude Code hook for sessionID in the start directory, outside
// any repository.
func (h *homelessEnv) hook(t *testing.T, name, sessionID, transcript string) {
	t.Helper()
	h.hookIn(t, h.startDir, name, sessionID, transcript)
}

// hookIn runs a Claude Code hook for sessionID in dir, as when the agent has
// moved there.
func (h *homelessEnv) hookIn(t *testing.T, dir, name, sessionID, transcript string) {
	t.Helper()
	r := NewHookRunner(dir, h.claudeDir, t)
	r.ExtraEnv = h.extra
	input, err := json.Marshal(map[string]string{"session_id": sessionID, "transcript_path": transcript, "prompt": "commit in a and b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.runHookInRepoDir(name, input); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// startTurn writes a transcript and starts a turn of sessionID.
func (h *homelessEnv) startTurn(t *testing.T, sessionID string) string {
	t.Helper()
	transcript := filepath.Join(h.startDir, sessionID+".jsonl")
	line := `{"type":"user","uuid":"u1","message":{"role":"user","content":"commit in a and b"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	h.hook(t, "user-prompt-submit", sessionID, transcript)
	if files, _ := filepath.Glob(filepath.Join(h.configDir, "session-owners-homeless", "*.json")); len(files) == 0 { //nolint:errcheck // empty on error
		t.Fatal("turn start recorded no homeless pointer")
	}
	return transcript
}

// commit commits file in env as the agent of sessionID (its caller-session
// variable set) and returns the commit and its checkpoint ID, "" if unlinked.
func commitAsSession(t *testing.T, env *TestEnv, sessionID, file string) (sha, cpID string) {
	t.Helper()
	saved := env.ExtraEnv
	env.ExtraEnv = append(append([]string(nil), saved...), "CLAUDE_CODE_SESSION_ID="+sessionID)
	defer func() { env.ExtraEnv = saved }()
	env.WriteFile(file, "committed by the agent")
	env.GitCommitWithHooksAsAgent("agent commit "+file, file)
	sha = env.GetHeadHash()
	return sha, env.GetCheckpointIDFromCommitMessage(sha)
}

// assertHomelessMarker checks cpID is a content-less marker of sessionID for
// sha with no home.
func assertHomelessMarker(t *testing.T, env *TestEnv, cpID, sha, sessionID string) {
	t.Helper()
	meta := readSessionMetadata(t, env, cpID)
	m := meta.CrossRepo
	if m == nil || m.CommitSHA != sha || m.SessionID != sessionID || m.HomeRepoID != "" || m.TurnID == "" {
		t.Fatalf("checkpoint %s is not a homeless marker of %s for %s: %+v", cpID, sessionID, sha, m)
	}
	if meta.TokenUsage != nil {
		t.Errorf("marker has token usage: %+v", meta.TokenUsage)
	}
	dir := strings.TrimSuffix(SessionMetadataPath(cpID), "metadata.json")
	if _, found := env.ReadFileFromBranch(paths.MetadataBranchName, dir+paths.TranscriptFileName); found {
		t.Errorf("marker %s stores a transcript", cpID)
	}
	raw, _ := env.ReadFileFromBranch(paths.MetadataBranchName, SessionMetadataPath(cpID))
	if strings.Contains(raw, "home_repo_id") {
		t.Errorf("marker metadata names a home: %s", raw)
	}
	if out := env.RunCLI("checkpoint", "explain", cpID); !strings.Contains(out, "session started outside a repository; this checkpoint stores no log (it is in its owner's personal store, and in this repository's copy of the session if one was made)") {
		t.Errorf("explain does not say the session has no stored log:\n%s", out)
	}
	if out := env.RunCLI("checkpoint", "explain", cpID, "--json"); !strings.Contains(out, `"cross_repo_note": "session started outside a repository; this checkpoint stores no log (it is in its owner's personal store, and in this repository's copy of the session if one was made)"`) {
		t.Errorf("explain --json has no cross_repo_note:\n%s", out)
	}
}

// Commits in A and B during one turn: two markers carrying the session and
// turn IDs, and no transcript in either repository.
func TestHomeless_CommitsInTwoReposLinkWithMarkers(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-sess-1"
	h.startTurn(t, sess)

	shaA, cpA := commitAsSession(t, h.a, sess, "a.txt")
	if cpA == "" {
		t.Fatalf("commit in A not linked:\n%s", h.a.GetCommitMessage(shaA))
	}
	shaB, cpB := commitAsSession(t, h.b, sess, "b.txt")
	if cpB == "" {
		t.Fatalf("commit in B not linked:\n%s", h.b.GetCommitMessage(shaB))
	}
	assertHomelessMarker(t, h.a, cpA, shaA, sess)
	assertHomelessMarker(t, h.b, cpB, shaB, sess)

	pointers, _ := filepath.Glob(filepath.Join(h.configDir, "session-owners-homeless", "*.json")) //nolint:errcheck // checked below
	if len(pointers) != 1 {
		t.Fatalf("homeless pointers = %v", pointers)
	}
	raw, err := os.ReadFile(pointers[0])
	if err != nil {
		t.Fatal(err)
	}
	// Claude's prompt hook sends no turn ID; the generated one reaches both
	// the pointer and the marker.
	var p struct {
		TurnID string `json:"turn_id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.TurnID == "" {
		t.Fatalf("pointer has no turn_id: %s", raw)
	}
	if got := readSessionMetadata(t, h.a, cpA).CrossRepo.TurnID; got != p.TurnID {
		t.Errorf("marker turn_id = %q, pointer turn_id = %q", got, p.TurnID)
	}
}

// After the turn ends, a commit from the same process tree (a watcher, a
// tmux pane, background work) is not linked.
func TestHomeless_CommitAfterTurnEndIsUnlinked(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-sess-2"
	transcript := h.startTurn(t, sess)
	h.hook(t, "stop", sess, transcript)
	if sha, cpID := commitAsSession(t, h.b, sess, "late.txt"); cpID != "" {
		t.Fatalf("commit after turn end linked (checkpoint %s):\n%s", cpID, h.b.GetCommitMessage(sha))
	}
}

// The agent moved into repository A, so its turn end fires there: the
// homeless pointer still records it, and a later commit is not linked.
func TestHomeless_TurnEndInsideARepoEndsTheTurn(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-sess-cd"
	transcript := h.startTurn(t, sess)
	r := NewHookRunner(h.a.RepoDir, h.claudeDir, t)
	r.ExtraEnv = h.extra
	input, err := json.Marshal(map[string]string{"session_id": sess, "transcript_path": transcript})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.runHookInRepoDir("stop", input); err != nil {
		t.Fatalf("stop in repository A: %v", err)
	}
	if sha, cpID := commitAsSession(t, h.b, sess, "late.txt"); cpID != "" {
		t.Fatalf("commit after a turn end fired in a repository linked (checkpoint %s):\n%s", cpID, h.b.GetCommitMessage(sha))
	}
}

// A turn end fired in a repository whose settings turn Entire off still ends
// the homeless session's turn (and records nothing there), so a later
// commit in a recorded repository does not link.
func TestHomeless_TurnEndInsideAnExcludedRepoEndsTheTurn(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-sess-cd-excluded"
	transcript := h.startTurn(t, sess)
	h.a.WriteFile(".entire/settings.local.json", `{"enabled": false}`)
	r := NewHookRunner(h.a.RepoDir, h.claudeDir, t)
	r.ExtraEnv = h.extra
	input, err := json.Marshal(map[string]string{"session_id": sess, "transcript_path": transcript})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.runHookInRepoDir("stop", input); err != nil {
		t.Fatalf("stop in excluded repository A: %v", err)
	}
	if sha, cpID := commitAsSession(t, h.b, sess, "late.txt"); cpID != "" {
		t.Fatalf("commit after a turn end fired in an excluded repository linked (checkpoint %s):\n%s", cpID, h.b.GetCommitMessage(sha))
	}
	if _, found := h.a.ReadFileFromBranch(paths.MetadataBranchName, "."); found {
		t.Error("checkpoint ref written in the excluded repository")
	}
	if entries, _ := os.ReadDir(filepath.Join(h.a.RepoDir, ".git", "entire-sessions")); len(entries) > 0 { //nolint:errcheck // empty on error
		t.Errorf("session state recorded in the excluded repository: %v", entries)
	}
	if entries, _ := os.ReadDir(filepath.Join(h.a.RepoDir, ".entire", "logs")); len(entries) > 0 { //nolint:errcheck // empty on error
		t.Errorf("hook logged in the excluded repository: %v", entries)
	}
}

// A hook in an excluded repository from an agent whose parser stages files
// there (Pi copies its transcript into .entire/tmp/pi) is not parsed at all:
// the repository gets no session content.
func TestHomeless_PiTurnEndInsideAnExcludedRepoStagesNothing(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	h.a.WriteFile(".entire/settings.local.json", `{"enabled": false}`)
	sessionFile := filepath.Join(t.TempDir(), "pi-session.jsonl")
	if err := os.WriteFile(sessionFile, []byte(`{"type":"session","id":"pi-excluded"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]string{"type": "agent_end", "session_id": "pi-excluded", "session_file": sessionFile})
	if err != nil {
		t.Fatal(err)
	}
	r := NewHookRunner(h.a.RepoDir, h.claudeDir, t)
	r.ExtraEnv = h.extra
	r.runAgentHookWithOutput("pi", "agent_end", input)
	if entries, _ := os.ReadDir(filepath.Join(h.a.RepoDir, ".entire", "tmp")); len(entries) > 0 { //nolint:errcheck // empty on error
		t.Errorf("session content staged in the excluded repository: %v", entries)
	}
}

// A repository whose settings turn Entire off gets nothing: no trailer, no
// marker.
func TestHomeless_ExcludedRepoWritesNothing(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-sess-3"
	h.startTurn(t, sess)
	h.b.WriteFile(".entire/settings.local.json", `{"enabled": false}`)
	if sha, cpID := commitAsSession(t, h.b, sess, "excluded.txt"); cpID != "" {
		t.Fatalf("commit in an excluded repository linked (checkpoint %s):\n%s", cpID, h.b.GetCommitMessage(sha))
	}
	if _, found := h.b.ReadFileFromBranch(paths.MetadataBranchName, "."); found {
		t.Error("checkpoint ref written in an excluded repository")
	}
}

// Two sessions running at once on different agent processes: each commit
// links only to the session whose agent made it.
func TestHomeless_ConcurrentSessionsLinkTheirOwn(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const mine, other = "homeless-mine", "homeless-other"
	h.startTurn(t, mine)
	// The other session's agent is alive but no ancestor of these commits.
	sleeper := exec.CommandContext(t.Context(), "sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }) //nolint:errcheck // best-effort reap
	live, ok := proclive.IdentityOf(sleeper.Process.Pid)
	if !ok {
		t.Skip("process identity is not available")
	}
	writeHomelessPointer(t, h.configDir, other, live)

	if _, cpID := commitAsSession(t, h.b, mine, "mine.txt"); cpID == "" {
		t.Fatal("the committing session's commit was not linked")
	}
	if sha, cpID := commitAsSession(t, h.b, other, "other.txt"); cpID != "" {
		t.Fatalf("commit linked to a session whose agent did not make it (checkpoint %s):\n%s", cpID, h.b.GetCommitMessage(sha))
	}
}

// The agent process that made the commit also owns a session homed in a
// repository: the caller-session variable names which one made it, and with
// no variable the commit is not guessed onto either.
func TestHomeless_SharedOwnerLinksTheNamedSession(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-sess-5"
	h.startTurn(t, sess)
	self, ok := proclive.IdentityOf(os.Getpid())
	if !ok {
		t.Skip("process identity is not available")
	}
	homed := filepath.Join(h.configDir, "session-owners")
	if err := os.MkdirAll(homed, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"session_id": "homed-on-same-owner", "owner": self, "worktree": h.a.RepoDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homed, "homed.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, cpID := commitAsSession(t, h.b, sess, "named.txt")
	if cpID == "" {
		t.Fatalf("commit naming its session not linked:\n%s", h.b.GetCommitMessage(sha))
	}
	assertHomelessMarker(t, h.b, cpID, sha, sess)
	h.b.WriteFile("unnamed.txt", "no caller-session variable")
	h.b.GitCommitWithHooksAsAgent("unnamed commit", "unnamed.txt")
	if sha := h.b.GetHeadHash(); h.b.GetCheckpointIDFromCommitMessage(sha) != "" {
		t.Fatalf("ambiguous commit linked:\n%s", h.b.GetCommitMessage(sha))
	}
}

// A marker that cannot be written keeps the commit's trailer.
func TestHomeless_MarkerWriteFailureKeepsTrailer(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-sess-4"
	h.startTurn(t, sess)
	// A checkpoint branch naming a missing object fails the write.
	ref := filepath.Join(h.b.RepoDir, ".git", "refs", "heads", filepath.FromSlash(paths.MetadataBranchName))
	if err := os.MkdirAll(filepath.Dir(ref), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ref, []byte(strings.Repeat("ab", 20)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sha, cpID := commitAsSession(t, h.b, sess, "fails.txt")
	if cpID == "" {
		t.Fatalf("trailer dropped after a failed marker write:\n%s", h.b.GetCommitMessage(sha))
	}
}

// writeHomelessPointer files an in-progress homeless pointer for sessionID
// owned by owner.
func writeHomelessPointer(t *testing.T, configDir, sessionID string, owner proclive.Identity) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"session_id": sessionID, "agent": "Claude Code", "owner": owner, "worktree": "",
		"turn_state": "in_progress", "turn_id": "t1",
		"updated_at": "2099-01-01T00:00:00Z", "turn_started_at": "2099-01-01T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "session-owners-homeless", sessionID+"-extra.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}
