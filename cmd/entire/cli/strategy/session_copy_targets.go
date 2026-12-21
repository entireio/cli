package strategy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
)

// Session copy targets. A session started outside any repository that
// commits in a repository B makes B a target: from then on each turn end and
// the session end also write the session's ref into B (session_copy.go). The
// targets of a session are kept in one file per session in the personal
// store's directory, not in the homeless pointer, which is collected at
// session end and after 30 days while a resumed session keeps writing:
//
//	<data>/personal/targets/<sha256 of the session key>.json
//
// The file name is the hash in the session ref's name, so a queued ref leads
// straight to its targets. Every change runs under one lock,
// personal/locks/targets.lock. The copy child trusts no repository path from
// its argv: it writes only to a target listed here as active.

// sessionCopyTargetsDir holds the targets files inside personalStoreDir.
const sessionCopyTargetsDir = "targets"

// sessionCopyTargetsLock serializes every change to a targets file.
const sessionCopyTargetsLock = "targets.lock"

// sessionCopyTargetsLockTimeout bounds a wait for the targets lock: a commit
// hook waits on it.
const sessionCopyTargetsLockTimeout = 2 * time.Second

// maxSessionCopyTargets bounds the repositories one session is copied to;
// beyond it a commit gets its marker only. It bounds each turn end's fan-out.
const maxSessionCopyTargets = 16

// maxSessionCopyTargetFiles bounds how many targets files a scan reads.
const maxSessionCopyTargetFiles = 512

// sessionCopyTargetsMaxAge is how long a targets file outlives its last
// change: a session idle that long is collected.
const sessionCopyTargetsMaxAge = 30 * 24 * time.Hour

// maxSessionCopyRejections is how many rejections in a row, of pushes of one
// target's ref, stop the target.
const maxSessionCopyRejections = 3

// sessionCopyState is a target's state.
type sessionCopyState string

const (
	// copyActive: the session is copied to the repository and pushed.
	copyActive sessionCopyState = "active"
	// copySkippedBranchBackend: the repository stores checkpoints on the
	// git-branch backend, which pushes no refs/entire/* refs.
	copySkippedBranchBackend sessionCopyState = "skipped_branch_backend"
	// copySkippedCheckpointRemote: the repository's checkpoints go to a
	// dedicated checkpoint_remote, which copies do not support yet.
	copySkippedCheckpointRemote sessionCopyState = "skipped_checkpoint_remote"
	// copySharedDestination: another target of the session pushes to the
	// same destination and owns the copy there (DestOwner).
	copySharedDestination sessionCopyState = "shared_destination"
	// copyDestChanged: the repository's checkpoint destination changed after
	// the link; nothing is pushed until a new commit links it again.
	copyDestChanged sessionCopyState = "dest_changed"
	// copyRejected: the remote refused the ref maxSessionCopyRejections
	// times in a row.
	copyRejected sessionCopyState = "rejected"
	// copyDropped: the repository is gone or no longer qualifies.
	copyDropped sessionCopyState = "dropped"
)

// sessionCopyTarget is one repository a session is copied to.
type sessionCopyTarget struct {
	// CommonDir is the repository's identity: its git common directory,
	// symlinks resolved.
	CommonDir string `json:"common_dir"`
	// Worktrees are the worktrees the session committed from; any one that
	// still exists opens the repository.
	Worktrees []string `json:"worktrees_seen"`
	// Dest is the checkpoint destination's key (sessionCopyDestKey) at link
	// time; a push to another destination pushes nothing.
	Dest  string           `json:"dest"`
	State sessionCopyState `json:"state"`
	// Reason says why a target that is not active stopped, for status.
	Reason string `json:"reason,omitempty"`
	// DestOwner is the target that owns the copy in a shared destination.
	DestOwner string `json:"dest_owner,omitempty"`
	// LinkedAt is the first link's time: the copy starts with the session
	// as it stood before it (FirstLine).
	LinkedAt     time.Time `json:"linked_at"`
	LastCommitAt time.Time `json:"last_commit_at"`
	// FirstCheckpoint is the first marker checkpoint written for the link.
	FirstCheckpoint string `json:"first_checkpoint,omitempty"`
	// FirstLine is the transcript line the copy starts at; nil until the
	// first copy resolves it from the personal store's history.
	FirstLine *int `json:"first_line,omitempty"`
	// Writer is this target's writer ID, the Entire-Writer trailer of every
	// commit of the copy.
	Writer string `json:"writer"`
	// PushedTip is the last commit the remote confirmed.
	PushedTip string `json:"pushed_tip,omitempty"`
	// Rejections counts the remote's rejections in a row.
	Rejections int `json:"rejections,omitempty"`
	// Warned records that the skip was reported on a push.
	Warned bool `json:"warned,omitempty"`
}

