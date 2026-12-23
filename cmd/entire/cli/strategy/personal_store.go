package strategy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/transcript/imageextract"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/go-git/go-git/v6"
)

// The personal store. A session started outside any repository has no
// repository to keep its transcript in, so at its session start, each turn
// start and turn end, and its session end, its agent hook starts a detached
// child that writes the session's ref
// (checkpoint.WriteSessionRef) to a bare repository under the per-user data
// directory: <data>/personal/sessions.git. The ref holds the transcript
// redacted with the repository-independent rule set (the built-ins plus
// user_redaction.all), and queues the ref for upload to the personal
// repository (personal_store_upload.go). The ref is also how a commit hook
// finds the session (homelessSessionRefsFor): its existence means the session
// started in a folder the user's recording rules record. A ref written before
// the agent has a transcript (at session start) holds metadata only and is
// not queued for upload. It is per user, so no
// repository-scoped command deletes it: `entire doctor` reports where it is
// and `entire personal-repo reset` removes it.
//
// Why a child process: the hook must stay cheap (no git calls), and the
// redact package holds one configuration per process, which the child sets
// to the repository-independent rules.
//
// The content pipeline is condensation's: sanitize
// (checkpoint.SanitizeTranscriptForAgentType), drop images
// (imageextract.DropImages), then redact (redactSessionJSONLBytes, through
// the store's incremental prefix cache). Any failure writes nothing.

// personalStoreDir is the personal store's directory under the data root. The
// detached child runs here: outside the bare repository, so no repository's
// redaction rules apply to it.
const personalStoreDir = "personal"

// personalStoreRepo names the bare repository inside personalStoreDir.
const personalStoreRepo = "sessions.git"

// personalLocksDir holds the per-session locks inside personalStoreDir.
const personalLocksDir = "locks"

// sessionRefLockTimeout bounds a turn-end run's wait for the run before it;
// a variable for tests. An ended run waits as long as its context allows
// instead: a write that redacts a whole transcript can outlast this bound,
// and an ended run that gave up would leave the session open, missing its
// last turn.
var sessionRefLockTimeout = 50 * time.Second

// SessionRefEvent is the lifecycle event a session ref write follows.
type SessionRefEvent string

const (
	SessionRefSessionStart SessionRefEvent = "session-start"
	SessionRefTurnStart    SessionRefEvent = "turn-start"
	SessionRefTurnEnd      SessionRefEvent = "turn-end"
	SessionRefSessionEnd   SessionRefEvent = "session-end"
)

// starts reports whether e precedes the turn's work: the agent may have no
// transcript yet, so the write may hold metadata only.
func (e SessionRefEvent) starts() bool {
	return e == SessionRefSessionStart || e == SessionRefTurnStart
}

// queues reports whether a run for e waits behind a run already waiting
// rather than leaving the write to it: a session start (a resume) and a
// session end change the ref's ended flag, which the waiter, perhaps
// spawned for an earlier event, would not.
func (e SessionRefEvent) queues() bool {
	return e == SessionRefSessionStart || e == SessionRefSessionEnd
}

// SessionRefRequest is what the detached child needs to write a session's
// ref. Paths and IDs only: the child reads everything else itself.
type SessionRefRequest struct {
	SessionID string
	// Agent is the agent's registry name, as the hook was invoked with: with
	// SessionID it is the session's key (checkpoint.SessionRefKey).
	Agent types.AgentName
	// TranscriptPath is the agent's transcript, read through the agent's
	// session store for StartDir. Empty when the hook named none: the
	// session's own file in that store is read instead.
	TranscriptPath string
	// StartDir is the directory the session started in.
	StartDir string
	// StartedAt is the hook's time: the metadata's started_at when the
	// session has no ref yet (the first write's stays).
	StartedAt time.Time
	// Event is the hook's lifecycle event. A session start clears the ref's
	// ended flag (a resume), a session end sets it, and a turn keeps it.
	Event SessionRefEvent
}

// PersonalStoreDir returns the personal store's directory, created (0700):
// the detached child's working directory.
func PersonalStoreDir() (string, error) {
	root, err := openPersonalStoreDir(true)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return root.Name(), nil
}

// ErrPersonalStoreInRepo reports that the personal store's directory is
// inside a git repository, whose redaction rules would apply to a process
// there.
var ErrPersonalStoreInRepo = errors.New("inside a git repository")

