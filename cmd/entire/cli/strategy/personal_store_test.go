package strategy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6/plumbing"
)

// sessionRefEnv isolates the data and config directories and a Claude Code
// session directory outside any repository, and returns a request for a
// transcript there holding body.
func sessionRefEnv(t *testing.T, body string) SessionRefRequest {
	t.Helper()
	t.Setenv(userdirs.EnvDataDir, filepath.Join(t.TempDir(), "data"))
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	sessions := t.TempDir()
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", sessions)
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	transcript := filepath.Join(sessions, "sess-1.jsonl")
	if err := os.WriteFile(transcript, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return SessionRefRequest{
		SessionID: "sess-1", Agent: agent.AgentNameClaudeCode, TranscriptPath: transcript,
		StartDir: t.TempDir(), StartedAt: time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC),
	}
}

const userLine = `{"type":"user","uuid":"u1","message":{"role":"user","content":"hello"}}` + "\n"

func storeRefs(t *testing.T) map[plumbing.ReferenceName]plumbing.Hash {
	t.Helper()
	dir, err := userdirs.DataDirChecked()
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(dir, personalStoreDir, personalStoreRepo)
	if _, err := os.Stat(store); err != nil {
		return nil
	}
	refs, err := gitrepo.ListRefs(context.Background(), store, cpkg.SessionRefPrefix)
	if err != nil {
		t.Fatal(err)
	}
	return refs
}

// A turn end writes the session's ref, named by its agent, session ID and a
// new logID, holding its redacted transcript.
func TestWriteSessionRefFor_WritesSessionRef(t *testing.T) {
	req := sessionRefEnv(t, userLine+`{"type":"assistant","message":{"content":"key ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2"}}`+"\n")
	wrote, err := WriteSessionRefFor(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !wrote {
		t.Fatal("nothing written")
	}
	refs := storeRefs(t)
	if len(refs) != 1 {
		t.Fatalf("refs = %v, want one", refs)
	}
	var want plumbing.ReferenceName
	for name := range refs {
		want = name
	}
	logID := want.String()[strings.LastIndexByte(want.String(), '/')+1:]
	if name, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, "sess-1", logID); err != nil || name != want {
		t.Fatalf("ref %s is not the session's (%s, %v)", want, name, err)
	}
	if meta := readStoreFile(t, want, "metadata.json"); !strings.Contains(meta, `"log_id": "`+logID+`"`) ||
		!strings.Contains(meta, `"started_at": "2026-11-30T23:00:00Z"`) {
		t.Fatalf("metadata.json = %s", meta)
	}
	stored := readStoreFile(t, want, "transcript/000000.jsonl")
	if strings.Contains(stored, "ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2") || !strings.Contains(stored, "REDACTED") {
		t.Fatalf("transcript not redacted: %s", stored)
	}
	if prompt := readStoreFile(t, want, "prompt.txt"); prompt != "hello" {
		t.Fatalf("prompt.txt = %q, want hello", prompt)
	}

	// The same transcript again commits nothing.
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || wrote {
		t.Fatalf("unchanged rewrite: wrote=%v err=%v", wrote, err)
	}
}