// sessionCopyTargets is one session's targets file.
type sessionCopyTargets struct {
	// KeySHA is the hex sha256 of the session key: the file's name.
	KeySHA    string              `json:"key_sha"`
	Agent     types.AgentName     `json:"agent"`
	SessionID string              `json:"session_id"`
	UpdatedAt time.Time           `json:"updated_at"`
	Targets   []sessionCopyTarget `json:"targets"`
}

// target returns the target whose common directory is commonDir.
func (f *sessionCopyTargets) target(commonDir string) *sessionCopyTarget {
	for i := range f.Targets {
		if f.Targets[i].CommonDir == commonDir {
			return &f.Targets[i]
		}
	}
	return nil
}

// ownsWriter reports whether writer is one of this session's writer IDs.
func (f *sessionCopyTargets) ownsWriter(writer string) bool {
	if writer == "" {
		return false
	}
	return slices.ContainsFunc(f.Targets, func(t sessionCopyTarget) bool { return t.Writer == writer })
}

// sessionKeySHA is the hex sha256 of a session key: the hash in its ref name
// and the name of its targets file.
func sessionKeySHA(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// keySHAOfSessionRef returns the key hash in a session ref's name.
func keySHAOfSessionRef(ref string) (string, bool) {
	parts := strings.Split(strings.TrimPrefix(ref, "refs/entire/sessions/"), "/")
	if len(parts) != 3 || len(parts[1]) != sha256.Size*2 {
		return "", false
	}
	return parts[1], true
}

func targetsFileName(keySHA string) string {
	return keySHA + ".json"
}

// newWriterID mints a random writer ID.
func newWriterID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("mint a writer ID: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// openSessionCopyTargetsDir opens personal/targets, creating it (0700) when
// create is set.
func openSessionCopyTargetsDir(create bool) (*os.Root, error) {
	root, err := openPersonalStoreDir(create)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if create {
		if err := osroot.MkdirAllNoSymlink(root, sessionCopyTargetsDir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", sessionCopyTargetsDir, err)
		}
	}
	return osroot.OpenChild(root, sessionCopyTargetsDir) //nolint:wrapcheck // callers classify IsNotExist
}

// updateSessionCopyTargets runs fn on keySHA's targets file under the
// targets lock and writes it back when fn reports a change. A missing file
// is an empty one.
func updateSessionCopyTargets(ctx context.Context, keySHA string, fn func(*sessionCopyTargets) (bool, error)) error {
	locks, err := openPersonalLocks()
	if err != nil {
		return err
	}
	defer locks.Close()
	waitCtx, cancel := context.WithTimeout(ctx, sessionCopyTargetsLockTimeout)
	defer cancel()
	release, err := flock.AcquireContextIn(waitCtx, locks, sessionCopyTargetsLock)
	if err != nil {
		return fmt.Errorf("lock the session copy targets: %w", err)
	}
	defer release()
	root, err := openSessionCopyTargetsDir(true)
	if err != nil {
		return err
	}
	defer root.Close()
	f, _, err := readSessionCopyTargetsIn(root, keySHA)
	if err != nil {
		return err
	}
	f.KeySHA = keySHA
	changed, err := fn(&f)
	if err != nil || !changed {
		return err
	}
	f.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the session copy targets: %w", err)
	}
	if err := jsonutil.WriteFileAtomicIn(root, targetsFileName(keySHA), data, 0o600); err != nil {
		return fmt.Errorf("write the session copy targets: %w", err)
	}
	return nil
}

// readSessionCopyTargets reads keySHA's targets file without the lock: a
// reader sees the last complete write. ok is false when there is none.
func readSessionCopyTargets(keySHA string) (sessionCopyTargets, bool, error) {
	root, err := openSessionCopyTargetsDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return sessionCopyTargets{}, false, nil
	}
	if err != nil {
		return sessionCopyTargets{}, false, err
	}
	defer root.Close()
	return readSessionCopyTargetsIn(root, keySHA)
}

