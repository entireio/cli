//go:build integration && (linux || darwin)

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"

	ulid "github.com/oklog/ulid/v2"
)

// Sessions started outside any repository (global enable): the agent's hooks
// fire in a plain directory and write the session's ref to the personal
// store, from session start on. A commit in a recorded repository made where
// the agent's caller-session variable names such a session gets a trailer and
// a marker checkpoint carrying the session ID, with no home and no
// transcript. No turn needs to be in progress, and no process ancestry is
// checked.

const homelessNote = "session started outside a repository; this checkpoint stores no log (it is in its owner's personal store, and in this repository's copy of the session if one was made)"

type homelessEnv struct {
	claudeDir, dataDir, startDir string
	extra                        []string
	a, b                         *TestEnv
}

func newHomelessEnv(t *testing.T) *homelessEnv {
	t.Helper()
	h := &homelessEnv{dataDir: t.TempDir()}
	h.extra, h.claudeDir = userTierEnv(t, `{"global_enable": true}`)
	h.extra = append(h.extra, "ENTIRE_DATA_DIR="+h.dataDir)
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
	// The hooks' detached children write under the data directory: wait for
	// them before it is removed.
	trackDetachedChildren(t, h.a)
	h.extra = h.a.ExtraEnv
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
	input, err := json.Marshal(map[string]string{"session_id": sessionID, "transcript_path": transcript, "prompt": "commit in b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.runHookInRepoDir(name, input); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func (h *homelessEnv) store() string {
	return filepath.Join(h.dataDir, "personal", "sessions.git")
}

// waitForRef waits for the detached child to write the session ref of the
// agent's session.
func (h *homelessEnv) waitForRef(t *testing.T, agentName, sessionID string) {
	t.Helper()
	dir, err := checkpoint.SessionRefDir(types.AgentName(agentName), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		out, _ := exec.CommandContext(t.Context(), "git", "--git-dir", h.store(), "for-each-ref", "--format=%(refname)", dir).Output() //nolint:errcheck // polled
		if strings.TrimSpace(string(out)) != "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no session ref for %s:%s in %s", agentName, sessionID, h.store())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// writeRef files a session ref for the agent's session directly, as its
// hooks would have.
func (h *homelessEnv) writeRef(t *testing.T, agentName, sessionID string) {
	t.Helper()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"--git-dir", h.store()}, args...)...)
		cmd.Env = append(testutil.GitIsolatedEnv(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	if _, err := os.Stat(h.store()); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(h.store()), 0o700); err != nil {
			t.Fatal(err)
		}
		git("init", "--bare", "--quiet")
	}
	commit := git("commit-tree", git("mktree"), "-m", "Session "+sessionID)
	ref, err := checkpoint.SessionRefName(types.AgentName(agentName), sessionID, ulid.Make().String())
	if err != nil {
		t.Fatal(err)
	}
	git("update-ref", ref.String(), commit)
}

// commitAs commits file in env with the given caller-session variables set,
// as an agent's shell would, and returns the commit and its checkpoint ID,
// "" when unlinked.
func commitAs(t *testing.T, env *TestEnv, file string, vars ...string) (sha, cpID string) {
	t.Helper()
	saved := env.ExtraEnv
	env.ExtraEnv = append(slices.Clone(saved), vars...)
	defer func() { env.ExtraEnv = saved }()
	env.WriteFile(file, "committed by the agent")
	env.GitCommitWithHooksAsAgent("agent commit "+file, file)
	sha = env.GetHeadHash()
	return sha, env.GetCheckpointIDFromCommitMessage(sha)
}

// exportedSession is one session of `checkpoint explain --json`.
type exportedSession struct {
	SessionID string `json:"session_id"`
	CrossRepo *struct {
		CommitSHA  string `json:"commit_sha"`
		HomeRepoID string `json:"home_repo_id"`
		SessionID  string `json:"session_id"`
	} `json:"cross_repo"`
	CrossRepoNote string `json:"cross_repo_note"`
}

