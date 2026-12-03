//go:build integration && (linux || darwin)

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/proclive"
)

// A session started outside any repository (a folder of repositories) links
// the commits its agent makes in recorded repositories: each gets a normal
// checkpoint holding the session's transcript, since no repository is the
// session's home. The folder itself is never written.

const homelessSecret = "ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2"

type homeless struct {
	folder     string
	extra      []string
	configDir  string
	transcript string
	sessionID  string
	runner     *HookRunner
}

func newHomeless(t *testing.T) *homeless {
	t.Helper()
	if _, ok := proclive.IdentityOf(os.Getpid()); !ok {
		t.Skip("process ancestry is not supported on this platform")
	}
	extra, claudeDir := userTierEnv(t, `{"global_enable": true}`)
	h := &homeless{extra: extra, sessionID: "homeless-session-1"}
	for _, kv := range extra {
		if v, ok := strings.CutPrefix(kv, "ENTIRE_CONFIG_DIR="); ok {
			h.configDir = v
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.folder = filepath.Join(root, "work")
	if err := os.MkdirAll(h.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	// Claude Code keeps the transcript in its own session store.
	h.transcript = filepath.Join(claudeDir, "projects", "-work", h.sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(h.transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := `{"uuid":"u1","type":"user","message":{"role":"user","content":"use token ` + homelessSecret + ` in b and c"},"timestamp":"2026-01-01T00:00:00Z"}` + "\n" +
		`{"uuid":"a1","type":"assistant","message":{"content":[{"type":"text","text":"Done."}]},"timestamp":"2026-01-01T00:00:01Z"}` + "\n"
	if err := os.WriteFile(h.transcript, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	h.runner = NewHookRunner(h.folder, "", t)
	h.runner.ExtraEnv = extra
	if err := h.runner.SimulateUserPromptSubmitWithPromptAndTranscriptPath(h.sessionID, "work in b and c", h.transcript); err != nil {
		t.Fatalf("user-prompt-submit outside a repository: %v", err)
	}
	return h
}

// repo creates a recorded repository in the folder; agentEnv is the caller
// session the agent publishes to the commands it runs.
func (h *homeless) repo(t *testing.T, name string, agentEnv bool) *TestEnv {
	t.Helper()
	extra := h.extra
	if agentEnv {
		extra = append(append([]string{}, extra...), "CLAUDE_CODE_SESSION_ID="+h.sessionID)
	}
	return crossRepoEnv(t, filepath.Join(h.folder, name), extra)
}

func (h *homeless) pointer(t *testing.T) map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(h.configDir, "session-owners", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("want one session pointer, got %v (%v)", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func agentCommit(t *testing.T, env *TestEnv, file string) (sha, cpID string) {
	t.Helper()
	env.WriteFile(file, "committed by the agent")
	env.GitCommitWithHooksAsAgent("agent commit "+file, file)
	sha = env.GetHeadHash()
	return sha, env.GetCheckpointIDFromCommitMessage(sha)
}

func TestHomelessSession_CheckpointsInEachRecordedRepo(t *testing.T) {
	t.Parallel()
	h := newHomeless(t)
	if p := h.pointer(t); p["worktree"] != "" || p["transcript"] != h.transcript || p["session_id"] != h.sessionID {
		t.Fatalf("pointer = %+v", p)
	}
	b, c := h.repo(t, "b", true), h.repo(t, "c", true)
	for _, env := range []*TestEnv{b, c} {
		file := "from-" + filepath.Base(env.RepoDir) + ".txt"
		sha, cpID := agentCommit(t, env, file)
		if cpID == "" {
			t.Fatalf("agent commit in %s not linked:\n%s", env.RepoDir, env.GetCommitMessage(sha))
		}
		meta := readSessionMetadata(t, env, cpID)
		m := meta.CrossRepo
		if m == nil || m.CommitSHA != sha || m.SessionID != h.sessionID || m.HomeRepo != "" || m.Repo != filepath.Base(env.RepoDir) {
			t.Fatalf("checkpoint %s cross-repo = %+v", cpID, m)
		}
		if meta.SessionID != h.sessionID || meta.TokenUsage != nil || len(meta.FilesTouched) != 1 || meta.FilesTouched[0] != file {
			t.Errorf("metadata: session %q, tokens %+v, files %v", meta.SessionID, meta.TokenUsage, meta.FilesTouched)
		}
		transcript, found := env.ReadFileFromBranch("entire/checkpoints/v1", SessionFilePath(cpID, "full.jsonl"))
		if !found || !strings.Contains(transcript, "work in b and c") && !strings.Contains(transcript, "use token") {
			t.Fatalf("checkpoint %s holds no transcript (found %v):\n%s", cpID, found, transcript)
		}
		if strings.Contains(transcript, homelessSecret) {
			t.Errorf("checkpoint %s stored the transcript unredacted", cpID)
		}
	}
	// A second commit stores the transcript again but no token usage.
	_, cpID := agentCommit(t, b, "again.txt")
	if cpID == "" || readSessionMetadata(t, b, cpID).TokenUsage != nil {
		t.Errorf("second commit: checkpoint %q", cpID)
	}
	if entries, err := os.ReadDir(h.folder); err != nil || len(entries) != 2 {
		t.Errorf("the folder holds more than the repositories: %v %v", entries, err)
	}
}

// An agent that publishes its session ID must name this session: one agent
// or IDE process may run several sessions.
func TestHomelessSession_NeedsTheCallerSession(t *testing.T) {
	t.Parallel()
	h := newHomeless(t)
	b := h.repo(t, "b", false)
	if sha, cpID := agentCommit(t, b, "unnamed.txt"); cpID != "" {
		t.Fatalf("commit linked without the caller session:\n%s", b.GetCommitMessage(sha))
	}
}

func TestHomelessSession_EndedSessionLinksNothing(t *testing.T) {
	t.Parallel()
	h := newHomeless(t)
	if err := h.runner.SimulateSessionEnd(h.sessionID); err != nil {
		t.Fatalf("session-end outside a repository: %v", err)
	}
	if p := h.pointer(t); p["ended"] != true {
		t.Fatalf("pointer not ended: %+v", p)
	}
	b := h.repo(t, "b", true)
	if sha, cpID := agentCommit(t, b, "late.txt"); cpID != "" {
		t.Fatalf("an ended session linked a commit:\n%s", b.GetCommitMessage(sha))
	}
}

func TestHomelessSession_RepositoryNotRecordedIsUntouched(t *testing.T) {
	t.Parallel()
	h := newHomeless(t)
	b := h.repo(t, "b", true)
	b.WriteFile(".entire/settings.local.json", `{"enabled": false}`)
	if sha, cpID := agentCommit(t, b, "skip.txt"); cpID != "" {
		t.Fatalf("a repository turned off was linked:\n%s", b.GetCommitMessage(sha))
	}
}

// A transcript outside the agent's session store is never recorded, so no
// repository's checkpoint can be made to read an arbitrary file.
func TestHomelessSession_TranscriptOutsideTheStoreIsDropped(t *testing.T) {
	t.Parallel()
	h := newHomeless(t)
	outside := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	if err := os.WriteFile(outside, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.SimulateUserPromptSubmitWithPromptAndTranscriptPath("homeless-session-2", "x", outside); err != nil {
		t.Fatal(err)
	}
	if p := h.pointer(t); p["transcript"] != nil && p["transcript"] != "" {
		t.Fatalf("pointer kept a transcript outside the store: %+v", p)
	}
}

func TestHomelessSession_GlobalEnableOffRecordsNothing(t *testing.T) {
	t.Parallel()
	extra, _ := userTierEnv(t, `{"global_enable": false}`)
	var configDir string
	for _, kv := range extra {
		if v, ok := strings.CutPrefix(kv, "ENTIRE_CONFIG_DIR="); ok {
			configDir = v
		}
	}
	runner := NewHookRunner(t.TempDir(), "", t)
	runner.ExtraEnv = extra
	if err := runner.SimulateUserPromptSubmitWithPromptAndTranscriptPath("s", "x", ""); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(configDir, "session-owners", "*")); len(files) != 0 { //nolint:errcheck // a bad pattern cannot happen
		t.Fatalf("global enable off recorded %v", files)
	}
}
