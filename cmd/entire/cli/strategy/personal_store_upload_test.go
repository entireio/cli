package strategy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"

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
	if err != nil || res.Pushed != 1 || res.Recovered != 0 {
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

// A store that lost its history (reset, new machine) writes the session from
// scratch; the remote refuses that as not a fast-forward, so the upload
// writes the local tree on top of the remote tip and pushes again.
func TestPersonalStorePush_RecoversLostLocalHistory(t *testing.T) {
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
	localTree := gitHash(t, personalStoreTestDir(t), ref.String()+"^{tree}")

	res, err := uploadStore(t, remoteDir, nil)
	if err != nil || res.Pushed != 1 || res.Recovered != 1 || res.Failed != 0 {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if parent := gitHash(t, remoteDir, ref.String()+"^"); parent != old {
		t.Fatalf("remote parent = %s, want the remote's old tip %s", parent, old)
	}
	if tree := gitHash(t, remoteDir, ref.String()+"^{tree}"); tree != localTree {
		t.Fatalf("remote tree = %s, want the local tree %s", tree, localTree)
	}
	if got := gitHash(t, personalStoreTestDir(t), ref.String()); got != gitHash(t, remoteDir, ref.String()) {
		t.Fatalf("local %s and remote differ", got)
	}
	if leftover := gitHash(t, personalStoreTestDir(t), sessionRefFetchPrefix+strings.TrimPrefix(ref.String(), "refs/")); leftover != "" {
		t.Fatalf("temporary fetch ref left behind: %s", leftover)
	}
	if n := unpushed(t); n != 0 {
		t.Fatalf("unpushed = %d", n)
	}
}

// A refusal recovery cannot fix (a remote hook) leaves the ref queued and the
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

// --no-backfill drops what is queued; set's backfill queues every session.
func TestPersonalStore_DropAndQueueAll(t *testing.T) {
	writeQueuedSession(t)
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
		"!\tabc:refs/entire/sessions/202612/d\t[rejected] (non-fast-forward)\n" +
		"!\tabc:refs/entire/sessions/202612/e\t[rejected] (fetch first)\n" +
		"!\tabc:refs/entire/sessions/202612/f\t[remote rejected] (pre-receive hook declined)\n" +
		"Done\n"
	got := parsePorcelainPush(out)
	for _, leaf := range []string{"a", "b", "c"} {
		if !got[plumbing.ReferenceName(cpkg.SessionRefPrefix+"202612/"+leaf)].landed {
			t.Errorf("%s not landed", leaf)
		}
	}
	for _, leaf := range []string{"d", "e"} {
		if !got[plumbing.ReferenceName(cpkg.SessionRefPrefix+"202612/"+leaf)].nonFastForward {
			t.Errorf("%s not non-fast-forward", leaf)
		}
	}
	f := got[plumbing.ReferenceName(cpkg.SessionRefPrefix+"202612/f")]
	if f.landed || f.nonFastForward || !strings.Contains(f.summary, "pre-receive") {
		t.Errorf("f = %+v", f)
	}
	if len(got) != 6 {
		t.Errorf("parsed %d refs, want 6", len(got))
	}
}