// The session's token usage includes its subagents', whose transcripts are
// beside the session's own, whether or not the hook named that one.
func TestWriteSessionRefFor_CountsSubagentTokens(t *testing.T) {
	const body = userLine +
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Agent","input":{"prompt":"look"}}],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n" +
		`{"type":"user","uuid":"u2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"agentId: abc123"}]}}` + "\n"
	for name, named := range map[string]bool{"transcript named": true, "transcript found": false} {
		t.Run(name, func(t *testing.T) {
			req := sessionRefEnv(t, body)
			subagents := paths.SubagentsDir(filepath.Dir(req.TranscriptPath), req.SessionID)
			if err := os.MkdirAll(subagents, 0o700); err != nil {
				t.Fatal(err)
			}
			const child = `{"type":"assistant","isSidechain":true,"agentId":"abc123","message":{"id":"m2","role":"assistant","content":[],"usage":{"input_tokens":3,"output_tokens":4}}}` + "\n"
			if err := os.WriteFile(filepath.Join(subagents, paths.AgentTranscriptFileName("abc123")), []byte(child), 0o600); err != nil {
				t.Fatal(err)
			}
			if !named {
				req.TranscriptPath = ""
			}
			if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
				t.Fatalf("wrote=%v err=%v", wrote, err)
			}
			refs := storeRefs(t)
			if len(refs) != 1 {
				t.Fatalf("refs = %v, want one", refs)
			}
			for ref := range refs {
				var meta cpkg.SessionRefMetadata
				if err := json.Unmarshal([]byte(readStoreFile(t, ref, "metadata.json")), &meta); err != nil {
					t.Fatal(err)
				}
				u := meta.TokenUsage
				if u == nil || u.InputTokens != 10 || u.OutputTokens != 20 {
					t.Fatalf("token usage = %+v, want the session's own 10 in, 20 out", u)
				}
				if u.SubagentTokens == nil || u.SubagentTokens.InputTokens != 3 || u.SubagentTokens.OutputTokens != 4 {
					t.Fatalf("subagent tokens = %+v, want 3 in, 4 out", u.SubagentTokens)
				}
			}
		})
	}
}