// exportSessions returns the checkpoint's sessions as explain --json shows
// them.
func exportSessions(t *testing.T, env *TestEnv, cpID string) []exportedSession {
	t.Helper()
	out, err := env.RunCLIWithError("checkpoint", "explain", cpID, "--json")
	if err != nil {
		t.Fatalf("explain --json %s: %v\n%s", cpID, err, out)
	}
	var export struct {
		Sessions []exportedSession `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(out[max(strings.Index(out, "{"), 0):]), &export); err != nil {
		t.Fatalf("explain --json output is not JSON: %v\n%s", err, out)
	}
	return export.Sessions
}

// assertHomelessMarker checks s is a marker of sessionID for sha with no
// home, and that explain says where its log is.
func assertHomelessMarker(t *testing.T, s exportedSession, sha, sessionID string) {
	t.Helper()
	if s.SessionID != sessionID || s.CrossRepo == nil || s.CrossRepo.CommitSHA != sha || s.CrossRepo.SessionID != sessionID ||
		s.CrossRepo.HomeRepoID != "" || s.CrossRepoNote != homelessNote {
		t.Fatalf("session is not a homeless marker of %s for %s: %+v (cross_repo %+v)", sessionID, sha, s, s.CrossRepo)
	}
}

// A commit in the session's first turn links: the session start already
// wrote the ref, before the agent had a transcript. A commit after the turn
// ended links too: no turn rule.
func TestHomeless_FirstTurnCommitLinksWithoutAncestry(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	const sess = "homeless-first-turn"
	transcript := filepath.Join(h.startDir, sess+".jsonl") // not written yet
	h.hook(t, "session-start", sess, transcript)
	h.waitForRef(t, "claude-code", sess)

	sha, cpID := commitAs(t, h.b, "first.txt", "CLAUDE_CODE_SESSION_ID="+sess)
	if cpID == "" {
		t.Fatalf("first-turn commit not linked:\n%s", h.b.GetCommitMessage(sha))
	}
	sessions := exportSessions(t, h.b, cpID)
	if len(sessions) != 1 {
		t.Fatalf("checkpoint %s holds %d sessions, want the marker only: %+v", cpID, len(sessions), sessions)
	}
	assertHomelessMarker(t, sessions[0], sha, sess)
	if out := h.b.RunCLI("checkpoint", "explain", cpID); !strings.Contains(out, "Linked commit "+sha+"; session "+sess+": "+homelessNote) {
		t.Errorf("explain does not show the homeless marker line:\n%s", out)
	}
	if raw, found := h.b.ReadFileFromBranch(paths.MetadataBranchName, SessionMetadataPath(cpID)); found && strings.Contains(raw, "home_repo_id") {
		t.Errorf("marker metadata names a home: %s", raw)
	}

	line := `{"type":"user","uuid":"u1","message":{"role":"user","content":"commit in b"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	h.hook(t, "stop", sess, transcript)
	sha2, cpID2 := commitAs(t, h.b, "after-turn.txt", "CLAUDE_CODE_SESSION_ID="+sess)
	if cpID2 == "" || cpID2 == cpID {
		t.Fatalf("commit after the turn ended: checkpoint %q (first %q):\n%s", cpID2, cpID, h.b.GetCommitMessage(sha2))
	}
	assertHomelessMarker(t, exportSessions(t, h.b, cpID2)[0], sha2, sess)
}

// A variable naming a session the personal store does not hold (never
// recorded, or started in a folder the rules turn off) links nothing.
func TestHomeless_UnknownSessionIsUnlinked(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	h.writeRef(t, "claude-code", "some-other-session")
	if sha, cpID := commitAs(t, h.b, "unknown.txt", "CLAUDE_CODE_SESSION_ID=not-recorded"); cpID != "" {
		t.Fatalf("commit linked (checkpoint %s):\n%s", cpID, h.b.GetCommitMessage(sha))
	}
}

// Nested agents each name their session: one homed in A, one started outside
// any repository. Both get a marker under the one trailer.
func TestHomeless_HomedAndHomelessShareOneCheckpoint(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	homed := h.a.NewSession()
	if err := h.a.SimulateUserPromptSubmitWithPromptAndTranscriptPath(homed.ID, "work in b", homed.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit in A: %v", err)
	}
	h.writeRef(t, "codex", "codex-homeless")

	sha, cpID := commitAs(t, h.b, "both.txt", "CLAUDE_CODE_SESSION_ID="+homed.ID, "CODEX_SESSION_ID=codex-homeless")
	if cpID == "" {
		t.Fatalf("commit not linked:\n%s", h.b.GetCommitMessage(sha))
	}
	sessions := exportSessions(t, h.b, cpID)
	if len(sessions) != 2 {
		t.Fatalf("checkpoint %s holds %d sessions, want two markers: %+v", cpID, len(sessions), sessions)
	}
	byID := map[string]exportedSession{}
	for _, s := range sessions {
		byID[s.SessionID] = s
	}
	if m := byID[homed.ID].CrossRepo; m == nil || m.CommitSHA != sha || len(m.HomeRepoID) != 32 || byID[homed.ID].CrossRepoNote != "" {
		t.Errorf("homed session's marker: %+v", byID[homed.ID])
	}
	assertHomelessMarker(t, byID["codex-homeless"], sha, "codex-homeless")
	if summary := readSummaryAnyBackend(t, h.b, cpID); !slices.Equal(summary.WrittenByCommits, []string{sha}) {
		t.Errorf("written_by_commits = %v, want [%s]", summary.WrittenByCommits, sha)
	}
}

// A session of B's own and a homeless session both named in the environment:
// B's session is condensed the normal way and the homeless one gets a marker,
// under the one trailer.
func TestHomeless_LocalAndHomelessShareOneCheckpoint(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	own := h.b.NewSession()
	if err := h.b.SimulateUserPromptSubmitWithPromptAndTranscriptPath(own.ID, "write own.txt", own.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit in B: %v", err)
	}
	own.CreateTranscript("write own.txt", []FileChange{{Path: "own.txt", Content: "committed by the agent"}})
	h.writeRef(t, "codex", "codex-homeless")

	sha, cpID := commitAs(t, h.b, "own.txt", "CLAUDE_CODE_SESSION_ID="+own.ID, "CODEX_SESSION_ID=codex-homeless")
	if cpID == "" {
		t.Fatalf("commit not linked:\n%s", h.b.GetCommitMessage(sha))
	}
	sessions := exportSessions(t, h.b, cpID)
	if len(sessions) != 2 {
		t.Fatalf("checkpoint %s holds %d sessions, want B's own and a marker: %+v", cpID, len(sessions), sessions)
	}
	byID := map[string]exportedSession{}
	for _, s := range sessions {
		byID[s.SessionID] = s
	}
	if s, ok := byID[own.ID]; !ok || s.CrossRepo != nil {
		t.Errorf("B's own session: %+v (present %v), want a normal session", s, ok)
	}
	assertHomelessMarker(t, byID["codex-homeless"], sha, "codex-homeless")
	state, err := h.b.GetSessionState(own.ID)
	if err != nil || state == nil || !slices.ContainsFunc(state.CheckpointIDs, func(c id.CheckpointID) bool { return c.String() == cpID }) {
		t.Errorf("B's session does not list checkpoint %s: %+v, %v", cpID, state, err)
	}
}

// When B's own named session is idle with nothing new to condense, the
// normal path stamps no trailer; the homeless session named beside it still gets one,
// with its marker as the checkpoint's only session.
func TestHomeless_LocalSessionWithoutContentLeavesTheMarkerAlone(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	own := h.b.NewSession()
	if err := h.b.SimulateUserPromptSubmitWithPromptAndTranscriptPath(own.ID, "just look around", own.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit in B: %v", err)
	}
	own.CreateTranscript("just look around", nil)
	if err := h.b.SimulateStop(own.ID, own.TranscriptPath); err != nil { // idle, nothing pending
		t.Fatalf("stop in B: %v", err)
	}
	h.writeRef(t, "codex", "codex-homeless")

	sha, cpID := commitAs(t, h.b, "outside.txt", "CLAUDE_CODE_SESSION_ID="+own.ID, "CODEX_SESSION_ID=codex-homeless")
	if cpID == "" {
		t.Fatalf("commit not linked:\n%s", h.b.GetCommitMessage(sha))
	}
	sessions := exportSessions(t, h.b, cpID)
	if len(sessions) != 1 {
		t.Fatalf("checkpoint %s holds %d sessions, want the marker only: %+v", cpID, len(sessions), sessions)
	}
	assertHomelessMarker(t, sessions[0], sha, "codex-homeless")
	state, err := h.b.GetSessionState(own.ID)
	if err != nil || state == nil || len(state.CheckpointIDs) != 0 {
		t.Fatalf("B's idle session after the commit: %+v, %v; want it in no checkpoint", state, err)
	}
}

// commitAsSession commits file in env as the Claude Code agent of sessionID.
func commitAsSession(t *testing.T, env *TestEnv, sessionID, file string) (sha, cpID string) {
	t.Helper()
	return commitAs(t, env, file, "CLAUDE_CODE_SESSION_ID="+sessionID)
}

// retrackChildren records the detached children every later hook, commit or
// push starts in a fresh directory, waited for by a cleanup registered now:
// cleanups run in reverse, so a directory a test creates before calling it
// (a bare remote a push worker writes to) is removed only after those
// children exit.
func (h *homelessEnv) retrackChildren(t *testing.T) {
	t.Helper()
	tracked := &TestEnv{T: t}
	trackDetachedChildren(t, tracked)
	kv := tracked.ExtraEnv[len(tracked.ExtraEnv)-1]
	h.extra = append(slices.Clone(h.extra), kv)
	h.a.ExtraEnv = append(slices.Clone(h.a.ExtraEnv), kv)
	h.b.ExtraEnv = append(slices.Clone(h.b.ExtraEnv), kv)
}