// PersonalStoreRefusal reports why the child would refuse to write: a
// repository selector in its environment, or the personal store's directory
// (the data directory when that does not exist yet) inside a git repository.
// Nil means it can write.
func PersonalStoreRefusal(ctx context.Context) error {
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
		return fmt.Errorf("%s is %w (%s)", dir, ErrPersonalStoreInRepo, strings.TrimSpace(string(out)))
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

// WriteSessionRefFor is the detached child's work: it writes req's session
// ref and reports whether it committed. It configures redaction itself and
// fails closed: inside a repository, with a repository selector set, with a
// rule unloaded or a scanner failing, it writes nothing. Runs for one session
// are serialized, and a run that finds another already waiting returns
// without writing: the waiter reads the transcript later, so the latest turn
// wins. A session start or end waits its turn instead (SessionRefEvent.queues).
func WriteSessionRefFor(ctx context.Context, req SessionRefRequest) (bool, error) {
	if err := validation.ValidateSessionID(req.SessionID); err != nil {
		return false, err //nolint:wrapcheck // names the session ID
	}
	if err := PersonalStoreRefusal(ctx); err != nil {
		return false, fmt.Errorf("refusing to write a session ref: %w", err)
	}
	if _, err := paths.WorktreeRoot(ctx); err == nil {
		return false, errors.New("refusing to write a session ref inside a repository: its redaction rules would apply")
	}
	if err := EnsureRedactionConfigured(ctx); err != nil {
		return false, fmt.Errorf("redaction: %w", err)
	}
	if err := RedactionRulesUnloaded(); err != nil {
		return false, fmt.Errorf("redaction rules not applied: %w", err)
	}
	key, err := cpkg.SessionRefKey(req.Agent, req.SessionID)
	if err != nil {
		return false, err //nolint:wrapcheck // names the agent or session ID
	}
	release, ok, err := lockSessionRef(ctx, key, req.Event.queues())
	if err != nil || !ok {
		return false, err
	}
	defer release()
	return writeSessionRef(ctx, req)
}

// lockSessionRef takes the run lock of the session keyed key (its ref's key,
// checkpoint.SessionRefKey), first holding its pending lock while it waits.
// ok is false when another run already holds the pending
// lock: that one will run after the current one. With queue set it waits for
// the pending lock instead, and so runs after that one, bounded by ctx alone
// rather than sessionRefLockTimeout.
func lockSessionRef(ctx context.Context, key string, queue bool) (release func(), ok bool, err error) {
	if queue {
		return lockSessionRun(ctx, key, true, 0)
	}
	return lockSessionRun(ctx, key, false, sessionRefLockTimeout)
}

// lockSessionRun is the session lock protocol behind lockSessionRef and
// lockSessionCopy: the pending lock (waited for with queue, else tried) and
// then the run lock, both waited for at most wait when it is not zero.
func lockSessionRun(ctx context.Context, key string, queue bool, wait time.Duration) (release func(), ok bool, err error) {
	root, err := openPersonalLocks()
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	waitCtx := ctx
	if wait > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	pending := sessionLockName(key, "pending")
	var releasePending func()
	if queue {
		releasePending, err = flock.AcquireContextIn(waitCtx, root, pending)
	} else {
		releasePending, err = flock.TryAcquireIn(root, pending)
	}
	if errors.Is(err, flock.ErrLocked) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lock the session ref: %w", err)
	}
	defer releasePending()
	releaseRun, err := flock.AcquireContextIn(waitCtx, root, sessionLockName(key, "run"))
	if err != nil {
		return nil, false, fmt.Errorf("lock the session ref: %w", err)
	}
	return releaseRun, true, nil
}

// openPersonalLocks opens personalLocksDir, creating it.
func openPersonalLocks() (*os.Root, error) {
	root, err := openPersonalStoreDir(true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := osroot.MkdirAllNoSymlink(root, personalLocksDir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", personalLocksDir, err)
	}
	return osroot.OpenChild(root, personalLocksDir) //nolint:wrapcheck // names the directory
}

// sessionLockName names one of a session key's locks without the key itself.
func sessionLockName(key, kind string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16]) + "." + kind + ".lock"
}

