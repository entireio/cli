package strategy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
)

// Uploading the personal store. Each session ref is queued in the bare
// repository's own push queue when it is written; the drain pushes the queue
// to the Entire repository the user-level personal_store setting names. Every
// push is a fast-forward of the queued ref (never a force); a ref the remote
// rejects as not a fast-forward, because the local store lost the history the
// remote has, is recovered by writing the local tree as one commit on top of
// the remote's tip (checkpoint.RebaseSessionRef) and pushed again. Unset, the
// queue just accumulates.

// personalStorePushLock is the personal store's one lock. Every read or write
// of the personal_store setting and the push queue by set, disable and the
// upload runs under it; session ref writers only append to the queue, under
// the queue's own lock, so a turn end never waits for an upload.
const personalStorePushLock = ".push.lock"

// personalStoreWaitLock admits one upload to wait for personalStorePushLock.
// An upload finding both held exits: the waiting one takes the lock after
// this upload's ref was queued, so it sends it.
const personalStoreWaitLock = ".push.wait"

// maxPersonalStoreDrainPasses bounds how often one drain re-reads the queue
// for refs queued while it was pushing.
const maxPersonalStoreDrainPasses = 3

// sessionRefPushChunk bounds the refs one git push carries.
const sessionRefPushChunk = 100

// sessionRefFetchPrefix is where recovery fetches a remote tip into the store.
const sessionRefFetchPrefix = "refs/entire-fetch-tmp/"

// ErrPersonalStoreDrainBusy reports that an upload holds the lock and another
// is already waiting for it.
var ErrPersonalStoreDrainBusy = errors.New("another upload of the personal store is running")

// PersonalStoreLockMode is how LockPersonalStore waits.
type PersonalStoreLockMode int

const (
	// PersonalStoreLockWait waits for the lock (set and disable), creating
	// the store's directory when missing.
	PersonalStoreLockWait PersonalStoreLockMode = iota
	// PersonalStoreLockDrain takes the lock, or waits as the one waiting
	// upload, or reports ErrPersonalStoreDrainBusy. A missing store is
	// nothing to drain: the lock is then empty and not created.
	PersonalStoreLockDrain
)

// PersonalStoreLock is the held personal store lock; the operations on it
// run only while it is held.
type PersonalStoreLock struct {
	root    *os.Root // nil: no store, nothing to drain
	release func()
}

