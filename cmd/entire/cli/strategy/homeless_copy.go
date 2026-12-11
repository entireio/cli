package strategy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/transcript/imageextract"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/go-git/go-git/v6"
)

// The personal checkpoint store. A session started outside any repository has
// nowhere to keep its transcript: its markers in the repositories it committed
// to carry none. So at each marker the post-commit hook starts a detached
// child that writes a standard committed checkpoint, under the marker's
// checkpoint ID, to a bare repository under the per-user data directory:
// <data>/personal/checkpoints.git. The checkpoint holds the session's
// transcript up to that commit, redacted with the repository-independent rule
// set (the built-ins plus user_redaction.all). Each write is queued in the
// store's own push queue; nothing pushes it yet. `entire clean --all` removes
// the store.
//
// Why a child process: the redact package holds one configuration per
// process, and the committing process's is the repository's, which must
// neither apply to the transcript nor be switched away from. A per-call
// redaction API would let this run in-process.
//
// The content pipeline is condensation's, not a copy of it: the same sanitize
// (checkpoint.SanitizeTranscriptForAgentType), image drop
// (imageextract.DropImages) and redaction (redactSessionJSONLBytes, through
// the store's incremental prefix cache) helpers, and the same git-refs store.

// personalStoreDir is the personal store's directory under the data root. The
// detached child runs here: outside the bare repository, so no repository's
// redaction rules apply to it.
const personalStoreDir = "personal"

// personalStoreRepo names the bare repository inside personalStoreDir.
const personalStoreRepo = "checkpoints.git"

// homelessCopyLogCap caps an error message the child logs.
const homelessCopyLogCap = 4 << 10

// HomelessCopyRequest is what the detached child needs to write one marker's
// checkpoint to the personal store (WriteHomelessCopy).
type HomelessCopyRequest struct {
	SessionID      string
	Agent          types.AgentType
	TranscriptPath string
	CheckpointID   id.CheckpointID
	// Dir is the personal store's directory, created; the child runs there.
	Dir string
}

// homelessCopySpawner starts the detached child for a request. The cli
// package owns the command and registers it; see SetHomelessCopySpawner.
var homelessCopySpawner func(ctx context.Context, req HomelessCopyRequest)

// SetHomelessCopySpawner registers the function post-commit calls to start
// the detached child that writes a homeless session's personal checkpoint.
// Unset, nothing is written.
func SetHomelessCopySpawner(fn func(ctx context.Context, req HomelessCopyRequest)) {
	homelessCopySpawner = fn
}

// writeHomelessLocalCopy starts the detached child that writes src's
// transcript to the personal store as checkpoint cpID. Best effort and
// non-blocking: the child logs its own errors to the user cache log.
func writeHomelessLocalCopy(ctx context.Context, src *crossRepoSource, cpID id.CheckpointID) {
	if err := startHomelessCopy(ctx, src, cpID); err != nil {
		logging.Debug(logging.WithComponent(ctx, "cross-repo"), "no personal checkpoint started",
			slog.String("session_id", src.SessionID), slog.String("checkpoint_id", cpID.String()),
			slog.String("error", err.Error()))
	}
}

func startHomelessCopy(ctx context.Context, src *crossRepoSource, cpID id.CheckpointID) error {
	spawn := homelessCopySpawner
	if spawn == nil {
		return errors.New("no copy command registered")
	}
	if src.TranscriptPath == "" {
		return errors.New("no transcript recorded")
	}
	root, err := openPersonalStoreDir(true)
	if err != nil {
		return err
	}
	dir := root.Name()
	_ = root.Close()
	spawn(ctx, HomelessCopyRequest{
		SessionID: src.SessionID, Agent: src.Agent, TranscriptPath: src.TranscriptPath, CheckpointID: cpID, Dir: dir,
	})
	return nil
}

// HomelessCopyLogError truncates err's message to the cap the child logs.
func HomelessCopyLogError(err error) string {
	msg := err.Error()
	if len(msg) > homelessCopyLogCap {
		msg = msg[:homelessCopyLogCap] + "…(truncated)"
	}
	return msg
}

// ErrHomelessCopiesInRepo reports that the personal store's directory is
// inside a git repository, whose redaction rules would apply to a process
// there.
var ErrHomelessCopiesInRepo = errors.New("inside a git repository")