// A symlinked session directory is not followed to its subagents: only the
// session's own tokens are counted.
func TestWriteSessionRefFor_SkipsSymlinkedSubagents(t *testing.T) {
	req := sessionRefEnv(t, userLine+
		`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[],"usage":{"input_tokens":10,"output_tokens":20}}}`+"\n"+
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"agentId: abc123"}]}}`+"\n")
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "subagents"), 0o700); err != nil {
		t.Fatal(err)
	}
	const child = `{"type":"assistant","message":{"id":"m2","role":"assistant","content":[],"usage":{"input_tokens":3,"output_tokens":4}}}` + "\n"
	if err := os.WriteFile(filepath.Join(outside, "subagents", paths.AgentTranscriptFileName("abc123")), []byte(child), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(filepath.Dir(req.TranscriptPath), req.SessionID)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("wrote=%v err=%v", wrote, err)
	}
	refs := storeRefs(t)
	if len(refs) != 1 {
		t.Fatalf("refs = %v, want one", refs)
	}
	for ref := range refs {
		meta := readStoreFile(t, ref, "metadata.json")
		if !strings.Contains(meta, `"input_tokens": 10`) || strings.Contains(meta, "subagent_tokens") {
			t.Fatalf("metadata.json = %s, want the session's own tokens only", meta)
		}
	}
}

func readStoreFile(t *testing.T, ref plumbing.ReferenceName, name string) string {
	t.Helper()
	dir, err := userdirs.DataDirChecked()
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(dir, personalStoreDir, personalStoreRepo)
	out, err := exec.CommandContext(context.Background(), "git", "-C", store, "show", ref.String()+":"+name).Output()
	if err != nil {
		t.Fatalf("git show %s:%s: %v", ref, name, err)
	}
	return string(out)
}

// A failing redactor writes nothing, not even the store's ref.
func TestWriteSessionRefFor_RedactionFailureWritesNothing(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	orig := redactSessionJSONLBytes
	t.Cleanup(func() { redactSessionJSONLBytes = orig })
	redactSessionJSONLBytes = func(context.Context, []byte) (redact.RedactedBytes, error) {
		return redact.RedactedBytes{}, errors.New("scanner failed")
	}
	if _, err := WriteSessionRefFor(context.Background(), req); err == nil || !strings.Contains(err.Error(), "scanner failed") {
		t.Fatalf("err = %v, want the redactor's failure", err)
	}
	if refs := storeRefs(t); len(refs) != 0 {
		t.Fatalf("refs written: %v", refs)
	}
}

// Rules that did not load (a user_redaction rule that failed) write nothing.
func TestWriteSessionRefFor_UnloadedRulesWriteNothing(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	resetRedactionConfiguredForTest()
	t.Cleanup(resetRedactionConfiguredForTest)
	if err := EnsureRedactionConfigured(context.Background()); err != nil {
		t.Fatal(err)
	}
	errRedactionRulesUnloaded = errors.New("a rule failed to compile")
	if _, err := WriteSessionRefFor(context.Background(), req); err == nil || !strings.Contains(err.Error(), "failed to compile") {
		t.Fatalf("err = %v, want the unloaded rule", err)
	}
	if refs := storeRefs(t); len(refs) != 0 {
		t.Fatalf("refs written: %v", refs)
	}
}

// A hook that names no transcript (Pi's turn end outside a repository,
// Copilot's session end) has the session's own file in the agent's store
// read; a symlinked one is still refused.
func TestWriteSessionRefFor_ResolvesMissingTranscriptPath(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	transcript := req.TranscriptPath
	req.TranscriptPath = ""
	wrote, err := WriteSessionRefFor(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !wrote || len(storeRefs(t)) != 1 {
		t.Fatalf("wrote = %v, refs = %v, want the session's ref", wrote, storeRefs(t))
	}

	target := filepath.Join(t.TempDir(), "secret.jsonl")
	if err := os.WriteFile(target, []byte(userLine+userLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, transcript); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	if _, err := WriteSessionRefFor(context.Background(), req); err == nil {
		t.Fatal("a symlinked transcript was read")
	}
}

// An agent that flushes its transcript after the hook (Cursor) has its
// preparer run before the read, so a write that starts first still reads
// it.
func TestWriteSessionRefFor_PreparesTranscriptBeforeReading(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	sessions := t.TempDir()
	t.Setenv("ENTIRE_TEST_CURSOR_PROJECT_DIR", sessions)
	req.Agent = agent.AgentNameCursor
	req.TranscriptPath = filepath.Join(sessions, req.SessionID+".jsonl")
	flushed := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		flushed <- os.WriteFile(req.TranscriptPath, []byte(userLine), 0o600)
	}()
	wrote, err := WriteSessionRefFor(context.Background(), req)
	if ferr := <-flushed; ferr != nil {
		t.Fatal(ferr)
	}
	if err != nil || !wrote {
		t.Fatalf("wrote = %v, err = %v, want the flushed transcript written", wrote, err)
	}
}

// The store is created with the files ref backend whatever the user's
// init.defaultRefFormat says: a bare repository opens through go-git, which
// cannot read a reftable one.
func TestWriteSessionRefFor_StoreIgnoresReftableDefault(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[init]\n\tdefaultRefFormat = reftable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	probe := filepath.Join(t.TempDir(), "probe.git")
	if out, err := exec.CommandContext(context.Background(), "git", "init", "--bare", "-q", probe).CombinedOutput(); err != nil {
		t.Skipf("git cannot create a reftable repository: %v: %s", err, out)
	}
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("wrote = %v, err = %v, want the session written", wrote, err)
	}
}

// Without a hook path, the session's file is the agent's first candidate
// that is a regular file: Pi's latest dated copy, past a symlinked newer one,
// and Copilot's nested events file.
func TestSessionTranscriptName_PicksAgentCandidate(t *testing.T) {
	write := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(userLine), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("pi", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("ENTIRE_TEST_PI_SESSION_DIR", dir)
		write(t, filepath.Join(dir, "2026-12-01T10-00-00_p1.jsonl"))
		write(t, filepath.Join(dir, "2026-12-02T10-00-00_p1.jsonl"))
		write(t, filepath.Join(dir, "2026-12-02T10-00-00_p2.jsonl"))
		elsewhere := filepath.Join(t.TempDir(), "secret.jsonl")
		write(t, elsewhere)
		if err := os.Symlink(elsewhere, filepath.Join(dir, "2026-12-03T10-00-00_p1.jsonl")); err != nil {
			t.Skipf("no symlinks: %v", err)
		}
		assertTranscriptName(t, agent.AgentNamePi, "p1", "2026-12-02T10-00-00_p1.jsonl")
	})
	t.Run("copilot", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("ENTIRE_TEST_COPILOT_SESSION_DIR", dir)
		write(t, filepath.Join(dir, "c1", "events.jsonl"))
		assertTranscriptName(t, agent.AgentNameCopilotCLI, "c1", filepath.Join("c1", "events.jsonl"))
	})
}

func assertTranscriptName(t *testing.T, name types.AgentName, sessionID, want string) {
	t.Helper()
	ag, err := agent.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	store, err := agent.OpenSessionStore(ag, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := sessionTranscriptName(store, SessionRefRequest{SessionID: sessionID, Agent: name})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.FromSlash(got) != want {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
}

// An agent that extracts prompts only from a transcript file (Pi, Codex,
// Copilot, Cursor) still gets its prompts and turn count stored.
func TestWriteSessionRefFor_StoresPromptsOfPathOnlyExtractor(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	sessions := t.TempDir()
	t.Setenv("ENTIRE_TEST_PI_SESSION_DIR", sessions)
	req.Agent, req.SessionID = agent.AgentNamePi, "p1"
	req.TranscriptPath = filepath.Join(sessions, "2026-12-01T10-00-00_p1.jsonl")
	lines := `{"type":"session","version":3,"id":"p1","cwd":"/start"}` + "\n" +
		`{"type":"message","id":"m1","parentId":"m0","message":{"role":"user","content":[{"type":"text","text":"add feature.txt"}],"timestamp":1}}` + "\n" +
		`{"type":"message","id":"m2","parentId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"added"}],"timestamp":2}}` + "\n"
	if err := os.WriteFile(req.TranscriptPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("wrote = %v, err = %v", wrote, err)
	}
	for ref := range storeRefs(t) {
		if prompt := readStoreFile(t, ref, "prompt.txt"); prompt != "add feature.txt" {
			t.Fatalf("prompt.txt = %q, want the session's prompt", prompt)
		}
		if meta := readStoreFile(t, ref, "metadata.json"); !strings.Contains(meta, `"turns": 1`) {
			t.Fatalf("metadata.json = %s, want one turn", meta)
		}
	}
}

