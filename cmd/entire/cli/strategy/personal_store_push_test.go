package strategy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"

	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// Like personal_store_test.go, these set the user directories, chdir and
// configure the process-wide redact package, so none call t.Parallel.

// writePersonalStoreCheckpoint writes checkpoint cp to an isolated personal
// store from a session whose process runs in a repository (the test's CWD),
// and returns its ref.
func writePersonalStoreCheckpoint(t *testing.T, cp string) (*crossRepoSource, plumbing.ReferenceName) {
	t.Helper()
	src := setupPersonalCheckpoint(t)
	isolatePersonalStore(t)
	if err := EnsureRedactionConfigured(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := writePersonalCheckpointFor(t, src, cp); err != nil {
		t.Fatal(err)
	}
	refs := personalRefs(t)
	if len(refs) != 1 {
		t.Fatalf("personal refs = %v", refs)
	}
	return src, plumbing.ReferenceName(refs[0])
}

func newBareRemote(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "personal-remote.git")
	testutil.RunGit(t, filepath.Dir(dir), "init", "--bare", "--quiet", dir)
	return dir
}

func personalStoreRefHash(t *testing.T, ref plumbing.ReferenceName) string {
	t.Helper()
	return strings.TrimSpace(testutil.RunGit(t, personalStoreDirPath(t), "rev-parse", ref.String()))
}

// The drain pushes the personal store's own ref, from the store's directory,
// even when the process runs inside a repository holding a ref of the same
// name: git must never resolve the refspec in the working directory.
func TestPushPersonalStore_PushesStoreRefNotWorkingDirectoryRef(t *testing.T) {
	_, ref := writePersonalStoreCheckpoint(t, "aaaaaaaaaaaa")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, cwd, "decoy.txt", "decoy")
	testutil.GitAdd(t, cwd, "decoy.txt")
	testutil.GitCommit(t, cwd, "decoy")
	testutil.RunGit(t, cwd, "update-ref", ref.String(), "HEAD")
	decoy := strings.TrimSpace(testutil.RunGit(t, cwd, "rev-parse", "HEAD"))

	remote := newBareRemote(t)
	res, err := PushPersonalStore(context.Background(), "file://"+remote, "test remote")
	if err != nil {
		t.Fatal(err)
	}
	if res.Pushed != 1 || res.Failed != 0 {
		t.Fatalf("result = %+v", res)
	}
	got := remoteRefHash(t, remote, ref)
	if got != personalStoreRefHash(t, ref) || got == decoy {
		t.Fatalf("remote ref = %s; store = %s, working directory decoy = %s", got, personalStoreRefHash(t, ref), decoy)
	}
	if n, err := PersonalStoreUnpushed(context.Background()); err != nil || n != 0 {
		t.Fatalf("unpushed = %d, %v; want 0", n, err)
	}
}