// HomelessCopiesRefusal reports why the child would refuse to write: a
// repository selector in its environment, or the personal store's directory
// (the data directory when that does not exist yet) inside a git repository.
// Nil means it can write.
func HomelessCopiesRefusal(ctx context.Context) error {
	if len(gitrepo.EnvWithoutRepoOverrides()) != len(os.Environ()) {
		return errors.New("a git repository selector (GIT_DIR or similar) is set")
	}
	dir, err := personalStorePath()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	if out, err := cmd.Output(); err == nil {
		return fmt.Errorf("%s is %w (%s)", dir, ErrHomelessCopiesInRepo, strings.TrimSpace(string(out)))
	}
	return nil
}

// personalStorePath is the personal store's directory, or the nearest
// existing ancestor the store would be created under.
func personalStorePath() (string, error) {
	root, err := openPersonalStoreDir(false)
	if err == nil {
		defer root.Close()
		return root.Name(), nil
	}
	dir, derr := userdirs.DataDirChecked()
	if derr != nil {
		return "", derr //nolint:wrapcheck // userdirs names the override
	}
	if _, serr := os.Stat(dir); serr == nil {
		return dir, nil
	}
	// No data directory yet: check where it would be created.
	return filepath.Dir(dir), nil
}

// WriteHomelessCopy is the detached child's work: it redacts the transcript,
// with the redact package as configured (the caller has configured the
// repository-independent set and checked it loaded), and writes it to the
// personal store as checkpoint cpID, session sessionID. A failure writes
// nothing; a rerun for the same marker rewrites the same checkpoint.
func WriteHomelessCopy(ctx context.Context, sessionID string, agentType types.AgentType, transcriptPath string, cpID id.CheckpointID) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return err //nolint:wrapcheck // names the session ID
	}
	raw, err := agent.ReadTranscriptFile(transcriptPath)
	if err != nil {
		return fmt.Errorf("read the transcript: %w", err)
	}
	// Copy whole lines only: the agent may be writing the last one. A
	// transcript with no newline at all is one document, copied whole.
	if upTo := bytes.LastIndexByte(raw, '\n') + 1; upTo > 0 {
		raw = raw[:upTo]
	}
	if len(raw) == 0 {
		return errors.New("empty transcript")
	}
	repo, err := openPersonalStore(ctx)
	if err != nil {
		return err
	}
	defer repo.Close()
	// Sanitize, then drop images (redaction cannot see into them), then
	// redact. The prefix cache lives in the personal store's own git dir.
	content := imageextract.DropImages(cpkg.SanitizeTranscriptForAgentType(agentType, raw))
	redacted, err := cpkg.RedactTranscriptCached(ctx, repo, sessionID, content, redactSessionJSONLBytes)
	if err != nil {
		return fmt.Errorf("redact the transcript: %w", err)
	}
	if len(redacted.Bytes()) == 0 {
		return errors.New("empty transcript")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("copy interrupted: %w", err)
	}
	authorName, authorEmail := GetGitAuthorFromRepo(repo)
	opts := cpkg.WriteOptions{
		CheckpointID: cpID, SessionID: sessionID, Strategy: StrategyNameManualCommit,
		CreatedAt: time.Now().UTC(), Transcript: redacted, Agent: agentType,
		AuthorName: authorName, AuthorEmail: authorEmail,
	}
	if err := cpkg.OpenRefsStoreAt(repo).Write(ctx, cpkg.Session(opts)); err != nil {
		return fmt.Errorf("write the personal checkpoint: %w", err)
	}
	return nil
}

// openPersonalStoreDir opens the personal store's directory, creating it
// (0700) when create is set.
func openPersonalStoreDir(create bool) (*os.Root, error) {
	var parent *os.Root
	var err error
	if create {
		parent, err = userdirs.DataRoot()
	} else {
		parent, err = userdirs.DataRootForRead()
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // userdirs names the directory; callers classify IsNotExist
	}
	if create {
		if err := osroot.MkdirAllNoSymlink(parent, personalStoreDir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", personalStoreDir, err)
		}
	}
	return osroot.OpenChild(parent, personalStoreDir) //nolint:wrapcheck // callers classify IsNotExist
}

// openPersonalStore opens the personal store's bare repository, creating it
// when missing.
func openPersonalStore(ctx context.Context) (*git.Repository, error) {
	root, err := openPersonalStoreDir(true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := filepath.Join(root.Name(), personalStoreRepo)
	info, err := osroot.LstatNoSymlinks(root, personalStoreRepo)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := createPersonalStore(ctx, root); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, fmt.Errorf("inspect the personal checkpoint store: %w", err)
	case !info.IsDir():
		return nil, fmt.Errorf("the personal checkpoint store %s is not a directory", dir)
	}
	repo, err := gitrepo.OpenPath(dir)
	if err != nil {
		return nil, fmt.Errorf("open the personal checkpoint store: %w", err)
	}
	return repo, nil
}