func writeSessionRef(ctx context.Context, req SessionRefRequest) (bool, error) {
	ag, err := agent.Get(req.Agent)
	if err != nil {
		return false, fmt.Errorf("agent: %w", err)
	}
	raw, err := readSessionTranscript(ctx, ag, req)
	if err != nil && !req.Event.starts() {
		return false, err
	}
	// Before the turn's work the agent may have no transcript yet: the ref
	// is still written, so a commit in the session's first turn finds it.
	metadataOnly := err != nil
	if metadataOnly {
		logging.Debug(ctx, "writing a session ref without a transcript", slog.String("error", err.Error()))
	}
	repo, dir, err := openPersonalStore(ctx)
	if err != nil {
		return false, err
	}
	defer repo.Close()
	ctx = gitrepo.WithExplicitGitDir(ctx, dir)
	// Under the session's run lock (WriteSessionRefFor), so the logID a
	// first write mints is the one its ref is written under.
	ref, logID, err := cpkg.ResolveSessionRef(ctx, dir, req.Agent, req.SessionID)
	if err != nil {
		return false, err //nolint:wrapcheck // checkpoint names the step
	}
	c := cpkg.SessionRefContent{
		SessionID: req.SessionID, Agent: ag.Type(), AgentName: req.Agent, LogID: logID,
		StartedAt: req.StartedAt, Ended: req.Event == SessionRefSessionEnd,
		EndedFromTip: req.Event != SessionRefSessionStart && req.Event != SessionRefSessionEnd,
		MetadataOnly: metadataOnly,
	}
	if !metadataOnly {
		// Sanitize, then drop images (redaction cannot see into them), then
		// redact. The prefix cache lives in the store's own directory.
		content := imageextract.DropImages(cpkg.SanitizeTranscriptForAgentType(ag.Type(), raw))
		if c.Transcript, err = cpkg.RedactTranscriptCached(ctx, repo, req.SessionID, content, redactSessionJSONLBytes); err != nil {
			return false, fmt.Errorf("redact the transcript: %w", err)
		}
		prompts := sessionPrompts(ctx, ag, content)
		c.Turns, c.TokenUsage, c.Prompt = len(prompts), agent.CalculateTokenUsage(ctx, ag, content, 0, ""), cpkg.RedactedJoinedPrompts(prompts)
	}
	wrote, err := cpkg.WriteSessionRef(ctx, repo, ref, c)
	if err != nil {
		return false, fmt.Errorf("write the session ref: %w", err)
	}
	if !wrote {
		return false, nil
	}
	gcPersonalStore(ctx, dir)
	// A ref with no transcript yet waits for one before it is uploaded, so
	// a session that never got a turn is not.
	if metadataOnly && !cpkg.SessionRefHasTranscript(repo, ref) {
		return true, nil
	}
	return true, enqueueWrittenSessionRef(ctx, repo, ref)
}

// homelessSessionRefsFor reports, by checkpoint.SessionRefKey, which of
// claims have a session ref in the personal store: sessions started outside
// any repository, in a folder the user's recording rules record (the hook
// writes a ref only then). One for-each-ref names every claim's ref
// directory; a missing store runs no git at all. Best effort: a failure finds
// none.
func homelessSessionRefsFor(ctx context.Context, claims []agent.CallerSessionCandidate) map[string]bool {
	keys := make(map[string]string, len(claims)) // ref directory -> session key
	for _, c := range claims {
		key, err := cpkg.SessionRefKey(c.AgentName, c.SessionID)
		if err != nil {
			continue
		}
		if refDir, err := cpkg.SessionRefDir(c.AgentName, c.SessionID); err == nil {
			keys[refDir] = key
		}
	}
	if len(keys) == 0 {
		return nil
	}
	root, err := openPersonalStoreDir(false)
	if err != nil {
		return nil
	}
	defer root.Close()
	if info, err := osroot.LstatNoSymlinks(root, personalStoreRepo); err != nil || !info.IsDir() {
		return nil
	}
	dir := filepath.Join(root.Name(), personalStoreRepo)
	refs, err := gitrepo.ListRefs(gitrepo.WithExplicitGitDir(ctx, dir), dir, slices.Collect(maps.Keys(keys))...)
	if err != nil {
		logging.Debug(ctx, "could not look up session refs in the personal store", slog.String("error", err.Error()))
		return nil
	}
	found := make(map[string]bool)
	for name := range refs {
		if !cpkg.IsSessionRefName(name) {
			continue
		}
		refDir := name.String()[:strings.LastIndexByte(name.String(), '/')+1]
		if key, ok := keys[refDir]; ok {
			found[key] = true
		}
	}
	return found
}

