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
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"
)

// These tests set the user config and data directories, chdir, and reconfigure the
// process-wide redact package, so none of them call t.Parallel. Which rules
// the checkpoint is redacted with is decided by the child process
// (the cli package's __personal_checkpoint) and covered by the integration tests.

const personalRepoSecret = "repoonly_123456"

// setupPersonalCheckpoint makes a repository whose settings redact personalRepoSecret
// and a transcript holding it, and returns the source transcript.
func setupPersonalCheckpoint(t *testing.T) *crossRepoSource {
	t.Helper()
	setupUserRedaction(t, `{"enabled": true, "redaction": {"custom_redactions": {"REPO": "repoonly_[0-9]{6}"}}}`, `{"global_enable": true}`)
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	line := `{"type":"user","uuid":"u1","message":{"role":"user","content":"` + personalRepoSecret + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return &crossRepoSource{SessionID: "homeless-s1", Agent: agent.AgentTypeClaudeCode, TranscriptPath: transcript, Owner: ownerA}
}

func writePersonalCheckpointFor(t *testing.T, src *crossRepoSource, cp string) error {
	t.Helper()
	return WritePersonalCheckpoint(context.Background(), src.SessionID, src.Agent, src.TranscriptPath, id.MustCheckpointID(cp))
}

// personalStoreDirPath is the personal store's bare repository for this test.
func personalStoreDirPath(t *testing.T) string {
	t.Helper()
	data, err := userdirs.DataDirChecked()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(data, personalStoreDir, personalStoreRepo)
}

// isolatePersonalStore points the data directory at a fresh temp dir.
func isolatePersonalStore(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(userdirs.EnvDataDir, dir)
	t.Cleanup(func() {
		osroot.Forget(filepath.Join(dir, personalStoreDir, personalStoreRepo))
		osroot.Forget(dir)
	})
}

// personalCheckpoint reads checkpoint cp's session 0 from the personal store;
// nil content when the checkpoint does not exist.
func personalCheckpoint(t *testing.T, cp string) *cpkg.SessionContent {
	t.Helper()
	dir := personalStoreDirPath(t)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	repo, err := gitrepo.OpenPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	content, err := cpkg.OpenRefsStoreAt(repo).ReadSessionContent(context.Background(), id.MustCheckpointID(cp), 0)
	if err != nil {
		return nil
	}
	return content
}

func personalRefs(t *testing.T) []string {
	t.Helper()
	dir := personalStoreDirPath(t)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	refs, err := gitrepo.ListRefs(context.Background(), dir, cpkg.CheckpointRefPrefix)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range refs {
		names = append(names, name.String())
	}
	return names
}

// A redaction error writes no checkpoint (fail closed).
func TestPersonalCheckpoint_FailClosedOnRedactionError(t *testing.T) {
	src := setupPersonalCheckpoint(t)
	isolatePersonalStore(t)
	orig := redactSessionJSONLBytes
	redactSessionJSONLBytes = func(context.Context, []byte) (redact.RedactedBytes, error) {
		return redact.AlreadyRedacted([]byte(personalRepoSecret + "\n")), errors.New("forced redaction failure")
	}
	t.Cleanup(func() { redactSessionJSONLBytes = orig })
	if err := writePersonalCheckpointFor(t, src, "aaaaaaaaaaaa"); err == nil {
		t.Fatal("want an error")
	}
	if refs := personalRefs(t); len(refs) != 0 {
		t.Fatalf("checkpoint written despite a redaction error: %v", refs)
	}
}

// The store is private: the directories above and including it are 0700.
func TestPersonalCheckpoint_Permissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix permissions")
	}
	src := setupPersonalCheckpoint(t)
	isolatePersonalStore(t)
	if err := writePersonalCheckpointFor(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	repoDir := personalStoreDirPath(t)
	for _, dir := range []string{filepath.Dir(filepath.Dir(repoDir)), filepath.Dir(repoDir), repoDir} {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v; want 0700", dir, info, err)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(repoDir), ".*")); len(leftovers) != 0 { //nolint:errcheck // empty on error
		t.Errorf("temporary stores left behind: %v", leftovers)
	}
}