// LockPersonalStore takes the personal store's lock. waiting, when not nil,
// runs once before it blocks on a held lock.
func LockPersonalStore(ctx context.Context, mode PersonalStoreLockMode, waiting func()) (*PersonalStoreLock, error) {
	root, err := openPersonalStoreDir(mode == PersonalStoreLockWait)
	if mode == PersonalStoreLockDrain && errors.Is(err, fs.ErrNotExist) {
		return &PersonalStoreLock{release: func() {}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open the personal store: %w", err)
	}
	release, err := flock.TryAcquireIn(root, personalStorePushLock)
	if errors.Is(err, flock.ErrLocked) {
		release, err = waitPersonalStoreLock(ctx, root, mode, waiting)
	}
	if err != nil {
		_ = root.Close() // the lock error is the one to report
		return nil, err
	}
	return &PersonalStoreLock{root: root, release: release}, nil
}

// waitPersonalStoreLock waits for the held lock; an upload waits only as the
// one holding personalStoreWaitLock, released once the lock is taken so the
// next upload can wait behind this one.
func waitPersonalStoreLock(ctx context.Context, root *os.Root, mode PersonalStoreLockMode, waiting func()) (func(), error) {
	if mode == PersonalStoreLockDrain {
		releaseWait, err := flock.TryAcquireIn(root, personalStoreWaitLock)
		if errors.Is(err, flock.ErrLocked) {
			return nil, ErrPersonalStoreDrainBusy
		}
		if err != nil {
			return nil, fmt.Errorf("lock the personal store for upload: %w", err)
		}
		defer releaseWait()
	}
	if waiting != nil {
		waiting()
	}
	release, err := flock.AcquireContextIn(ctx, root, personalStorePushLock)
	if err != nil {
		return nil, fmt.Errorf("wait for the personal store upload lock: %w", err)
	}
	return release, nil
}

// Release releases the lock.
func (l *PersonalStoreLock) Release() {
	l.release()
	if l.root != nil {
		_ = l.root.Close() // nothing was written through it
	}
}

// PersonalStorePushResult is what one drain did.
type PersonalStorePushResult struct {
	// Pushed counts the refs that reached the remote, Recovered included.
	Pushed int
	// Recovered counts the refs written on top of the remote's tip first.
	Recovered int
	// Failed counts the refs that stay queued after a failure.
	Failed int
}

// Push drains the personal store's push queue to target, the personal
// repository's entire:// URL. verify runs before every pass's push and a
// failure stops the drain with nothing pushed in that pass: it is the check
// that only the owner can read the repository. No store is nothing to push.
// Every git command runs in the store's own directory, never in the
// repository the process happens to run in.
func (l *PersonalStoreLock) Push(ctx context.Context, target string, verify func(context.Context) error) (PersonalStorePushResult, error) {
	var res PersonalStorePushResult
	if target == "" {
		return res, errors.New("no personal repository URL")
	}
	if l.root == nil {
		return res, nil
	}
	repo, err := openExistingPersonalStore(l.root)
	if err != nil || repo == nil {
		return res, err
	}
	defer repo.Close()
	queue, err := cpkg.PushQueueForRepo(ctx, repo)
	if err != nil {
		return res, fmt.Errorf("open the personal store's push queue: %w", err)
	}
	up := sessionRefUpload{repo: repo, dir: filepath.Join(l.root.Name(), personalStoreRepo), target: target, queue: queue}
	for range maxPersonalStoreDrainPasses {
		entries, err := queue.DrainEntries()
		if err != nil {
			return res, fmt.Errorf("read the personal store's push queue: %w", err)
		}
		if len(entries) == 0 {
			return res, nil
		}
		if err := verify(ctx); err != nil {
			return res, err
		}
		pass := up.pushAll(ctx, entries)
		res.Pushed += pass.Pushed
		res.Recovered += pass.Recovered
		res.Failed = pass.Failed
		if pass.err != nil || pass.Pushed == 0 {
			return res, pass.err
		}
	}
	return res, nil
}

// sessionRefUpload pushes queued session refs from the bare store at dir.
type sessionRefUpload struct {
	repo   *git.Repository
	dir    string
	target string
	queue  *cpkg.PushQueue
}

// sessionRefPass is one pass over the queue; err is the first failure.
type sessionRefPass struct {
	PersonalStorePushResult

	err error
}

// pushAll pushes entries' refs at their current local tips in chunks and
// removes each delivered entry from the queue. A non-fast-forward rejection
// is recovered (recoverRef); any other failure leaves the entry queued.
func (u *sessionRefUpload) pushAll(ctx context.Context, entries []cpkg.PushQueueEntry) sessionRefPass {
	var pass sessionRefPass
	fail := func(err error) {
		pass.Failed++
		if pass.err == nil {
			pass.err = err
		}
	}
	for start := 0; start < len(entries); start += sessionRefPushChunk {
		chunk := entries[start:min(start+sessionRefPushChunk, len(entries))]
		var pushing []cpkg.PushQueueEntry
		tips := make(map[plumbing.ReferenceName]plumbing.Hash, len(chunk))
		var gone []cpkg.PushQueueEntry
		for _, e := range chunk {
			ref, err := u.repo.Reference(e.Ref, true)
			if err != nil {
				// Gone locally: nothing to send.
				gone = append(gone, e)
				continue
			}
			tips[e.Ref] = ref.Hash()
			pushing = append(pushing, e)
		}
		u.dequeue(ctx, gone)
		if len(pushing) == 0 {
			continue
		}
		status, err := u.push(ctx, pushing, tips)
		for _, e := range pushing {
			switch st := status[e.Ref]; {
			case st.landed:
				pass.Pushed++
				u.dequeue(ctx, []cpkg.PushQueueEntry{e})
			case st.nonFastForward:
				if rerr := u.recoverRef(ctx, e.Ref); rerr != nil {
					fail(fmt.Errorf("recover %s onto the remote's history: %w", e.Ref, rerr))
					continue
				}
				pass.Pushed++
				pass.Recovered++
				u.dequeue(ctx, []cpkg.PushQueueEntry{e})
			case st.summary != "":
				fail(fmt.Errorf("the remote refused %s: %s", e.Ref, st.summary))
			case err != nil:
				fail(err)
			default:
				fail(fmt.Errorf("git push reported nothing for %s", e.Ref))
			}
		}
	}
	return pass
}

// dequeue removes delivered (or gone) entries; a failure only re-sends them.
func (u *sessionRefUpload) dequeue(ctx context.Context, entries []cpkg.PushQueueEntry) {
	if err := u.queue.RemoveEntries(entries); err != nil {
		logging.Warn(ctx, "clear uploaded session refs from the queue", slog.String("error", err.Error()))
	}
}

// refPushStatus is git push --porcelain's verdict on one ref.
type refPushStatus struct {
	landed         bool
	nonFastForward bool
	// summary is the remote's reason for any other rejection.
	summary string
}

// push sends refs at tips in one non-force git push and returns each ref's
// porcelain status. err is the push's own failure, which leaves refs without
// a status when git never reached the remote.
func (u *sessionRefUpload) push(ctx context.Context, entries []cpkg.PushQueueEntry, tips map[plumbing.ReferenceName]plumbing.Hash) (map[plumbing.ReferenceName]refPushStatus, error) {
	specs := make([]string, 0, len(entries))
	for _, e := range entries {
		specs = append(specs, tips[e.Ref].String()+":"+e.Ref.String())
	}
	out, err := remote.PushWithOptions(ctx, remote.PushOptions{Remote: u.target, RefSpecs: specs, Dir: u.dir})
	if err != nil {
		err = fmt.Errorf("push %d session refs: %w", len(specs), err)
	}
	return parsePorcelainPush(out.Output), err
}

// parsePorcelainPush reads git push --porcelain's per-ref lines,
// "<flag>\t<from>:<to>\t<summary>".
func parsePorcelainPush(output string) map[plumbing.ReferenceName]refPushStatus {
	status := make(map[plumbing.ReferenceName]refPushStatus)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) < 3 || len(fields[0]) != 1 {
			continue
		}
		_, to, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		ref := plumbing.ReferenceName(to)
		switch fields[0] {
		case " ", "*", "=":
			status[ref] = refPushStatus{landed: true}
		case "!":
			summary := strings.TrimSpace(fields[2])
			status[ref] = refPushStatus{
				nonFastForward: strings.Contains(summary, "non-fast-forward") || strings.Contains(summary, "fetch first"),
				summary:        summary,
			}
		}
	}
	return status
}