// createPersonalStore initializes the bare repository under a temporary name
// and renames it into place, so concurrent children never run git init on
// the same directory. Losing the rename to another child is success.
// --shared=0600 keeps the files git creates owner-only; the 0700 directories
// above it keep everything else private.
func createPersonalStore(ctx context.Context, root *os.Root) error {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("name a temporary personal checkpoint store: %w", err)
	}
	tmp := "." + personalStoreRepo + ".tmp-" + hex.EncodeToString(suffix[:])
	cmd := exec.CommandContext(ctx, "git", "init", "--bare", "--quiet", "--shared=0600", filepath.Join(root.Name(), tmp))
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	if out, err := cmd.CombinedOutput(); err != nil {
		removeTempPersonalStore(ctx, root, tmp)
		return fmt.Errorf("create the personal checkpoint store: %w: %s", err, strings.TrimSpace(string(out)))
	}
	renameErr := root.Rename(tmp, personalStoreRepo)
	if renameErr == nil {
		return nil
	}
	removeTempPersonalStore(ctx, root, tmp)
	if info, err := osroot.LstatNoSymlinks(root, personalStoreRepo); err == nil && info.IsDir() {
		return nil
	}
	return fmt.Errorf("create the personal checkpoint store: %w", renameErr)
}

// removeTempPersonalStore removes a temporary store createPersonalStore left.
// A failure leaves a hidden directory behind, nothing worse.
func removeTempPersonalStore(ctx context.Context, root *os.Root, tmp string) {
	if err := osroot.RemoveAllNoSymlinks(root, tmp); err != nil {
		logging.Debug(ctx, "could not remove a temporary personal checkpoint store",
			slog.String("name", tmp), slog.String("error", err.Error()))
	}
}

// HomelessCopiesUsage reports the checkpoints in the personal store and the
// bytes its files take. No store is zero.
func HomelessCopiesUsage(ctx context.Context) (checkpoints int, size int64, err error) {
	root, err := openPersonalStoreDir(false)
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	if _, err := osroot.LstatNoSymlinks(root, personalStoreRepo); errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	refs, err := gitrepo.ListRefs(ctx, filepath.Join(root.Name(), personalStoreRepo), cpkg.CheckpointRefPrefix)
	if err != nil {
		return 0, 0, fmt.Errorf("list the personal checkpoints: %w", err)
	}
	err = osroot.WalkDirNoSymlinks(root, personalStoreRepo, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return len(refs), size, fmt.Errorf("measure the personal checkpoint store: %w", err)
	}
	return len(refs), size, nil
}

// personalStoreCleanupID is the personal store's cleanup item ID.
const personalStoreCleanupID = personalStoreDir + "/" + personalStoreRepo

// listHomelessCopyItems returns the personal store as one cleanup item when
// it exists.
func listHomelessCopyItems() []CleanupItem {
	root, err := openPersonalStoreDir(false)
	if err != nil {
		return nil
	}
	defer root.Close()
	if _, err := osroot.LstatNoSymlinks(root, personalStoreRepo); err != nil {
		return nil
	}
	return []CleanupItem{{Type: CleanupTypeHomelessCopy, ID: personalStoreCleanupID, Reason: cleanAllReason}}
}

// deleteHomelessCopies removes the personal store when ids name it.
func deleteHomelessCopies(logCtx context.Context, ids []string) (deleted, failed []string) {
	for _, itemID := range ids {
		if itemID != personalStoreCleanupID {
			failed = append(failed, itemID)
			continue
		}
		if err := removePersonalStore(); err != nil {
			failed = append(failed, itemID)
			continue
		}
		deleted = append(deleted, itemID)
		logging.Info(logCtx, "deleted the personal checkpoint store",
			slog.String("type", string(CleanupTypeHomelessCopy)))
	}
	return deleted, failed
}

func removePersonalStore() error {
	root, err := openPersonalStoreDir(false)
	if err != nil {
		return err
	}
	defer root.Close()
	// Drop any cached root over the repository (its push queue) before
	// deleting the directory under it.
	osroot.Forget(filepath.Join(root.Name(), personalStoreRepo))
	return osroot.RemoveAllNoSymlinks(root, personalStoreRepo) //nolint:wrapcheck // names the path
}