// The committing process never reconfigures redaction for a personal checkpoint: while
// a personal checkpoint is being written, this process's redaction keeps the repository's
// rules, and its configuration is unchanged afterwards.
func TestLocalCopy_ConcurrentRepoRedactionKeepsRepoRules(t *testing.T) {
	src := setupPersonalCheckpoint(t)
	if err := EnsureRedactionConfigured(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := redact.ConfigFingerprint()
	started, release := make(chan struct{}), make(chan struct{})
	orig := personalCheckpointSpawner
	SetPersonalCheckpointSpawner(func(context.Context, PersonalCheckpointRequest) {
		close(started)
		<-release
	})
	t.Cleanup(func() { personalCheckpointSpawner = orig })

	var wg sync.WaitGroup
	wg.Go(func() { writePersonalCheckpoint(context.Background(), src, id.MustCheckpointID("aaaaaaaaaaaa")) })
	<-started
	var redactWG sync.WaitGroup
	for range 8 {
		redactWG.Go(func() {
			if got := redact.String("x " + personalRepoSecret); strings.Contains(got, personalRepoSecret) {
				t.Errorf("repository rule not applied during a personal checkpoint write: %q", got)
			}
		})
	}
	redactWG.Wait()
	close(release)
	wg.Wait()
	if after := redact.ConfigFingerprint(); after != before {
		t.Fatal("writing a personal checkpoint changed this process's redaction configuration")
	}
}

// Each marker writes a standard checkpoint under its own ID: this session,
// the transcript up to that commit, redacted, queued in the store's push
// queue.
func TestPersonalCheckpoint_WritesRedactedCheckpointPerMarker(t *testing.T) {
	src := setupPersonalCheckpoint(t)
	isolatePersonalStore(t)
	if err := EnsureRedactionConfigured(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := writePersonalCheckpointFor(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	appendLine(t, src.TranscriptPath, "second "+personalRepoSecret)
	if err := writePersonalCheckpointFor(t, src, "bbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	first, second := personalCheckpoint(t, "aaaaaaaaaaaa"), personalCheckpoint(t, "bbbbbbbbbbbb")
	if first == nil || second == nil {
		t.Fatalf("checkpoints = %v", personalRefs(t))
	}
	for name, c := range map[string]*cpkg.SessionContent{"first": first, "second": second} {
		if c.Metadata.SessionID != src.SessionID || c.Metadata.Agent != src.Agent {
			t.Errorf("%s metadata = %+v", name, c.Metadata)
		}
		if strings.Contains(string(c.Transcript), personalRepoSecret) {
			t.Errorf("%s transcript not redacted:\n%s", name, c.Transcript)
		}
	}
	if strings.Count(string(first.Transcript), "\n") != 1 || strings.Count(string(second.Transcript), "\n") != 2 ||
		!strings.Contains(string(second.Transcript), "second") {
		t.Fatalf("transcripts:\nfirst:\n%s\nsecond:\n%s", first.Transcript, second.Transcript)
	}
	queued, err := cpkg.NewPushQueue(personalStoreDirPath(t)).Peek()
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 2 {
		t.Fatalf("push queue = %v; want both checkpoints", queued)
	}
}

// `entire doctor` reports the store's path, checkpoints and size, and
// `entire clean --all`, which is repository-scoped, neither lists nor deletes
// the per-user store.
func TestPersonalCheckpoint_UsageAndNotCleaned(t *testing.T) {
	src := setupPersonalCheckpoint(t)
	isolatePersonalStore(t)
	ctx := context.Background()
	if path, checkpoints, size, err := PersonalStoreUsage(ctx); err != nil || path != "" || checkpoints != 0 || size != 0 {
		t.Fatalf("usage before any write = %q, %d, %d, %v", path, checkpoints, size, err)
	}
	if err := writePersonalCheckpointFor(t, src, "aaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	path, checkpoints, size, err := PersonalStoreUsage(ctx)
	if err != nil || !paths.SameDir(path, personalStoreDirPath(t)) || checkpoints != 1 || size == 0 {
		t.Fatalf("usage = %q, %d, %d, %v", path, checkpoints, size, err)
	}
	paths.ClearWorktreeRootCache()
	items, err := ListAllItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteAllCleanupItems(ctx, items); err != nil {
		t.Fatal(err)
	}
	if got := personalRefs(t); len(got) != 1 {
		t.Fatalf("clean --all touched the personal store: %v", got)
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

// A cancelled (timed-out) write writes nothing.
func TestPersonalCheckpoint_CancelledWriteWritesNothing(t *testing.T) {
	src := setupPersonalCheckpoint(t)
	isolatePersonalStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WritePersonalCheckpoint(ctx, src.SessionID, src.Agent, src.TranscriptPath, id.MustCheckpointID("aaaaaaaaaaaa")); err == nil {
		t.Fatal("cancelled write succeeded")
	}
	if refs := personalRefs(t); len(refs) != 0 {
		t.Fatalf("cancelled write left checkpoints: %v", refs)
	}
}

// Concurrent children, one per marker, all land: one store, every checkpoint.
func TestPersonalCheckpoint_ConcurrentWrites(t *testing.T) {
	src := setupPersonalCheckpoint(t)
	isolatePersonalStore(t)
	cps := []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc", "dddddddddddd"}
	var wg sync.WaitGroup
	for _, cp := range cps {
		wg.Go(func() {
			if err := writePersonalCheckpointFor(t, src, cp); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if refs := personalRefs(t); len(refs) != len(cps) {
		t.Fatalf("checkpoints = %v", refs)
	}
}

// Writes are refused when the store's directory is inside a git repository or
// a repository selector is set.
func TestPersonalStoreRefusal(t *testing.T) {
	data := t.TempDir()
	t.Setenv(userdirs.EnvDataDir, data)
	if err := PersonalStoreRefusal(context.Background()); err != nil {
		t.Fatalf("refused outside a repository: %v", err)
	}
	t.Setenv("GIT_DIR", filepath.Join(data, ".git"))
	if err := PersonalStoreRefusal(context.Background()); err == nil {
		t.Fatal("not refused with GIT_DIR set")
	}
	os.Unsetenv("GIT_DIR")
	testutil.InitRepo(t, data)
	if err := PersonalStoreRefusal(context.Background()); !errors.Is(err, ErrPersonalStoreInRepo) {
		t.Fatalf("refusal inside a repository = %v", err)
	}
}