// readSessionTranscript reads req's transcript through ag's session store
// for the start directory, never following a symlink, and keeps whole lines
// only: the agent may be writing the last one. A transcript with no newline
// at all is one document, read whole. An agent that writes its transcript
// asynchronously (agent.TranscriptPreparer, such as Cursor) is waited for
// first, on the path inside the store, as turn end does in a repository.
func readSessionTranscript(ctx context.Context, ag agent.Agent, req SessionRefRequest) ([]byte, error) {
	store, err := agent.OpenSessionStore(ag, req.StartDir)
	if err != nil {
		return nil, fmt.Errorf("open the agent's session store: %w", err)
	}
	name, err := sessionTranscriptName(store, req)
	if err != nil {
		return nil, fmt.Errorf("read the transcript: %w", err)
	}
	if preparer, ok := agent.AsTranscriptPreparer(ag); ok {
		if err := preparer.PrepareTranscript(ctx, filepath.Join(store.Dir(), filepath.FromSlash(name))); err != nil {
			logging.Debug(ctx, "could not prepare the transcript for a session ref", slog.String("error", err.Error()))
		}
	}
	raw, err := store.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("read the transcript: %w", err)
	}
	if upTo := bytes.LastIndexByte(raw, '\n') + 1; upTo > 0 {
		raw = raw[:upTo]
	}
	if len(raw) == 0 {
		return nil, errors.New("empty transcript")
	}
	return raw, nil
}

// sessionTranscriptName returns req's transcript as a name in store: the
// hook's path, or, when the hook named none (Pi's turn end outside a
// repository, Copilot's session end), the first of the agent's candidate
// files for the session that is a regular file, no symlink at any component;
// with none yet, the session's own file name, for the agent's preparer to
// wait on.
func sessionTranscriptName(store *agent.SessionStore, req SessionRefRequest) (string, error) {
	if req.TranscriptPath != "" {
		return store.Name(req.TranscriptPath) //nolint:wrapcheck // the caller names the step
	}
	candidates, err := store.SessionFileCandidatesIn(store.Dir(), req.SessionID)
	if err != nil {
		return "", err //nolint:wrapcheck // the caller names the step
	}
	for _, path := range candidates {
		name, err := store.Name(path)
		if err != nil {
			continue
		}
		if info, err := store.Lstat(name); err == nil && info.Mode().IsRegular() {
			return name, nil
		}
	}
	name, _, err := store.SessionFile(req.SessionID)
	return name, err //nolint:wrapcheck // the caller names the step
}

// sessionPrompts extracts the user's prompts from content, unredacted; none
// when the agent cannot. An agent that extracts prompts only from a file (Pi,
// Codex, Copilot, Cursor) reads content from a temporary file in the
// personal store's private directory, never the agent's own file again.
func sessionPrompts(ctx context.Context, ag agent.Agent, content []byte) []string {
	var prompts []string
	var err error
	if extractor, ok := agent.AsTranscriptPromptExtractor(ag); ok {
		prompts, err = extractor.ExtractPromptsFromTranscript(content, 0)
	} else if extractor, ok := agent.AsPromptExtractor(ag); ok {
		var dir string
		if dir, err = PersonalStoreDir(); err == nil {
			prompts, err = extractPromptsFromTranscriptBytes(extractor, dir, content)
		}
	} else {
		return nil
	}
	if err != nil {
		logging.Debug(ctx, "could not extract prompts for a session ref", slog.String("error", err.Error()))
		return nil
	}
	return prompts
}

// gcPersonalStore runs git gc --auto on the store. Best effort.
func gcPersonalStore(ctx context.Context, dir string) {
	cmd := exec.CommandContext(ctx, "git", "--git-dir", dir, "gc", "--auto", "--quiet")
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	if out, err := cmd.CombinedOutput(); err != nil {
		logging.Debug(ctx, "git gc --auto failed on the personal store",
			slog.String("error", err.Error()), slog.String("output", strings.TrimSpace(string(out))))
	}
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
// when missing, and returns it with its directory.
func openPersonalStore(ctx context.Context) (*git.Repository, string, error) {
	root, err := openPersonalStoreDir(true)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	dir := filepath.Join(root.Name(), personalStoreRepo)
	info, err := osroot.LstatNoSymlinks(root, personalStoreRepo)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := createPersonalStore(ctx, root); err != nil {
			return nil, "", err
		}
	case err != nil:
		return nil, "", fmt.Errorf("inspect the personal store: %w", err)
	case !info.IsDir():
		return nil, "", fmt.Errorf("the personal store %s is not a directory", dir)
	}
	repo, err := gitrepo.OpenPath(dir)
	if err != nil {
		return nil, "", fmt.Errorf("open the personal store: %w", err)
	}
	return repo, dir, nil
}

