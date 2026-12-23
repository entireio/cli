package strategy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"

	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
)

// Like personal_store_test.go, these set the user directories and chdir
// (sessionRefEnv), so none call t.Parallel.

// writeQueuedSession writes one session ref and returns its request and ref.
func writeQueuedSession(t *testing.T) (SessionRefRequest, plumbing.ReferenceName) {
	t.Helper()
	req := sessionRefEnv(t, userLine)
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("write: wrote=%v err=%v", wrote, err)
	}
	refs := storeRefs(t)
	if len(refs) != 1 {
		t.Fatalf("refs = %v", refs)
	}
	for ref := range refs {
		return req, ref
	}
	panic("unreachable")
}

// appendTurn adds a line to req's transcript and writes the session ref.
func appendTurn(t *testing.T, req SessionRefRequest) {
	t.Helper()
	f, err := os.OpenFile(req.TranscriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(userLine); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("write: wrote=%v err=%v", wrote, err)
	}
}

func newSessionRemote(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "remote.git")
	testutil.RunGit(t, filepath.Dir(dir), "init", "--bare", "--quiet", dir)
	return dir
}

func uploadStore(t *testing.T, remoteDir string, verify func(context.Context) error) (PersonalStorePushResult, error) {
	t.Helper()
	lock, err := LockPersonalStore(context.Background(), PersonalStoreLockDrain, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if verify == nil {
		verify = func(context.Context) error { return nil }
	}
	return lock.Push(context.Background(), "file://"+remoteDir, verify)
}

// gitHash resolves rev in the repository at dir; "" when it does not exist.
func gitHash(t *testing.T, dir, rev string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", "--verify", "--quiet", rev).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// personalStoreTestDir is the personal store's bare repository.
func personalStoreTestDir(t *testing.T) string {
	t.Helper()
	dir, err := userdirs.DataDirChecked()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, personalStoreDir, personalStoreRepo)
}

func unpushed(t *testing.T) int {
	t.Helper()
	n, err := PersonalStoreUnpushed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A write queues its ref; the upload fast-forwards it and empties the queue,
// and a later turn fast-forwards again.
func TestPersonalStorePush_FastForwards(t *testing.T) {
	req, ref := writeQueuedSession(t)
	if n := unpushed(t); n != 1 {
		t.Fatalf("unpushed = %d, want 1", n)
	}
	remoteDir := newSessionRemote(t)
	res, err := uploadStore(t, remoteDir, nil)
	if err != nil || res.Pushed != 1 {
		t.Fatalf("push: %+v, %v", res, err)
	}
	first := gitHash(t, remoteDir, ref.String())
	if first != storeRefs(t)[ref].String() {
		t.Fatalf("remote %s, local %s", first, storeRefs(t)[ref])
	}
	if n := unpushed(t); n != 0 {
		t.Fatalf("unpushed = %d after upload", n)
	}

	appendTurn(t, req)
	if res, err := uploadStore(t, remoteDir, nil); err != nil || res.Pushed != 1 {
		t.Fatalf("second push: %+v, %v", res, err)
	}
	if parent := gitHash(t, remoteDir, ref.String()+"^"); parent != first {
		t.Fatalf("remote parent = %s, want the earlier tip %s", parent, first)
	}
}

// A reset store writes the session under a new logID: the upload pushes it
// as a new ref beside the old one, never over it.
func TestPersonalStorePush_ResetStoreWritesANewRef(t *testing.T) {
	req, ref := writeQueuedSession(t)
	remoteDir := newSessionRemote(t)
	if _, err := uploadStore(t, remoteDir, nil); err != nil {
		t.Fatal(err)
	}
	old := gitHash(t, remoteDir, ref.String())

	if _, err := ResetPersonalStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	appendTurn(t, req)
	var fresh plumbing.ReferenceName
	for name := range storeRefs(t) {
		fresh = name
	}
	if fresh == ref || path.Dir(fresh.String()) != path.Dir(ref.String()) {
		t.Fatalf("after reset the session is %s, want a new logID beside %s", fresh, ref)
	}
	res, err := uploadStore(t, remoteDir, nil)
	if err != nil || res.Pushed != 1 || res.Failed != 0 {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if got := gitHash(t, remoteDir, ref.String()); got != old {
		t.Fatalf("the old copy moved: %s, want %s", got, old)
	}
	if got := gitHash(t, remoteDir, fresh.String()); got != storeRefs(t)[fresh].String() {
		t.Fatalf("remote %s = %s, want the local tip", fresh, got)
	}
}

// A store restored from an older backup diverges from what it uploaded: the
// remote refuses it as not a fast-forward, and it stays queued with the
// remote untouched rather than overwriting newer history.
func TestPersonalStorePush_DivergedRefStaysQueued(t *testing.T) {
	req, ref := writeQueuedSession(t)
	remoteDir := newSessionRemote(t)
	if _, err := uploadStore(t, remoteDir, nil); err != nil {
		t.Fatal(err)
	}
	appendTurn(t, req)
	if _, err := uploadStore(t, remoteDir, nil); err != nil {
		t.Fatal(err)
	}
	newer := gitHash(t, remoteDir, ref.String())
	testutil.RunGit(t, personalStoreTestDir(t), "update-ref", ref.String(), ref.String()+"^")
	appendTurn(t, req)

	res, err := uploadStore(t, remoteDir, nil)
	if err == nil || res.Failed != 1 || res.Pushed != 0 || !strings.Contains(err.Error(), "non-fast-forward") {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if got := gitHash(t, remoteDir, ref.String()); got != newer {
		t.Fatalf("remote moved to %s, want %s", got, newer)
	}
	if n := unpushed(t); n != 1 {
		t.Fatalf("unpushed = %d, want 1", n)
	}
}

// A remote refusal (a remote hook) leaves the ref queued and the
// remote untouched, and is reported.
func TestPersonalStorePush_RemoteRefusalStaysQueued(t *testing.T) {
	_, ref := writeQueuedSession(t)
	remoteDir := newSessionRemote(t)
	hook := filepath.Join(remoteDir, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho no >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := uploadStore(t, remoteDir, nil)
	if err == nil || res.Failed != 1 || res.Pushed != 0 {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if got := gitHash(t, remoteDir, ref.String()); got != "" {
		t.Fatalf("remote has %s", got)
	}
	if n := unpushed(t); n != 1 {
		t.Fatalf("unpushed = %d, want 1", n)
	}
}

// A queued ref that cannot be read (a corrupt packed-refs file) stays queued
// and is reported: only a ref that is gone is dropped from the queue.
func TestPersonalStorePush_UnreadableRefStaysQueued(t *testing.T) {
	_, ref := writeQueuedSession(t)
	store := personalStoreTestDir(t)
	testutil.RunGit(t, store, "pack-refs", "--all")
	if err := os.WriteFile(filepath.Join(store, "packed-refs"), []byte("not a packed ref line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteDir := newSessionRemote(t)
	res, err := uploadStore(t, remoteDir, nil)
	if err == nil || res.Failed != 1 || res.Pushed != 0 {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if got := gitHash(t, remoteDir, ref.String()); got != "" {
		t.Fatalf("remote has %s", got)
	}
	if n := unpushed(t); n != 1 {
		t.Fatalf("unpushed = %d, want 1", n)
	}
}

// A ref deleted locally is dropped from the queue: there is nothing to send.
func TestPersonalStorePush_GoneRefLeavesQueue(t *testing.T) {
	_, ref := writeQueuedSession(t)
	testutil.RunGit(t, personalStoreTestDir(t), "update-ref", "-d", ref.String())
	res, err := uploadStore(t, newSessionRemote(t), nil)
	if err != nil || res.Failed != 0 || res.Pushed != 0 {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if n := unpushed(t); n != 0 {
		t.Fatalf("unpushed = %d, want 0", n)
	}
}

// A ref whose enqueue fails once is queued by the retry: on the session's
// last write nothing else would queue it.
func TestWriteSessionRefFor_RetriesFailedEnqueue(t *testing.T) {
	req := sessionRefEnv(t, userLine)
	prev := sessionRefEnqueue
	calls := 0
	sessionRefEnqueue = func(ctx context.Context, repo *git.Repository, ref plumbing.ReferenceName) error {
		calls++
		if calls == 1 {
			return errors.New("queue unavailable")
		}
		return prev(ctx, repo, ref)
	}
	t.Cleanup(func() { sessionRefEnqueue = prev })
	if wrote, err := WriteSessionRefFor(context.Background(), req); err != nil || !wrote {
		t.Fatalf("write: wrote=%v err=%v", wrote, err)
	}
	if n := unpushed(t); n != 1 {
		t.Fatalf("unpushed = %d, want 1", n)
	}
}

// A failed sharing check stops the upload before anything is pushed.
func TestPersonalStorePush_VerifyFailurePushesNothing(t *testing.T) {
	_, ref := writeQueuedSession(t)
	remoteDir := newSessionRemote(t)
	shared := errors.New("someone else can read it")
	res, err := uploadStore(t, remoteDir, func(context.Context) error { return shared })
	if !errors.Is(err, shared) || res.Pushed != 0 {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if got := gitHash(t, remoteDir, ref.String()); got != "" {
		t.Fatalf("remote has %s", got)
	}
	if n := unpushed(t); n != 1 {
		t.Fatalf("unpushed = %d, want 1", n)
	}
}

// --no-backfill drops what is queued; set's backfill queues every session,
// and nothing else under the session prefix (unreleased month-named refs).
func TestPersonalStore_DropAndQueueAll(t *testing.T) {
	_, ref := writeQueuedSession(t)
	testutil.RunGit(t, personalStoreTestDir(t), "update-ref", cpkg.SessionRefPrefix+"202611/"+strings.Repeat("a", 64), ref.String())
	lock, err := LockPersonalStore(context.Background(), PersonalStoreLockWait, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if n, err := lock.DropQueued(context.Background()); err != nil || n != 1 {
		t.Fatalf("drop: %d, %v", n, err)
	}
	if n := unpushed(t); n != 0 {
		t.Fatalf("unpushed = %d after drop", n)
	}
	if n, err := lock.QueueAll(context.Background()); err != nil || n != 1 {
		t.Fatalf("queue all: %d, %v", n, err)
	}
	if n := unpushed(t); n != 1 {
		t.Fatalf("unpushed = %d after queue all", n)
	}
}

// An upload finding another one waiting leaves the work to it.
func TestLockPersonalStore_DrainBusy(t *testing.T) {
	writeQueuedSession(t)
	held, err := LockPersonalStore(context.Background(), PersonalStoreLockWait, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	root, err := openPersonalStoreDir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	releaseWait, err := flock.TryAcquireIn(root, personalStoreWaitLock)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWait()
	if _, err := LockPersonalStore(context.Background(), PersonalStoreLockDrain, nil); !errors.Is(err, ErrPersonalStoreDrainBusy) {
		t.Fatalf("err = %v, want busy", err)
	}
}

func TestPersonalStoreUploadBlocked_RoundTrip(t *testing.T) {
	writeQueuedSession(t)
	if err := SetPersonalStoreUploadBlocked("shared with a team"); err != nil {
		t.Fatal(err)
	}
	if got, err := PersonalStoreUploadBlocked(); err != nil || got != "shared with a team" {
		t.Fatalf("got %q, %v", got, err)
	}
	if err := SetPersonalStoreUploadBlocked(""); err != nil {
		t.Fatal(err)
	}
	if got, err := PersonalStoreUploadBlocked(); err != nil || got != "" {
		t.Fatalf("got %q, %v after clearing", got, err)
	}
}

func TestParsePorcelainPush(t *testing.T) {
	t.Parallel()
	out := "To file:///r.git\n" +
		"*\tabc:refs/entire/sessions/202612/a\t[new reference]\n" +
		" \tabc:refs/entire/sessions/202612/b\t111..222\n" +
		"=\tabc:refs/entire/sessions/202612/c\t[up to date]\n" +
		"+\tabc:refs/entire/sessions/202612/g\t111...222 (forced update)\n" +
		"!\tabc:refs/entire/sessions/202612/d\t[rejected] (non-fast-forward)\n" +
		"!\tabc:refs/entire/sessions/202612/e\t[rejected] (fetch first)\n" +
		"!\tabc:refs/entire/sessions/202612/f\t[remote rejected] (pre-receive hook declined)\n" +
		"Done\n"
	got := parsePorcelainPush(out)
	for _, leaf := range []string{"a", "b", "c", "g"} {
		if !got[plumbing.ReferenceName(cpkg.SessionRefPrefix+"202612/"+leaf)].landed {
			t.Errorf("%s not landed", leaf)
		}
	}
	for leaf, want := range map[string]string{"d": "non-fast-forward", "e": "fetch first", "f": "pre-receive"} {
		st := got[plumbing.ReferenceName(cpkg.SessionRefPrefix+"202612/"+leaf)]
		if st.landed || !strings.Contains(st.summary, want) {
			t.Errorf("%s = %+v", leaf, st)
		}
	}
	if len(got) != 7 {
		t.Errorf("parsed %d refs, want 7", len(got))
	}
}

// With safe.bareRepository=explicit in the user's Git config, git refuses to
// discover the bare store from its directory: queueing and uploading name it
// with --git-dir.
func TestPersonalStore_QueueAndPushUnderExplicitBareRepository(t *testing.T) {
	writeQueuedSession(t)
	remoteDir := newSessionRemote(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	lock, err := LockPersonalStore(context.Background(), PersonalStoreLockWait, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.DropQueued(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, err := lock.QueueAll(context.Background()); err != nil || n != 1 {
		t.Fatalf("queue all: %d, %v", n, err)
	}
	lock.Release()
	if res, err := uploadStore(t, remoteDir, nil); err != nil || res.Pushed != 1 {
		t.Fatalf("push: %+v, %v", res, err)
	}
}
