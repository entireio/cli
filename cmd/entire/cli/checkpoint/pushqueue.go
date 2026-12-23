package checkpoint

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"

	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
)

// Push-discovery queue file names, kept in the git common dir so every worktree
// sharing the object store enqueues into one queue. The git-refs backend cannot
// push every local checkpoint ref at pre-push time (reads fetch refs too, and
// deleting them after push would hurt local workflows), so each write records
// the ref it touched here and pre-push drains + batch-pushes exactly those.
const (
	pushQueueFileName = "entire-checkpoint-push-queue.jsonl"
	pushQueueLockName = "entire-checkpoint-push-queue.lock"
	// pushChunkSizeFileName remembers how many refs one batch push can carry
	// within the flush budget on this machine's link (see ChunkSizeHint).
	pushChunkSizeFileName = "entire-checkpoint-push-chunk-size"
	// sessionRefPushQueueFileName and sessionRefPushQueueLockName are the
	// session ref copies' own queue (SessionRefPushQueueForRepo): a session
	// copy is never a checkpoint, so it must not be listed, counted, replayed
	// or deleted as one.
	sessionRefPushQueueFileName = "entire-session-ref-push-queue.jsonl"
	sessionRefPushQueueLockName = "entire-session-ref-push-queue.lock"
)

// lock opens the common dir's root and takes the queue lock inside it,
// returning the root so the caller's reads and writes use the same handle.
func (q *PushQueue) lock() (*os.Root, func(), error) {
	root, err := q.root()
	if err != nil {
		return nil, nil, fmt.Errorf("open git common dir: %w", err)
	}
	release, err := flock.AcquireIn(root, q.lockName())
	if err != nil {
		return nil, nil, fmt.Errorf("lock push queue: %w", err)
	}
	return root, release, nil
}

// pushQueueEntry is one JSONL record: a checkpoint ref awaiting push.
type pushQueueEntry struct {
	Ref  string `json:"ref"`
	Hash string `json:"hash,omitempty"`
}

// PushQueueEntry identifies one observed generation of a checkpoint ref. Hash
// is zero only for queue records written by older Entire versions.
type PushQueueEntry struct {
	Ref  plumbing.ReferenceName
	Hash plumbing.Hash
}

// PushQueue is a flock-protected JSONL list of checkpoint refs awaiting push,
// stored in the git common dir. Entries are removed only after a confirmed push
// (Remove), so an interrupted or failed push leaves them for the next pre-push.
// Duplicates are tolerated on disk and collapsed by Drain.
type PushQueue struct {
	dir string
	// sessionRefs selects the session ref copies' queue files.
	sessionRefs bool
}

func (q *PushQueue) fileName() string {
	if q.sessionRefs {
		return sessionRefPushQueueFileName
	}
	return pushQueueFileName
}

func (q *PushQueue) lockName() string {
	if q.sessionRefs {
		return sessionRefPushQueueLockName
	}
	return pushQueueLockName
}

// root returns the shared *os.Root over the git common dir the queue lives in.
// Every read, write, lock and rename below is a name inside it.
func (q *PushQueue) root() (*os.Root, error) {
	return gitdir.OpenAt(q.dir) //nolint:wrapcheck // gitdir names the directory; the caller adds the queue context
}

// NewPushQueue returns the push queue rooted at gitCommonDir.
func NewPushQueue(gitCommonDir string) *PushQueue {
	return &PushQueue{dir: gitCommonDir}
}

// SessionRefPushQueueForRepo returns repo's queue of session ref copies
// waiting to push: the same format and locking as the checkpoint queue, in
// files of its own.
func SessionRefPushQueueForRepo(_ context.Context, repo *git.Repository) (*PushQueue, error) {
	_, dir, err := repositoryDirs(repo)
	if err != nil {
		return nil, fmt.Errorf("resolve git common dir for the session ref push queue: %w", err)
	}
	return &PushQueue{dir: dir, sessionRefs: true}, nil
}

// PushQueueForRepo resolves the git common dir for repo and returns its queue.
func PushQueueForRepo(_ context.Context, repo *git.Repository) (*PushQueue, error) {
	_, dir, err := repositoryDirs(repo)
	if err != nil {
		return nil, fmt.Errorf("resolve git common dir for push queue: %w", err)
	}
	return NewPushQueue(dir), nil
}