// createPersonalStore initializes the bare repository under a temporary name
// and renames it into place, so concurrent children never run git init on
// the same directory. Losing the rename to another child is success.
// --shared=0600 keeps the files git creates owner-only; the 0700 directories
// above it keep everything else private. The files ref backend is explicit:
// the store opens through go-git as a bare repository, which cannot read a
// reftable one, and init.defaultRefFormat=reftable (or GIT_DEFAULT_REF_FORMAT,
// which git applies ahead of it, so it is dropped) would otherwise make every
// write fail.
func createPersonalStore(ctx context.Context, root *os.Root) error {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("name a temporary personal store: %w", err)
	}
	tmp := "." + personalStoreRepo + ".tmp-" + hex.EncodeToString(suffix[:])
	cmd := exec.CommandContext(ctx, "git", "-c", "init.defaultRefFormat=files",
		"init", "--bare", "--quiet", "--shared=0600", filepath.Join(root.Name(), tmp))
	cmd.Env = slices.DeleteFunc(gitrepo.EnvWithoutRepoOverrides(), func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_DEFAULT_REF_FORMAT=")
	})
	if out, err := cmd.CombinedOutput(); err != nil {
		removeTempPersonalStore(ctx, root, tmp)
		return fmt.Errorf("create the personal store: %w: %s", err, strings.TrimSpace(string(out)))
	}
	renameErr := root.Rename(tmp, personalStoreRepo)
	if renameErr == nil {
		return nil
	}
	removeTempPersonalStore(ctx, root, tmp)
	if info, err := osroot.LstatNoSymlinks(root, personalStoreRepo); err == nil && info.IsDir() {
		return nil
	}
	return fmt.Errorf("create the personal store: %w", renameErr)
}

// removeTempPersonalStore removes a temporary store createPersonalStore left.
// A failure leaves a hidden directory behind, nothing worse.
func removeTempPersonalStore(ctx context.Context, root *os.Root, tmp string) {
	if err := osroot.RemoveAllNoSymlinks(root, tmp); err != nil {
		logging.Debug(ctx, "could not remove a temporary personal store",
			slog.String("name", tmp), slog.String("error", err.Error()))
	}
}

// PersonalStoreUsage reports the personal store's path, its session refs and
// the bytes its files take. No store is zero sessions and an empty path.
func PersonalStoreUsage(ctx context.Context) (path string, sessions int, size int64, err error) {
	root, err := openPersonalStoreDir(false)
	if os.IsNotExist(err) {
		return "", 0, 0, nil
	}
	if err != nil {
		return "", 0, 0, err
	}
	defer root.Close()
	if _, err := osroot.LstatNoSymlinks(root, personalStoreRepo); errors.Is(err, fs.ErrNotExist) {
		return "", 0, 0, nil
	}
	path = filepath.Join(root.Name(), personalStoreRepo)
	refs, err := gitrepo.ListRefs(gitrepo.WithExplicitGitDir(ctx, path), path, cpkg.SessionRefPrefix)
	if err != nil {
		return path, 0, 0, fmt.Errorf("list the personal store's sessions: %w", err)
	}
	for name := range refs {
		if cpkg.IsSessionRefName(name) {
			sessions++
		}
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
		return path, sessions, size, fmt.Errorf("measure the personal store: %w", err)
	}
	return path, sessions, size, nil
}

// PersonalStoreLocation returns the personal store's directory and whether it
// exists, without creating it.
func PersonalStoreLocation() (string, bool, error) {
	root, err := openPersonalStoreDir(false)
	if os.IsNotExist(err) {
		dir, derr := userdirs.DataDirChecked()
		if derr != nil {
			return "", false, derr //nolint:wrapcheck // userdirs names the override
		}
		return filepath.Join(dir, personalStoreDir), false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	return root.Name(), true, nil
}

// ResetPersonalStore removes the personal store's directory: the store, its
// redaction cache and its locks. It returns the directory removed, or "" when
// there was none. The next write creates it again.
func ResetPersonalStore(ctx context.Context) (string, error) {
	dir, exists, err := PersonalStoreLocation()
	if err != nil || !exists {
		return "", err
	}
	parent, err := userdirs.DataRootForRead()
	if err != nil {
		return "", err //nolint:wrapcheck // userdirs names the directory
	}
	// Cached roots under the store would outlive it.
	osroot.Forget(filepath.Join(dir, personalStoreRepo))
	if err := osroot.RemoveAllNoSymlinks(parent, personalStoreDir); err != nil {
		return "", fmt.Errorf("remove %s: %w", dir, err)
	}
	logging.Info(ctx, "removed the personal store", slog.String("path", dir))
	return dir, nil
}
