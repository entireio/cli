package strategy

import (
	"context"
	"encoding/json"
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
	"github.com/entireio/cli/cmd/entire/cli/testutil"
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
	if len(files) != 2 {
		t.Fatalf("files = %v; want one copy and meta.json", files)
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

func appendLine(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(`{"type":"user","uuid":"u2","message":{"role":"user","content":"` + content + `"}}` + "\n"); err != nil {
		t.Fatal(err)
	}
}

func readCopyMeta(t *testing.T, sessionID string) (homelessCopyMeta, []byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), homelessCopiesDir, sessionID, homelessCopyMetaName))
	if err != nil {
		t.Fatal(err)
	}
	var meta homelessCopyMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	return meta, data
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Two markers keep one copy: the second appends only the lines added since
// the first, redacted.
func TestLocalCopy_IncrementalAppend(t *testing.T) {
	src := setupHomelessCopy(t)
	if err := EnsureRedactionConfigured(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := writeCopy(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	first := readFile(t, copyFiles(t, src.SessionID)[0])
	appendLine(t, src.TranscriptPath, "second "+copyRepoSecret)
	if err := writeCopy(t, src, "bbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	files := copyFiles(t, src.SessionID)
	if len(files) != 1 {
		t.Fatalf("copies = %v; want one", files)
	}
	got := readFile(t, files[0])
	if !strings.HasPrefix(got, first) || strings.Count(got, "\n") != 2 {
		t.Fatalf("second marker did not append one line to the first copy:\n%s", got)
	}
	if strings.Contains(got, copyRepoSecret) || !strings.Contains(got, "second") {
		t.Fatalf("appended line not redacted or missing:\n%s", got)
	}
	meta, _ := readCopyMeta(t, src.SessionID)
	rev := meta.Revisions[0]
	if len(meta.Revisions) != 1 || rev.TranscriptLines != [2]int{0, 2} || rev.CopyBytes != int64(len(got)) ||
		strings.Join(rev.CheckpointIDs, ",") != "aaaaaaaaaaaa,bbbbbbbbbbbb" || strings.Join(meta.CheckpointIDs, ",") != "aaaaaaaaaaaa,bbbbbbbbbbbb" {
		t.Fatalf("meta = %+v", meta)
	}
}

// A rewritten transcript (compaction) starts a new revision and keeps the
// old one.
func TestLocalCopy_RewriteStartsNewRevision(t *testing.T) {
	src := setupHomelessCopy(t)
	if err := writeCopy(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src.TranscriptPath, []byte(`{"type":"user","uuid":"c1","message":{"role":"user","content":"compacted"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeCopy(t, src, "bbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	if files := copyFiles(t, src.SessionID); len(files) != 2 {
		t.Fatalf("copies = %v; want the old and a new revision", files)
	}
	meta, _ := readCopyMeta(t, src.SessionID)
	if len(meta.Revisions) != 2 || meta.Revisions[1].File != "2.jsonl" || !strings.Contains(readFile(t, filepath.Join(filepath.Dir(copyFiles(t, src.SessionID)[0]), "2.jsonl")), "compacted") {
		t.Fatalf("meta = %+v", meta)
	}
}

// Changed redaction rules start a new revision rather than mixing rule sets
// in one file.
func TestLocalCopy_RuleChangeStartsNewRevision(t *testing.T) {
	src := setupHomelessCopy(t)
	if err := writeCopy(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	appendLine(t, src.TranscriptPath, "more")
	redact.ConfigureCustomRules(redact.CustomRulesConfig{Inline: map[string]string{"NEW": "more"}})
	if err := writeCopy(t, src, "bbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	meta, _ := readCopyMeta(t, src.SessionID)
	if len(meta.Revisions) != 2 || meta.Revisions[0].RedactionFingerprint == meta.Revisions[1].RedactionFingerprint ||
		meta.Revisions[1].TranscriptLines != [2]int{0, 2} {
		t.Fatalf("meta = %+v", meta)
	}
}

// An update interrupted after the copy file but before meta.json leaves
// meta.json as it was, and the next update does not duplicate lines. A
// cancelled (timed-out) update writes nothing.
func TestLocalCopy_InterruptedUpdateRecovers(t *testing.T) {
	src := setupHomelessCopy(t)
	if err := writeCopy(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	_, before := readCopyMeta(t, src.SessionID)
	appendLine(t, src.TranscriptPath, "second")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WriteHomelessCopy(ctx, src.SessionID, src.Agent, src.TranscriptPath, id.MustCheckpointID("bbbbbbbbbbbb")); err == nil {
		t.Fatal("cancelled update succeeded")
	}
	orig := homelessCopyBeforeMeta
	homelessCopyBeforeMeta = func() error { return errors.New("killed") }
	err := writeCopy(t, src, "bbbbbbbbbbbb")
	homelessCopyBeforeMeta = orig
	if err == nil {
		t.Fatal("interrupted update succeeded")
	}
	if _, after := readCopyMeta(t, src.SessionID); string(after) != string(before) {
		t.Fatalf("meta.json changed by an interrupted update:\n%s", after)
	}
	if err := writeCopy(t, src, "cccccccccccc"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, copyFiles(t, src.SessionID)[0]); strings.Count(got, "\n") != 2 {
		t.Fatalf("copy after recovery has duplicated or missing lines:\n%s", got)
	}
	leftovers, _ := filepath.Glob(filepath.Join(os.Getenv(userdirs.EnvConfigDir), homelessCopiesDir, src.SessionID, ".*")) //nolint:errcheck // empty on error
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

// Concurrent updates of one session serialize: one copy, every line once,
// every marker recorded.
func TestLocalCopy_ConcurrentUpdatesSerialize(t *testing.T) {
	src := setupHomelessCopy(t)
	cps := []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc", "dddddddddddd"}
	var wg sync.WaitGroup
	for _, cp := range cps {
		wg.Go(func() {
			if err := writeCopy(t, src, cp); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	files := copyFiles(t, src.SessionID)
	if len(files) != 1 || strings.Count(readFile(t, files[0]), "\n") != 1 {
		t.Fatalf("copies = %v", files)
	}
	if meta, _ := readCopyMeta(t, src.SessionID); len(meta.CheckpointIDs) != len(cps) {
		t.Fatalf("checkpoints = %v", meta.CheckpointIDs)
	}
}

// Copies are refused when their directory is inside a git repository or a
// repository selector is set.
func TestHomelessCopiesRefusal(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, cfg)
	if err := HomelessCopiesRefusal(context.Background()); err != nil {
		t.Fatalf("refused outside a repository: %v", err)
	}
	t.Setenv("GIT_DIR", filepath.Join(cfg, ".git"))
	if err := HomelessCopiesRefusal(context.Background()); err == nil {
		t.Fatal("not refused with GIT_DIR set")
	}
	os.Unsetenv("GIT_DIR")
	testutil.InitRepo(t, cfg)
	if err := HomelessCopiesRefusal(context.Background()); !errors.Is(err, ErrHomelessCopiesInRepo) {
		t.Fatalf("refusal inside a repository = %v", err)
	}
}