// GIT_DEFAULT_REF_FORMAT, which git applies ahead of init.defaultRefFormat,
// does not make a reftable store either.
func TestWriteSessionRefFor_StoreIgnoresReftableEnv(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "reftable")
	probe := filepath.Join(t.TempDir(), "probe.git")
	if out, err := exec.CommandContext(context.Background(), "git", "init", "--bare", "-q", probe).CombinedOutput(); err != nil {
		t.Skipf("git cannot create a reftable repository: %v: %s", err, out)
	}
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("wrote = %v, err = %v, want the session written", wrote, err)
	}
}

// A transcript outside the agent's session directory is not read.
func TestWriteSessionRefFor_RefusesTranscriptOutsideSessionStore(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	outside := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	if err := os.WriteFile(outside, []byte(userLine), 0o600); err != nil {
		t.Fatal(err)
	}
	req.TranscriptPath = outside
	if _, err := WriteSessionRefFor(context.Background(), req); !errors.Is(err, agent.ErrOutsideSessionStore) {
		t.Fatalf("err = %v, want ErrOutsideSessionStore", err)
	}
}

// A symlinked transcript is not followed.
func TestWriteSessionRefFor_RefusesSymlinkedTranscript(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	target := filepath.Join(t.TempDir(), "secret.jsonl")
	if err := os.WriteFile(target, []byte(userLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(req.TranscriptPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, req.TranscriptPath); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	if _, err := WriteSessionRefFor(context.Background(), req); err == nil || !strings.Contains(err.Error(), "read the transcript") {
		t.Fatalf("err = %v, want a refused transcript read", err)
	}
}

// A run that finds another one already waiting leaves the write to it: the
// waiter reads the transcript after the current run finishes, so the latest
// turn wins.
func TestWriteSessionRefFor_WaiterAlreadyQueuedSkips(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	root, err := openPersonalLocks()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	release, err := flock.AcquireIn(root, sessionLockName(sessionKey(t, req), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	wrote, err := WriteSessionRefFor(context.Background(), req)
	release()
	if err != nil || wrote {
		t.Fatalf("with a waiter queued: wrote=%v err=%v", wrote, err)
	}
	if refs := storeRefs(t); len(refs) != 0 {
		t.Fatalf("refs written: %v", refs)
	}
}

// Locks are per session key, not per session ID: another agent's session
// with the same ID (whose locks a bare-ID name would share) waiting does not
// hold this one back.
func TestWriteSessionRefFor_LocksPerSessionKey(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	root, err := openPersonalLocks()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{req.SessionID, "codex:" + req.SessionID} {
		release, err := flock.AcquireIn(root, sessionLockName(name, "pending"))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("another session's waiter blocked this one: wrote=%v err=%v", wrote, err)
	}
}

func sessionKey(t *testing.T, req SessionRefRequest) string {
	t.Helper()
	key, err := cpkg.SessionRefKey(req.Agent, req.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// An ended run queues behind a waiting one rather than leaving the write to
// it: the waiter may predate the session end and would leave it open.
func TestWriteSessionRefFor_EndedRunQueuesBehindWaiter(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	req.Ended = true
	root, err := openPersonalLocks()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	release, err := flock.AcquireIn(root, sessionLockName(sessionKey(t, req), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, release)
	wrote, err := WriteSessionRefFor(context.Background(), req)
	if err != nil || !wrote {
		t.Fatalf("ended run behind a waiter: wrote=%v err=%v", wrote, err)
	}
}

// An ended run outwaits a write that holds the run lock past
// sessionRefLockTimeout (a whole-transcript redaction can): giving up would
// leave the session open, missing its last turn. Only its context bounds it.
func TestWriteSessionRefFor_EndedRunOutwaitsSlowWrite(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	req.Ended = true
	prev := sessionRefLockTimeout
	sessionRefLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { sessionRefLockTimeout = prev })
	root, err := openPersonalLocks()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	release, err := flock.AcquireIn(root, sessionLockName(sessionKey(t, req), "run"))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wrote, err := WriteSessionRefFor(ctx, req)
	if err != nil || !wrote {
		t.Fatalf("ended run behind a slow write: wrote=%v err=%v", wrote, err)
	}
}

// A turn-end run still gives up after sessionRefLockTimeout: a later turn
// end or the session end writes the session again.
func TestWriteSessionRefFor_TurnEndRunGivesUpOnSlowWrite(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	prev := sessionRefLockTimeout
	sessionRefLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { sessionRefLockTimeout = prev })
	root, err := openPersonalLocks()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	release, err := flock.AcquireIn(root, sessionLockName(sessionKey(t, req), "run"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if wrote, err := WriteSessionRefFor(context.Background(), req); err == nil || wrote {
		t.Fatalf("turn-end run behind a slow write: wrote=%v err=%v", wrote, err)
	}
}

// Children take the run lock in any order, so a run's Ended (the pointer's
// flag when its hook ran) can be stale: the pointer's flag at write time
// wins. A turn end's child that runs after the session end's keeps the
// session ended, a session end's child that runs after a resume leaves it
// open, and a pointer collected since (only an ended session's or a dead
// owner's is) counts as ended.
func TestWriteSessionRefFor_EndedFromPointerAtWriteTime(t *testing.T) {
	owner := proclive.Identity{PID: 4242, Start: "s", Host: "h"}
	tests := []struct {
		name       string
		pointer    *bool // nil: no pointer
		reqEnded   bool
		wantEnded  bool
		otherOwner bool
	}{
		{name: "turn end after session end", pointer: new(true), reqEnded: false, wantEnded: true},
		{name: "session end after resume", pointer: new(false), reqEnded: true, wantEnded: false},
		{name: "pointer collected", pointer: nil, reqEnded: false, wantEnded: true},
		{name: "another owner's pointer", pointer: new(true), reqEnded: false, wantEnded: true, otherOwner: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := sessionRefEnv(t, userLine)
			req.Owner, req.Ended = owner, tt.reqEnded
			if tt.pointer != nil {
				p := crossRepoPointer{SessionID: req.SessionID, AgentType: agent.AgentTypeClaudeCode, Owner: owner, StartedAt: req.StartedAt, Ended: *tt.pointer}
				if tt.otherOwner {
					p.Owner.PID++
				}
				root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				if err := writeCrossRepoPointerIn(root, p); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := WriteSessionRefFor(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			refs := storeRefs(t)
			if len(refs) != 1 {
				t.Fatalf("refs = %v, want one", refs)
			}
			for ref := range refs {
				meta := readStoreFile(t, ref, "metadata.json")
				if got := strings.Contains(meta, `"ended": true`); got != tt.wantEnded {
					t.Fatalf("ended = %v, want %v: %s", got, tt.wantEnded, meta)
				}
			}
		})
	}
}

// A session that already has a ref keeps it, whatever start time a later
// write carries (a resume whose pointer was collected).
func TestWriteSessionRefFor_ReusesExistingRef(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	if _, err := WriteSessionRefFor(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(req.TranscriptPath, []byte(userLine+userLine), 0o600); err != nil {
		t.Fatal(err)
	}
	req.StartedAt = req.StartedAt.AddDate(0, 1, 0)
	if _, err := WriteSessionRefFor(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if refs := storeRefs(t); len(refs) != 1 {
		t.Fatalf("refs = %v, want one", refs)
	}
}

// Refs under the session prefix without the session ref layout (the
// month-named refs of unreleased builds) are not sessions.
func TestPersonalStoreUsage_CountsOnlySessionRefs(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	if _, err := WriteSessionRefFor(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	path, _, size, err := PersonalStoreUsage(context.Background())
	if err != nil || size == 0 {
		t.Fatalf("usage: size=%d err=%v", size, err)
	}
	for name := range storeRefs(t) {
		old := cpkg.SessionRefPrefix + "202611/" + strings.Repeat("a", 64)
		if out, err := exec.CommandContext(context.Background(), "git", "-C", path, "update-ref", old, name.String()).CombinedOutput(); err != nil {
			t.Fatalf("update-ref: %v %s", err, out)
		}
	}
	if _, sessions, _, err := PersonalStoreUsage(context.Background()); err != nil || sessions != 1 {
		t.Fatalf("usage: sessions=%d err=%v, want 1", sessions, err)
	}
}

// Reset removes the store; the next write creates it again.
func TestResetPersonalStore(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	if path, err := ResetPersonalStore(context.Background()); err != nil || path != "" {
		t.Fatalf("reset with no store: path=%q err=%v", path, err)
	}
	if _, err := WriteSessionRefFor(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	path, sessions, _, err := PersonalStoreUsage(context.Background())
	if err != nil || sessions != 1 {
		t.Fatalf("usage: sessions=%d err=%v", sessions, err)
	}
	removed, err := ResetPersonalStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if removed != filepath.Dir(path) {
		t.Fatalf("removed %q, want %q", removed, filepath.Dir(path))
	}
	if _, err := os.Stat(removed); !os.IsNotExist(err) {
		t.Fatalf("store still there: %v", err)
	}
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("write after reset: wrote=%v err=%v", wrote, err)
	}
}

// Inside a repository (the data directory under a dotfiles repo at ~), or
// with a repository selector set, nothing is written.
func TestWriteSessionRefFor_RefusesInsideRepository(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	data, err := userdirs.DataDirChecked()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(context.Background(), "git", "init", "--quiet", data).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if _, err := WriteSessionRefFor(context.Background(), req); !errors.Is(err, ErrPersonalStoreInRepo) {
		t.Fatalf("err = %v, want ErrPersonalStoreInRepo", err)
	}
	t.Setenv(userdirs.EnvDataDir, filepath.Join(t.TempDir(), "data"))
	t.Setenv("GIT_DIR", t.TempDir())
	if _, err := WriteSessionRefFor(context.Background(), req); err == nil {
		t.Fatal("wrote with GIT_DIR set")
	}
}