func readSessionCopyTargetsIn(root *os.Root, keySHA string) (sessionCopyTargets, bool, error) {
	data, err := osroot.ReadFileNoFollow(root, targetsFileName(keySHA))
	if errors.Is(err, fs.ErrNotExist) {
		return sessionCopyTargets{}, false, nil
	}
	if err != nil {
		return sessionCopyTargets{}, false, fmt.Errorf("read the session copy targets: %w", err)
	}
	var f sessionCopyTargets
	if err := json.Unmarshal(data, &f); err != nil {
		return sessionCopyTargets{}, false, fmt.Errorf("decode the session copy targets: %w", err)
	}
	if f.KeySHA != keySHA {
		return sessionCopyTargets{}, false, fmt.Errorf("session copy targets file %s names another session", targetsFileName(keySHA))
	}
	return f, true, nil
}

// sessionCopyTargetsFor returns every targets file that lists commonDir,
// reading at most maxSessionCopyTargetFiles files.
func sessionCopyTargetsFor(commonDir string) []sessionCopyTargets {
	root, err := openSessionCopyTargetsDir(false)
	if err != nil {
		return nil
	}
	defer root.Close()
	var found []sessionCopyTargets
	for _, name := range firstDirNames(root, maxSessionCopyTargetFiles) {
		keySHA, ok := strings.CutSuffix(name, ".json")
		if !ok {
			continue
		}
		f, ok, err := readSessionCopyTargetsIn(root, keySHA)
		if err != nil || !ok || f.target(commonDir) == nil {
			continue
		}
		found = append(found, f)
	}
	return found
}

// gcSessionCopyTargets removes targets files unchanged for
// sessionCopyTargetsMaxAge. Best effort.
func gcSessionCopyTargets(ctx context.Context, now time.Time) {
	root, err := openSessionCopyTargetsDir(false)
	if err != nil {
		return
	}
	defer root.Close()
	for _, name := range firstDirNames(root, maxSessionCopyTargetFiles) {
		keySHA, ok := strings.CutSuffix(name, ".json")
		if !ok {
			continue
		}
		f, ok, err := readSessionCopyTargetsIn(root, keySHA)
		if err != nil || !ok || now.Sub(f.UpdatedAt) < sessionCopyTargetsMaxAge {
			continue
		}
		_ = updateSessionCopyTargets(ctx, keySHA, func(cur *sessionCopyTargets) (bool, error) { //nolint:errcheck // best effort
			if now.Sub(cur.UpdatedAt) >= sessionCopyTargetsMaxAge {
				_ = osroot.RemoveNoSymlinks(root, name) //nolint:errcheck // best effort
			}
			return false, nil
		})
	}
}

// firstDirNames returns at most limit entry names of root itself, listed in
// batches so no full listing is materialized. Each file is later read with
// ReadFileNoFollow, so a symlinked entry is skipped there.
func firstDirNames(root *os.Root, limit int) []string {
	dir, err := root.Open(".")
	if err != nil {
		return nil
	}
	defer dir.Close()
	names := make([]string, 0, min(limit, crossRepoGCMaxFiles))
	for len(names) < limit {
		batch, err := dir.ReadDir(min(limit-len(names), crossRepoGCMaxFiles))
		for _, entry := range batch {
			names = append(names, entry.Name())
		}
		if err != nil || len(batch) == 0 {
			break
		}
	}
	return names
}