// EnqueueEntry appends an observed ref generation. A later generation of the
// same ref supersedes it when the queue is read, while exact-generation removal
// cannot erase the later entry. It is safe to enqueue a ref already present (or
// already pushed): reads collapse duplicates and the batch push is idempotent.
// The append takes the lock so concurrent writers never interleave a partial
// line.
func (q *PushQueue) EnqueueEntry(entry PushQueueEntry) error {
	root, release, err := q.lock()
	if err != nil {
		return err
	}
	defer release()
	return q.appendEntryLocked(root, entry)
}

// EnqueueRef records the ref's current observed generation. When the ref
// cannot be resolved it still queues the ref, with no generation: a ref that
// misses the queue is never pushed, while a generation-less entry is the legacy
// form delivery already re-resolves (and prunes if the ref is gone).
//
// The ref is read while the lock is held, so records land in the order their
// tips were read. A tip read before the lock could otherwise be appended after a
// newer generation's record and, as the latest line, hide that generation.
func (q *PushQueue) EnqueueRef(repo *git.Repository, refName plumbing.ReferenceName) error {
	root, release, err := q.lock()
	if err != nil {
		return err
	}
	defer release()

	entry := PushQueueEntry{Ref: refName}
	if ref, err := repo.Reference(refName, true); err == nil {
		entry.Hash = ref.Hash()
	}
	return q.appendEntryLocked(root, entry)
}

// EnqueueRefs queues every ref in refNames as one change: each tip is read
// under the lock, as EnqueueRef does, and the queue file is rewritten
// atomically, so a failure leaves the queue as it was rather than holding
// some of the refs. A ref that cannot be resolved is queued without a
// generation, as EnqueueRef does.
func (q *PushQueue) EnqueueRefs(repo *git.Repository, refNames []plumbing.ReferenceName) error {
	if len(refNames) == 0 {
		return nil
	}
	root, release, err := q.lock()
	if err != nil {
		return err
	}
	defer release()

	entries, _, err := q.readEntriesLocked(root)
	if err != nil {
		return err
	}
	for _, refName := range refNames {
		entry := PushQueueEntry{Ref: refName}
		if ref, err := repo.Reference(refName, true); err == nil {
			entry.Hash = ref.Hash()
		}
		entries = append(entries, entry)
	}
	return q.rewriteEntriesLocked(root, entries)
}