// recoverRef handles a ref the remote has with history the store lacks (the
// store was reset or lost): it fetches the remote's tip, writes the local
// tree as one commit on top of it, and pushes that fast-forward.
func (u *sessionRefUpload) recoverRef(ctx context.Context, ref plumbing.ReferenceName) error {
	tmp := plumbing.ReferenceName(sessionRefFetchPrefix + strings.TrimPrefix(ref.String(), "refs/"))
	if _, err := remote.Fetch(ctx, remote.FetchOptions{
		Remote: u.target, RefSpecs: []string{"+" + ref.String() + ":" + tmp.String()},
		NoTags: true, NoFilter: true, Dir: u.dir,
	}); err != nil {
		return fmt.Errorf("fetch the remote tip: %w", err)
	}
	defer func() {
		_ = u.repo.Storer.RemoveReference(tmp) //nolint:errcheck // a leftover temp ref is harmless
	}()
	fetched, err := u.repo.Reference(tmp, true)
	if err != nil {
		return fmt.Errorf("read the fetched remote tip: %w", err)
	}
	tip, err := cpkg.RebaseSessionRef(ctx, u.repo, ref, fetched.Hash())
	if err != nil {
		return err //nolint:wrapcheck // checkpoint names the ref
	}
	status, err := u.push(ctx, []cpkg.PushQueueEntry{{Ref: ref}}, map[plumbing.ReferenceName]plumbing.Hash{ref: tip})
	if st := status[ref]; st.landed {
		return nil
	} else if st.summary != "" {
		return fmt.Errorf("the remote refused it: %s", st.summary)
	}
	if err == nil {
		err = errors.New("git push reported nothing")
	}
	return err
}

// DropQueued empties the push queue, so the session refs already written stay
// local only (`personal-repo set --no-backfill`); refs written afterwards are
// queued as usual. Returns how many refs were dropped.
func (l *PersonalStoreLock) DropQueued(ctx context.Context) (int, error) {
	repo, err := openExistingPersonalStore(l.root)
	if err != nil || repo == nil {
		return 0, err
	}
	defer repo.Close()
	queue, err := cpkg.PushQueueForRepo(ctx, repo)
	if err != nil {
		return 0, fmt.Errorf("open the personal store's push queue: %w", err)
	}
	entries, err := queue.PeekEntries()
	if err != nil {
		return 0, fmt.Errorf("read the personal store's push queue: %w", err)
	}
	// Exact generations only: a ref rewritten meanwhile is newer than what
	// --no-backfill leaves behind, and stays queued.
	if err := queue.RemoveEntries(entries); err != nil {
		return 0, fmt.Errorf("empty the personal store's push queue: %w", err)
	}
	return len(entries), nil
}

