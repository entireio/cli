package strategy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/paths"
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
		SessionID: "sess-1", Agent: agent.AgentTypeClaudeCode, TranscriptPath: transcript,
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

// A turn end writes the session's ref under the month it started, holding
// its redacted transcript.
func TestWriteSessionRefFor_WritesUnderStartMonth(t *testing.T) {
	req := sessionRefEnv(t, userLine+`{"type":"assistant","message":{"content":"key ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2"}}`+"\n")
	wrote, err := WriteSessionRefFor(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !wrote {
		t.Fatal("nothing written")
	}
	refs := storeRefs(t)
	want, err := cpkg.SessionRefName("sess-1", req.StartedAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := refs[want]; len(refs) != 1 || !ok {
		t.Fatalf("refs = %v, want only %s", refs, want)
	}
	if !strings.Contains(want.String(), "/202611/") {
		t.Fatalf("ref %s is not under the start month", want)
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
	release, err := flock.AcquireIn(root, sessionLockName(req.SessionID, "pending"))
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
	release, err := flock.AcquireIn(root, sessionLockName(req.SessionID, "pending"))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, release)
	wrote, err := WriteSessionRefFor(context.Background(), req)
	if err != nil || !wrote {
		t.Fatalf("ended run behind a waiter: wrote=%v err=%v", wrote, err)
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
