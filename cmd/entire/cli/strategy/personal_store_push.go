package strategy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
)

// Uploading the personal checkpoint store. Each personal checkpoint is queued
// in the bare repository's own push queue when it is written; the drain sends
// the queue to the Entire repository named by the user-level personal_store
// setting, through the same flush the git-refs pre-push uses (chunked
// fast-forward-only batches, per-ref fetch+replay recovery, never a force).
// Unset, the queue just accumulates.

// personalStorePushLock serializes drains: a second one finding it held exits,
// leaving the refs to the drain already running (which re-reads the queue
// before it stops) or to the next trigger.
const personalStorePushLock = ".push.lock"

// maxPersonalStoreDrainPasses bounds how often one drain re-reads the queue
// for refs queued while it was pushing.
const maxPersonalStoreDrainPasses = 3

// ErrPersonalStoreDrainBusy reports that another drain holds the lock.
var ErrPersonalStoreDrainBusy = errors.New("another upload of the personal checkpoint store is running")

// PersonalStorePushResult is what one drain did.
type PersonalStorePushResult struct {
	// Pushed counts the refs that reached the remote.
	Pushed int
	// Failed counts the refs that stay queued after a failure.
	Failed int
}

// PushPersonalStore drains the personal store's push queue to target, the
// personal repository's entire:// URL; display names it in progress output.
// No store is nothing to push. It never pushes from, or reads refs of, the
// repository the process happens to run in: every git command runs in the
// store's own directory.
func PushPersonalStore(ctx context.Context, target, display string) (PersonalStorePushResult, error) {
	var res PersonalStorePushResult
	if target == "" {
		return res, errors.New("no personal repository URL")
	}
	root, err := openPersonalStoreDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("open the personal checkpoint store: %w", err)
	}
	defer root.Close()
	release, err := flock.TryAcquireIn(root, personalStorePushLock)
	if errors.Is(err, flock.ErrLocked) {
		return res, ErrPersonalStoreDrainBusy
	}
	if err != nil {
		return res, fmt.Errorf("lock the personal checkpoint store for upload: %w", err)
	}
	defer release()

	repo, err := openExistingPersonalStore(root)
	if err != nil || repo == nil {
		return res, err
	}
	defer repo.Close()

	ps := pushSettings{
		checkpointURL:              target,
		checkpointRepo:             display,
		checkpointRemoteConfigured: true,
		primaryIsRefs:              true,
		unfilteredFetch:            true,
	}
	return drainPersonalStorePasses(func() (checkpointFlushResult, error) {
		return flushCheckpointRefsWith(ctx, repo, ps, checkpointRefSelection{}, batchUnbounded)
	})
}

// drainPersonalStorePasses runs flush until a pass pushes nothing, a ref
// fails, or maxPersonalStoreDrainPasses is reached: each further pass picks
// up refs queued while the previous one pushed. A failure stops the drain;
// the failed refs stay queued for the next one.
func drainPersonalStorePasses(flush func() (checkpointFlushResult, error)) (PersonalStorePushResult, error) {
	var res PersonalStorePushResult
	for range maxPersonalStoreDrainPasses {
		result, err := flush()
		res.Pushed += len(result.pushed)
		res.Failed = len(result.failed)
		if err != nil {
			return res, err
		}
		if len(result.pushed) == 0 || len(result.failed) > 0 {
			return res, nil
		}
	}
	return res, nil
}

// DropQueuedPersonalCheckpoints empties the personal store's push queue, so
// the checkpoints already written stay local only (`personal-repo set
// --no-backfill`); checkpoints written, or rewritten, afterwards are queued
// as usual. It waits for a running upload to finish first, so none sends the
// entries it drops. Returns how many checkpoints were dropped.
func DropQueuedPersonalCheckpoints(ctx context.Context) (int, error) {
	root, err := openPersonalStoreDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open the personal checkpoint store: %w", err)
	}
	defer root.Close()
	release, err := flock.AcquireContextIn(ctx, root, personalStorePushLock)
	if err != nil {
		return 0, fmt.Errorf("wait for the personal checkpoint upload lock: %w", err)
	}
	defer release()
	repo, err := openExistingPersonalStore(root)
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
	// Exact generations only: a checkpoint rewritten meanwhile is newer than
	// what --no-backfill leaves behind, and stays queued.
	if err := queue.RemoveEntries(entries); err != nil {
		return 0, fmt.Errorf("empty the personal store's push queue: %w", err)
	}
	seen := make(map[plumbing.ReferenceName]struct{}, len(entries))
	for _, e := range entries {
		seen[e.Ref] = struct{}{}
	}
	return len(seen), nil
}

// openExistingPersonalStore opens the bare repository inside the personal
// store's directory, or returns nil when it does not exist yet.
func openExistingPersonalStore(root *os.Root) (*git.Repository, error) {
	info, err := osroot.LstatNoSymlinks(root, personalStoreRepo)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // nil, nil is "no store yet"
	}
	if err != nil {
		return nil, fmt.Errorf("inspect the personal checkpoint store: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("the personal checkpoint store %s is not a directory", filepath.Join(root.Name(), personalStoreRepo))
	}
	repo, err := gitrepo.OpenPath(filepath.Join(root.Name(), personalStoreRepo))
	if err != nil {
		return nil, fmt.Errorf("open the personal checkpoint store: %w", err)
	}
	return repo, nil
}

// withPersonalStore runs fn on the personal store's bare repository and its
// push queue. No store runs nothing.
func withPersonalStore(ctx context.Context, fn func(repo *git.Repository, queue *cpkg.PushQueue) error) error {
	root, err := openPersonalStoreDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the personal checkpoint store: %w", err)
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
	return fn(repo, queue)
}

// QueuePersonalCheckpoints queues every checkpoint in the personal store for
// upload and returns how many it queued: the checkpoints written before a
// personal repository was set are sent with the next drain. Queueing a ref
// already queued is harmless; the queue keeps its latest generation.
func QueuePersonalCheckpoints(ctx context.Context) (int, error) {
	queued := 0
	err := withPersonalStore(ctx, func(repo *git.Repository, queue *cpkg.PushQueue) error {
		refs, _, err := listLocalCheckpointRefs(ctx, repo)
		if err != nil {
			return fmt.Errorf("list the personal checkpoints: %w", err)
		}
		for name, hash := range refs {
			if err := queue.EnqueueEntry(cpkg.PushQueueEntry{Ref: name, Hash: hash}); err != nil {
				return fmt.Errorf("queue %s: %w", name, err)
			}
			queued++
		}
		return nil
	})
	return queued, err
}

// PersonalStoreUnpushed counts the personal checkpoints waiting to upload.
func PersonalStoreUnpushed(ctx context.Context) (int, error) {
	count := 0
	err := withPersonalStore(ctx, func(_ *git.Repository, queue *cpkg.PushQueue) error {
		entries, err := queue.PeekEntries()
		if err != nil {
			return fmt.Errorf("read the personal store's push queue: %w", err)
		}
		seen := make(map[plumbing.ReferenceName]struct{}, len(entries))
		for _, e := range entries {
			seen[e.Ref] = struct{}{}
		}
		count = len(seen)
		return nil
	})
	return count, err
}

// personalStoreUploadBlockedFile holds why the last upload attempt sent
// nothing on purpose (the personal repository became shared, or could not be
// resolved), so `entire doctor`, which does not reach the network, can say why
// checkpoints wait. Removed once an upload attempt proceeds.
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
		return fmt.Errorf("open the personal checkpoint store: %w", err)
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
		return "", fmt.Errorf("open the personal checkpoint store: %w", err)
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