// A personal checkpoint rewritten on two machines diverges on the remote; the
// drain fetches the remote tip into the bare store and replays the local
// change on top, keeping both, with no force push.
func TestPushPersonalStore_RecoversDivergedRefOnBareStore(t *testing.T) {
	src, ref := writePersonalStoreCheckpoint(t, "bbbbbbbbbbbb")
	remote := newBareRemote(t)
	if _, err := PushPersonalStore(context.Background(), "file://"+remote, "test remote"); err != nil {
		t.Fatal(err)
	}

	// Another machine adds a file on top of the pushed tip.
	other := t.TempDir()
	testutil.InitRepo(t, other)
	testutil.RunGit(t, other, "fetch", "--quiet", remote, ref.String()+":refs/heads/cp")
	testutil.RunGit(t, other, "checkout", "--quiet", "cp")
	testutil.WriteFile(t, other, "other-machine.txt", "from elsewhere")
	testutil.GitAdd(t, other, "other-machine.txt")
	testutil.GitCommit(t, other, "other machine")
	testutil.RunGit(t, other, "push", "--quiet", remote, "HEAD:"+ref.String())

	// The working directory's repository asks for filtered fetches; the
	// store's recovery fetch must not follow it into a promisor clone.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, ".entire"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"filtered_fetches": true}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// This machine rewrites the same checkpoint (a rerun for its marker).
	appendLine(t, src.TranscriptPath, "more work")
	if err := writePersonalCheckpointFor(t, src, "bbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	res, err := PushPersonalStore(context.Background(), "file://"+remote, "test remote")
	if err != nil {
		t.Fatal(err)
	}
	if res.Pushed != 1 || res.Failed != 0 {
		t.Fatalf("result = %+v", res)
	}
	files := remoteRefFiles(t, remote, ref)
	if !strings.Contains(files, "other-machine.txt") {
		t.Fatalf("the other machine's change was lost:\n%s", files)
	}
	if got := remoteRefHash(t, remote, ref); got != personalStoreRefHash(t, ref) {
		t.Fatalf("remote %s != recovered local %s", got, personalStoreRefHash(t, ref))
	}
	config, err := os.ReadFile(filepath.Join(personalStoreDirPath(t), "config"))
	if err != nil {
		t.Fatal(err)
	}
	if lower := strings.ToLower(string(config)); strings.Contains(lower, "promisor") || strings.Contains(lower, "partialclone") {
		t.Fatalf("the recovery fetch made the store a partial clone:\n%s", config)
	}
}

// With no personal repository set nothing drains: the checkpoints stay queued,
// and QueuePersonalCheckpoints (run by `personal-repo set`) re-queues every
// checkpoint, including ones whose queue entries are gone.
func TestPersonalStore_QueuePersistsAndRequeues(t *testing.T) {
	src, _ := writePersonalStoreCheckpoint(t, "cccccccccccc")
	if err := writePersonalCheckpointFor(t, src, "dddddddddddd"); err != nil {
		t.Fatal(err)
	}
	if n, err := PersonalStoreUnpushed(context.Background()); err != nil || n != 2 {
		t.Fatalf("unpushed = %d, %v; want 2", n, err)
	}

	queue := cpkg.NewPushQueue(personalStoreDirPath(t))
	entries, err := queue.PeekEntries()
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.RemoveEntries(entries); err != nil {
		t.Fatal(err)
	}
	if n, err := PersonalStoreUnpushed(context.Background()); err != nil || n != 0 {
		t.Fatalf("unpushed after clearing = %d, %v", n, err)
	}
	queued, err := QueuePersonalCheckpoints(context.Background())
	if err != nil || queued != 2 {
		t.Fatalf("requeued = %d, %v; want 2", queued, err)
	}
	if n, err := PersonalStoreUnpushed(context.Background()); err != nil || n != 2 {
		t.Fatalf("unpushed after requeue = %d, %v; want 2", n, err)
	}
}

// No store yet is nothing to push or count, not an error.
func TestPushPersonalStore_NoStore(t *testing.T) {
	isolatePersonalStore(t)
	res, err := PushPersonalStore(context.Background(), "file:///nowhere.git", "x")
	if err != nil || res != (PersonalStorePushResult{}) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if n, err := QueuePersonalCheckpoints(context.Background()); err != nil || n != 0 {
		t.Fatalf("queued = %d, %v", n, err)
	}
}

// With --no-backfill the checkpoints already written leave the queue and are
// never uploaded; ones written afterwards are.
func TestDropQueuedPersonalCheckpoints_OnlyNewOnesUpload(t *testing.T) {
	src, old := writePersonalStoreCheckpoint(t, "eeeeeeeeeeee")
	n, err := DropQueuedPersonalCheckpoints(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("dropped = %d, %v; want 1", n, err)
	}
	if n, err := PersonalStoreUnpushed(context.Background()); err != nil || n != 0 {
		t.Fatalf("unpushed after drop = %d, %v", n, err)
	}

	if err := writePersonalCheckpointFor(t, src, "ffffffffffff"); err != nil {
		t.Fatal(err)
	}
	remote := newBareRemote(t)
	res, err := PushPersonalStore(context.Background(), "file://"+remote, "test remote")
	if err != nil {
		t.Fatal(err)
	}
	if res.Pushed != 1 || res.Failed != 0 {
		t.Fatalf("result = %+v; want only the new checkpoint", res)
	}
	refs := strings.TrimSpace(testutil.RunGit(t, remote, "for-each-ref", "--format=%(refname)"))
	if strings.Contains(refs, old.String()) {
		t.Fatalf("a checkpoint written before --no-backfill was uploaded:\n%s", refs)
	}
	if !strings.Contains(refs, "/ff/ffffffffff") {
		t.Fatalf("the new checkpoint was not uploaded:\n%s", refs)
	}
}

// Without a store there is nothing to drop.
func TestDropQueuedPersonalCheckpoints_NoStore(t *testing.T) {
	isolatePersonalStore(t)
	if n, err := DropQueuedPersonalCheckpoints(context.Background()); err != nil || n != 0 {
		t.Fatalf("dropped = %d, %v", n, err)
	}
}

// The drain loop: a pass that pushes re-reads the queue, a pass that pushes
// nothing or fails a ref stops, an error stops, and the passes are bounded.
func TestDrainPersonalStorePasses(t *testing.T) {
	t.Parallel()
	pushed := func(n int) []checkpointRefPush { return make([]checkpointRefPush, n) }
	failed := map[plumbing.ReferenceName]error{"refs/entire/checkpoints/aa/aaaaaaaaaa": errors.New("rejected")}
	for name, tc := range map[string]struct {
		passes     []checkpointFlushResult
		err        error
		wantCalls  int
		wantPushed int
		wantFailed int
	}{
		"re-reads refs queued during a pass": {
			passes:    []checkpointFlushResult{{pushed: pushed(2)}, {pushed: pushed(1)}, {}},
			wantCalls: 3, wantPushed: 3,
		},
		"partial failure stops": {
			passes:    []checkpointFlushResult{{pushed: pushed(1), failed: failed}, {pushed: pushed(5)}},
			wantCalls: 1, wantPushed: 1, wantFailed: 1,
		},
		"error stops": {
			passes:    []checkpointFlushResult{{pushed: pushed(1)}, {}},
			err:       errors.New("boom"),
			wantCalls: 1, wantPushed: 1,
		},
		"bounded": {
			passes:    []checkpointFlushResult{{pushed: pushed(1)}, {pushed: pushed(1)}, {pushed: pushed(1)}, {pushed: pushed(1)}},
			wantCalls: maxPersonalStoreDrainPasses, wantPushed: maxPersonalStoreDrainPasses,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			res, err := drainPersonalStorePasses(func() (checkpointFlushResult, error) {
				r := tc.passes[calls]
				calls++
				return r, tc.err
			})
			if (err != nil) != (tc.err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if calls != tc.wantCalls || res.Pushed != tc.wantPushed || res.Failed != tc.wantFailed {
				t.Fatalf("calls=%d result=%+v; want calls=%d pushed=%d failed=%d", calls, res, tc.wantCalls, tc.wantPushed, tc.wantFailed)
			}
		})
	}
}