// appendEntryLocked appends one record. The caller must hold the lock.
func (q *PushQueue) appendEntryLocked(root *os.Root, entry PushQueueEntry) error {
	diskEntry := pushQueueEntry{Ref: entry.Ref.String()}
	if !entry.Hash.IsZero() {
		diskEntry.Hash = entry.Hash.String()
	}
	line, err := json.Marshal(diskEntry)
	if err != nil {
		return fmt.Errorf("encode push queue entry: %w", err)
	}
	f, err := root.OpenFile(q.fileName(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open push queue: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("append push queue entry: %w", err)
	}
	return nil
}

// Drain returns the de-duplicated refs currently queued, in first-seen order. It
// does NOT remove them; call Remove after a confirmed push so a failed push
// retries next time. A missing queue file yields no refs.
//
// It compacts the file in place: when the on-disk queue held redundant lines
// (duplicate enqueues of the same ref, or malformed/blank lines), Drain rewrites
// it to the de-duplicated set. Enqueuing only ever appends, so without this the
// file would grow unboundedly between the Removes that are otherwise the sole
// compaction point (e.g. a long-lived session that keeps re-enqueuing the same
// checkpoint ref but never pushes).
func (q *PushQueue) Drain() ([]plumbing.ReferenceName, error) {
	entries, err := q.DrainEntries()
	return pushQueueRefs(entries), err
}

// DrainEntries returns the latest observed generation of every queued ref in
// first-seen ref order. It compacts redundant, superseded, and malformed lines.
func (q *PushQueue) DrainEntries() ([]PushQueueEntry, error) {
	root, release, err := q.lock()
	if err != nil {
		return nil, err
	}
	defer release()

	entries, rawLines, err := q.readEntriesLocked(root)
	if err != nil {
		return nil, err
	}
	if rawLines > len(entries) {
		if err := q.rewriteEntriesLocked(root, entries); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// Peek returns the de-duplicated refs currently queued, in first-seen order,
// without mutating the queue file. Read-only counterpart to Drain (which
// compacts redundant lines in place) — for counters/status displays that must
// observe the queue without owning a push. A missing queue file yields no refs.
func (q *PushQueue) Peek() ([]plumbing.ReferenceName, error) {
	entries, err := q.PeekEntries()
	return pushQueueRefs(entries), err
}

// PeekEntries is the read-only counterpart to DrainEntries.
func (q *PushQueue) PeekEntries() ([]PushQueueEntry, error) {
	root, release, err := q.lock()
	if err != nil {
		return nil, err
	}
	defer release()

	entries, _, err := q.readEntriesLocked(root)
	return entries, err
}

// Remove deletes the given refs from the queue, preserving any entries appended
// after a Drain (e.g. a write that landed during the push). Called after a
// confirmed push.
func (q *PushQueue) Remove(refs []plumbing.ReferenceName) error {
	if len(refs) == 0 {
		return nil
	}
	root, release, err := q.lock()
	if err != nil {
		return err
	}
	defer release()

	current, _, err := q.readEntriesLocked(root)
	if err != nil {
		return err
	}
	removed := make(map[string]struct{}, len(refs))
	for _, r := range refs {
		removed[r.String()] = struct{}{}
	}
	kept := make([]PushQueueEntry, 0, len(current))
	for _, entry := range current {
		if _, drop := removed[entry.Ref.String()]; drop {
			continue
		}
		kept = append(kept, entry)
	}
	return q.rewriteEntriesLocked(root, kept)
}

// RemoveEntries removes only exact ref generations. A newer generation of the
// same ref therefore survives cleanup for a push that delivered an older one.
func (q *PushQueue) RemoveEntries(entries []PushQueueEntry) error {
	if len(entries) == 0 {
		return nil
	}
	root, release, err := q.lock()
	if err != nil {
		return err
	}
	defer release()

	current, _, err := q.readEntriesLocked(root)
	if err != nil {
		return err
	}
	removed := make(map[PushQueueEntry]struct{}, len(entries))
	for _, entry := range entries {
		removed[entry] = struct{}{}
	}
	kept := make([]PushQueueEntry, 0, len(current))
	for _, entry := range current {
		if _, drop := removed[entry]; drop {
			continue
		}
		kept = append(kept, entry)
	}
	return q.rewriteEntriesLocked(root, kept)
}

// Rotate moves the given queue entries to the back of the queue, keeping the
// relative order within both the moved and the untouched group. Entries match
// by exact generation (ref and hash), so a newer generation of the same ref
// enqueued meanwhile keeps its place. Entries not currently queued are ignored,
// and entries appended after a Drain keep their place ahead of the rotated ones.
//
// This is what keeps a bounded flush fair. The queue is drained in first-seen
// order and a flush that stops early leaves the rest for the next push, so
// without rotation a prefix of refs that always fails — five checkpoints blocked
// by secret scanning, say — is retried in the same order on every push and the
// healthy refs behind them are never reached at all. Rotating the failures to
// the back guarantees every queued ref eventually gets an attempt.
//
// One lock for the whole reorder, rather than a removal followed by re-enqueuing: that
// pair leaves a window where the refs are in neither the queue nor the remote,
// and a crash inside it drops them.
func (q *PushQueue) Rotate(entries []PushQueueEntry) error {
	if len(entries) == 0 {
		return nil
	}
	root, release, err := q.lock()
	if err != nil {
		return err
	}
	defer release()

	current, _, err := q.readEntriesLocked(root)
	if err != nil {
		return err
	}
	rotating := make(map[PushQueueEntry]struct{}, len(entries))
	for _, entry := range entries {
		rotating[entry] = struct{}{}
	}
	kept := make([]PushQueueEntry, 0, len(current))
	moved := make([]PushQueueEntry, 0, len(entries))
	for _, entry := range current {
		if _, rotate := rotating[entry]; rotate {
			moved = append(moved, entry)
			continue
		}
		kept = append(kept, entry)
	}
	if len(moved) == 0 {
		return nil
	}
	return q.rewriteEntriesLocked(root, append(kept, moved...))
}

// rewriteEntriesLocked replaces the queue file with exactly entries (de-duplicated, one
// line each), or removes the file when refs is empty so a clean repo has no
// stray queue. The caller must hold the lock. The write is atomic (temp file +
// rename) so a concurrent reader never sees a half-written queue.
func (q *PushQueue) rewriteEntriesLocked(root *os.Root, entries []PushQueueEntry) error {
	if len(entries) == 0 {
		if err := root.Remove(q.fileName()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove empty push queue: %w", err)
		}
		return nil
	}
	var buf bytes.Buffer
	for _, entry := range entries {
		diskEntry := pushQueueEntry{Ref: entry.Ref.String()}
		if !entry.Hash.IsZero() {
			diskEntry.Hash = entry.Hash.String()
		}
		line, err := json.Marshal(diskEntry)
		if err != nil {
			return fmt.Errorf("encode push queue entry: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := writeQueueAtomic(root, q.fileName(), buf.Bytes()); err != nil {
		return fmt.Errorf("rewrite push queue: %w", err)
	}
	return nil
}

// readEntriesLocked parses the queue file into de-duplicated entries, preserving first-seen
// order. The caller must hold the lock. Malformed lines are skipped rather than
// failing the whole drain — a single bad record must not strand every queued ref.
//
// rawLines is the number of non-empty lines seen (including duplicates and
// malformed records), so callers can detect when the file holds more than the
// de-duplicated set and is worth compacting: rawLines > len(refs) exactly when
// there were redundant lines.
func (q *PushQueue) readEntriesLocked(root *os.Root) (entries []PushQueueEntry, rawLines int, err error) {
	f, err := root.Open(q.fileName())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("open push queue: %w", err)
	}
	defer f.Close()

	seen := make(map[string]int)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		rawLines++
		var entry pushQueueEntry
		if err := json.Unmarshal(line, &entry); err != nil || entry.Ref == "" {
			continue
		}
		parsed := PushQueueEntry{Ref: plumbing.ReferenceName(entry.Ref)}
		// A corrupt generation keeps the ref, generation-less: dropping the line
		// would compact it away, and the queue is the only push discovery.
		if plumbing.IsHash(entry.Hash) {
			parsed.Hash = plumbing.NewHash(entry.Hash)
		}
		if idx, dup := seen[entry.Ref]; dup {
			entries[idx] = parsed
			continue
		}
		seen[entry.Ref] = len(entries)
		entries = append(entries, parsed)
	}
	if err := scanner.Err(); err != nil {
		return nil, 0, fmt.Errorf("read push queue: %w", err)
	}
	return entries, rawLines, nil
}

func pushQueueRefs(entries []PushQueueEntry) []plumbing.ReferenceName {
	refs := make([]plumbing.ReferenceName, 0, len(entries))
	for _, entry := range entries {
		refs = append(refs, entry.Ref)
	}
	return refs
}

// writeQueueAtomic writes data to a temp file inside root and renames it over
// the queue file, so a reader (under the lock) never sees a half-written queue.
func writeQueueAtomic(root *os.Root, name string, data []byte) error {
	tmp, tmpName, err := jsonutil.CreateTempIn(root, name)
	if err != nil {
		return fmt.Errorf("create temp push queue: %w", err)
	}
	defer root.Remove(tmpName) //nolint:errcheck // best-effort cleanup; a successful rename already consumed it
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp push queue: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp push queue: %w", err)
	}
	if err := root.Rename(tmpName, name); err != nil {
		return fmt.Errorf("rename temp push queue: %w", err)
	}
	return nil
}

// ChunkSizeHint returns the remembered batch-push chunk size, clamped to
// [1, maxSize], or maxSize when none is remembered or it cannot be read.
func (q *PushQueue) ChunkSizeHint(maxSize int) int {
	root, err := q.root()
	if err != nil {
		return maxSize
	}
	data, err := root.ReadFile(pushChunkSizeFileName)
	if err != nil {
		return maxSize
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 1 || n > maxSize {
		return maxSize
	}
	return n
}

// SetChunkSizeHint remembers n as the batch-push chunk size. Best-effort: a
// failure only means the next flush starts from the default again.
func (q *PushQueue) SetChunkSizeHint(n int) error {
	root, err := q.root()
	if err != nil {
		return fmt.Errorf("open git common dir: %w", err)
	}
	if err := jsonutil.WriteFileAtomicIn(root, pushChunkSizeFileName, []byte(strconv.Itoa(n)+"\n"), 0o600); err != nil {
		return fmt.Errorf("write push chunk size: %w", err)
	}
	return nil
}