// QueueAll queues every session ref in the personal store for upload and
// returns how many it queued: the sessions written before a personal
// repository was set go with the next drain. All refs are queued as one
// change, each tip read under the queue lock: a failure queues none of them.
func (l *PersonalStoreLock) QueueAll(ctx context.Context) (int, error) {
	queued := 0
	err := withPersonalStore(ctx, func(repo *git.Repository, dir string, queue *cpkg.PushQueue) error {
		refs, err := gitrepo.ListRefs(ctx, dir, cpkg.SessionRefPrefix)
		if err != nil {
			return fmt.Errorf("list the personal store's sessions: %w", err)
		}
		names := make([]plumbing.ReferenceName, 0, len(refs))
		for name := range refs {
			names = append(names, name)
		}
		if err := queue.EnqueueRefs(repo, names); err != nil {
			return fmt.Errorf("queue the personal store's sessions: %w", err)
		}
		queued = len(names)
		return nil
	})
	return queued, err
}

// PersonalStoreUnpushed counts the session refs waiting to upload.
func PersonalStoreUnpushed(ctx context.Context) (int, error) {
	count := 0
	err := withPersonalStore(ctx, func(_ *git.Repository, _ string, queue *cpkg.PushQueue) error {
		entries, err := queue.PeekEntries()
		if err != nil {
			return fmt.Errorf("read the personal store's push queue: %w", err)
		}
		count = len(entries)
		return nil
	})
	return count, err
}

// enqueueSessionRef queues ref, just written, for upload.
func enqueueSessionRef(ctx context.Context, repo *git.Repository, ref plumbing.ReferenceName) error {
	queue, err := cpkg.PushQueueForRepo(ctx, repo)
	if err != nil {
		return fmt.Errorf("open the personal store's push queue: %w", err)
	}
	if err := queue.EnqueueRef(repo, ref); err != nil {
		return fmt.Errorf("queue the session ref for upload: %w", err)
	}
	return nil
}

// openExistingPersonalStore opens the bare repository inside the personal
// store's directory, or returns nil when it does not exist yet.
func openExistingPersonalStore(root *os.Root) (*git.Repository, error) {
	info, err := osroot.LstatNoSymlinks(root, personalStoreRepo)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // nil, nil is "no store yet"
	}
	if err != nil {
		return nil, fmt.Errorf("inspect the personal store: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("the personal store %s is not a directory", filepath.Join(root.Name(), personalStoreRepo))
	}
	repo, err := gitrepo.OpenPath(filepath.Join(root.Name(), personalStoreRepo))
	if err != nil {
		return nil, fmt.Errorf("open the personal store: %w", err)
	}
	return repo, nil
}

// withPersonalStore runs fn on the personal store's bare repository, its
// directory and its push queue. No store runs nothing.
func withPersonalStore(ctx context.Context, fn func(repo *git.Repository, dir string, queue *cpkg.PushQueue) error) error {
	root, err := openPersonalStoreDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the personal store: %w", err)
	}
	defer root.Close()
	repo, err := openExistingPersonalStore(root)
	if err != nil || repo == nil {
		return err
	}
	defer repo.Close()
	queue, err := cpkg.PushQueueForRepo(ctx, repo)
	if err != nil {
		return fmt.Errorf("open the personal store's push queue: %w", err)
	}
	return fn(repo, filepath.Join(root.Name(), personalStoreRepo), queue)
}

// personalStoreUploadBlockedFile holds why the last upload attempt sent
// nothing on purpose (someone other than the owner can read the personal
// repository, or that could not be checked), so `entire doctor`, which does
// not reach the network, can say why sessions wait. Removed once an upload
// attempt proceeds.
const personalStoreUploadBlockedFile = "upload-blocked"

// maxUploadBlockedReason caps the stored reason.
const maxUploadBlockedReason = 1024

// SetPersonalStoreUploadBlocked records reason as why uploads are held back;
// an empty reason clears it. Without a store there is nothing waiting and
// nothing is recorded.
func SetPersonalStoreUploadBlocked(reason string) error {
	root, err := openPersonalStoreDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the personal store: %w", err)
	}
	defer root.Close()
	if reason == "" {
		if err := osroot.RemoveNoSymlinks(root, personalStoreUploadBlockedFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("clear %s: %w", personalStoreUploadBlockedFile, err)
		}
		return nil
	}
	if len(reason) > maxUploadBlockedReason {
		reason = reason[:maxUploadBlockedReason]
	}
	if err := jsonutil.WriteFileAtomicIn(root, personalStoreUploadBlockedFile, []byte(reason), 0o600); err != nil {
		return fmt.Errorf("record %s: %w", personalStoreUploadBlockedFile, err)
	}
	return nil
}

// PersonalStoreUploadBlocked returns the reason SetPersonalStoreUploadBlocked
// recorded, or "".
func PersonalStoreUploadBlocked() (string, error) {
	root, err := openPersonalStoreDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open the personal store: %w", err)
	}
	defer root.Close()
	data, err := osroot.ReadFileNoFollow(root, personalStoreUploadBlockedFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", personalStoreUploadBlockedFile, err)
	}
	return string(data), nil
}
