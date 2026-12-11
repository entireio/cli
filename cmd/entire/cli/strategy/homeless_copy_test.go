package strategy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"
)

// These tests set the user config directory, chdir, and reconfigure the
// process-wide redact package, so none of them call t.Parallel. Which rules
// the copy is redacted with is decided by the child process
// (HomelessCopyCommand) and covered by the integration tests.

const copyRepoSecret = "repoonly_123456"

// setupHomelessCopy makes a repository whose settings redact copyRepoSecret
// and a transcript holding it, and returns the source to copy.
func setupHomelessCopy(t *testing.T) *crossRepoSource {
	t.Helper()
	setupUserRedaction(t, `{"enabled": true, "redaction": {"custom_redactions": {"REPO": "repoonly_[0-9]{6}"}}}`, `{"global_enable": true}`)
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	line := `{"type":"user","uuid":"u1","message":{"role":"user","content":"` + copyRepoSecret + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return &crossRepoSource{SessionID: "homeless-s1", Agent: agent.AgentTypeClaudeCode, TranscriptPath: transcript, Owner: ownerA}
}

func writeCopy(t *testing.T, src *crossRepoSource, cp string) error {
	t.Helper()
	return WriteHomelessCopy(context.Background(), src.SessionID, src.Agent, src.TranscriptPath, id.MustCheckpointID(cp))
}

func copyFiles(t *testing.T, sessionID string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(os.Getenv(userdirs.EnvConfigDir), homelessCopiesDir, sessionID, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A redaction error writes no copy, not even partial output (fail closed).
func TestLocalCopy_FailClosedOnRedactionError(t *testing.T) {
	src := setupHomelessCopy(t)
	orig := redactSessionJSONLBytes
	redactSessionJSONLBytes = func(context.Context, []byte) (redact.RedactedBytes, error) {
		return redact.AlreadyRedacted([]byte(copyRepoSecret + "\n")), errors.New("forced redaction failure")
	}
	t.Cleanup(func() { redactSessionJSONLBytes = orig })
	if err := writeCopy(t, src, "aaaaaaaaaaaa"); err == nil {
		t.Fatal("want an error")
	}
	if files := copyFiles(t, src.SessionID); len(files) != 0 {
		t.Fatalf("copy written despite a redaction error: %v", files)
	}
}

// Copies are private: directories 0700, files 0600.
func TestLocalCopy_Permissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix permissions")
	}
	src := setupHomelessCopy(t)
	for _, cp := range []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb"} {
		if err := writeCopy(t, src, cp); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Join(os.Getenv(userdirs.EnvConfigDir), homelessCopiesDir)
	for _, dir := range []string{base, filepath.Join(base, src.SessionID)} {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v; want 0700", dir, info, err)
		}
	}
	files := append(copyFiles(t, src.SessionID), filepath.Join(base, src.SessionID, homelessCopyMetaName))
	if len(files) != 3 {
		t.Fatalf("files = %v; want two revisions and meta.json", files)
	}
	for _, f := range files {
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v; want 0600", f, info, err)
		}
	}
}

// The committing process never reconfigures redaction for the copy: while
// a copy is being written, this process's redaction keeps the repository's
// rules, and its configuration is unchanged afterwards.
func TestLocalCopy_ConcurrentRepoRedactionKeepsRepoRules(t *testing.T) {
	src := setupHomelessCopy(t)
	if err := EnsureRedactionConfigured(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := redact.ConfigFingerprint()
	started, release := make(chan struct{}), make(chan struct{})
	orig := spawnHomelessCopy
	spawnHomelessCopy = func(context.Context, *crossRepoSource, id.CheckpointID) error {
		close(started)
		<-release
		return nil
	}
	t.Cleanup(func() { spawnHomelessCopy = orig })

	var wg sync.WaitGroup
	wg.Go(func() { writeHomelessLocalCopy(context.Background(), src, id.MustCheckpointID("aaaaaaaaaaaa")) })
	<-started
	var redactWG sync.WaitGroup
	for range 8 {
		redactWG.Go(func() {
			if got := redact.String("x " + copyRepoSecret); strings.Contains(got, copyRepoSecret) {
				t.Errorf("repository rule not applied during a copy: %q", got)
			}
		})
	}
	redactWG.Wait()
	close(release)
	wg.Wait()
	if after := redact.ConfigFingerprint(); after != before {
		t.Fatal("writing a copy changed this process's redaction configuration")
	}
}

// `entire doctor` reports the copies' size and `entire clean --all` removes
// them.
func TestLocalCopy_UsageAndClean(t *testing.T) {
	src := setupHomelessCopy(t)
	if sessions, size, err := HomelessCopiesUsage(); err != nil || sessions != 0 || size != 0 {
		t.Fatalf("usage before any copy = %d, %d, %v", sessions, size, err)
	}
	if err := writeCopy(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	sessions, size, err := HomelessCopiesUsage()
	if err != nil || sessions != 1 || size == 0 {
		t.Fatalf("usage = %d, %d, %v", sessions, size, err)
	}
	paths.ClearWorktreeRootCache()
	items, err := ListAllItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, it := range items {
		found = found || (it.Type == CleanupTypeHomelessCopy && it.ID == src.SessionID)
	}
	if !found {
		t.Fatalf("clean does not list the copy: %+v", items)
	}
	result, err := DeleteAllCleanupItems(context.Background(), items)
	if err != nil || len(result.HomelessCopies) != 1 {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	if sessions, _, _ := HomelessCopiesUsage(); sessions != 0 { //nolint:errcheck // checked above
		t.Fatal("copy survived clean")
	}
}
