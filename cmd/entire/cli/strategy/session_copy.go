package strategy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
)

// Session copies. A session started outside any repository keeps its log in
// the personal store (personal_store.go). When it commits in a repository B
// that Entire records, post-commit writes the marker checkpoint
// (writeCrossRepoMarker) and makes B a target (session_copy_targets.go).
// From then on the session's ref is also written into B, under the same name
// and logID as the personal store's, and pushed where B's checkpoints go:
//
//   - The copy holds the whole session, every turn before and after the
//     commit in B: it carries the session's context. Turns run in other
//     repositories get those repositories' rules too (redactForeignTurns).
//   - Its source is the personal store's ref, already sanitized, image-free
//     and redacted with the built-in rules and user_redaction. The detached
//     copy child (WriteSessionRefCopy) runs in B and redacts it again with
//     B's rules, so B's copy is at least as redacted as the personal one.
//   - B's ref has one writer, this machine's copy child for B. A rewrite is
//     a parentless commit; its push needs a lease (session_copy_push.go).
//
// Only repositories on the git-refs backend get a copy, pushed where their
// checkpoints go (the sync remote or a dedicated checkpoint_remote): a
// git-branch backend repository is recorded as skipped and warned about on
// push, and one whose checkpoint_remote is withheld gets its marker only.

// SessionCopyCmdName is the hidden command that writes one session copy.
const SessionCopyCmdName = "__session_ref_copy"

// SessionCopyWorkTimeout bounds a copy's work once it holds its run lock,
// so no copy holds the lock longer than that.
const SessionCopyWorkTimeout = 5 * time.Minute

// sessionCopyLockWait bounds a copy's wait for the run lock: longer than any
// holder's work, so a waiting copy always runs. It is the one that reads
// the newest personal tip, and after the session ends nothing starts
// another.
const sessionCopyLockWait = SessionCopyWorkTimeout + 30*time.Second

// SessionCopyChildTimeout bounds a whole copy child: the wait, then the
// work.
const SessionCopyChildTimeout = sessionCopyLockWait + SessionCopyWorkTimeout

// SessionCopyRequest is the copy child's argv: IDs only. The repository is
// the child's working directory and must be a target listed for the session.
type SessionCopyRequest struct {
	Agent     types.AgentName
	SessionID string
	// CommonDir is the target's identity, checked against the working
	// directory's repository.
	CommonDir string
}

// SessionCopyArgs is the copy child's argv for req.
func SessionCopyArgs(req SessionCopyRequest) []string {
	return []string{SessionCopyCmdName, "--agent", string(req.Agent), "--session", req.SessionID, "--common-dir", req.CommonDir}
}

// spawnSessionCopy starts the copy child for req in worktree, detached and
// without repository selectors. A variable so tests can record spawns.
var spawnSessionCopy = func(worktree string, req SessionCopyRequest) {
	execx.SpawnDetachedEnv(worktree, gitrepo.EnvWithoutRepoOverrides(), SessionCopyArgs(req)...)
}

// sessionCopyCacheKey is the redaction prefix cache key of a copy in its
// repository: namespaced so it never collides with a session of the
// repository's own.
func sessionCopyCacheKey(keySHA string) string {
	return "session-ref-copy:" + keySHA
}

// linkSessionCopy makes the repository at worktreePath a target of src, a
// session started outside any repository whose marker checkpoint cpID was
// just written here, and starts the copy. Best effort: post-commit never
// fails over it.
func linkSessionCopy(ctx context.Context, worktreePath string, src *crossRepoSource, cpID id.CheckpointID) {
	if src == nil || src.HomeWorktree != "" || !settings.SessionCopiesOn(ctx) {
		return
	}
	logCtx := logging.WithComponent(ctx, "session-copy")
	ag, err := agent.GetByAgentType(src.Agent)
	if err != nil {
		return
	}
	key, err := cpkg.SessionRefKey(ag.Name(), src.SessionID)
	if err != nil {
		return
	}
	commonDir, err := gitdir.CommonDir(ctx)
	if err != nil {
		return
	}
	commonDir, worktree := resolvedPath(commonDir), resolvedPath(worktreePath)
	verdict, err := sessionCopyRepoVerdict(ctx, worktree, commonDir)
	if err != nil || verdict.state == "" {
		return
	}
	now := time.Now().UTC()
	spawn := false
	err = updateSessionCopyTargets(ctx, cpkg.SessionKeyHash(key), func(f *sessionCopyTargets) (bool, error) {
		f.Agent, f.SessionID = ag.Name(), src.SessionID
		t := f.target(commonDir)
		if t == nil {
			if len(f.Targets) >= maxSessionCopyTargets {
				logging.Info(logCtx, "session copy target cap reached; marker only",
					slog.String("session_id", src.SessionID))
				return false, nil
			}
			writer, err := newWriterID()
			if err != nil {
				return false, err
			}
			f.Targets = append(f.Targets, sessionCopyTarget{
				CommonDir: commonDir, FirstCheckpoint: cpID.String(), Writer: writer,
			})
			t = &f.Targets[len(f.Targets)-1]
		}
		if !slices.Contains(t.Worktrees, worktree) {
			t.Worktrees = append(t.Worktrees, worktree)
		}
		// A new commit is the user's own act in the repository now: it
		// re-keys the target to where its checkpoints go today.
		t.LastCommitAt, t.State, t.Reason, t.Dest, t.DestOwner, t.Rejections, t.Warned =
			now, verdict.state, verdict.reason, verdict.dest, "", 0, false
		if t.State == copyActive {
			for _, other := range f.Targets {
				if other.CommonDir != commonDir && other.State == copyActive && sameSessionCopyDest(other.Dest, t.Dest) {
					t.State, t.DestOwner = copySharedDestination, other.CommonDir
					t.Reason = "another repository already writes this session's copy to the same destination"
					break
				}
			}
		}
		spawn = t.State == copyActive
		return true, nil
	})
	if err != nil {
		logging.Debug(logCtx, "could not record a session copy target",
			slog.String("session_id", src.SessionID), slog.String("error", err.Error()))
		return
	}
	logging.Info(logCtx, "linked repository recorded for session copies",
		slog.String("session_id", src.SessionID), slog.String("state", string(verdict.state)))
	if spawn {
		spawnSessionCopy(worktree, SessionCopyRequest{Agent: ag.Name(), SessionID: src.SessionID, CommonDir: commonDir})
	}
}

// sessionCopyVerdict is whether, and how, the current repository takes a
// session copy.
type sessionCopyVerdict struct {
	// state is "" when the repository is not a target at all.
	state  sessionCopyState
	reason string
	dest   string
}

// sessionCopyRepoVerdict applies the repository's gates, read without the
// network: its settings must be readable and must not refuse copies or turn
// checkpoint pushes off (its own transcripts must already reach its remote);
// a git-branch backend or a withheld checkpoint_remote is recorded as
// skipped. Push-time gates (the sync remote, the push policy, OPF, the
// acknowledgement) are checked by the push.
func sessionCopyRepoVerdict(ctx context.Context, worktree, commonDir string) (sessionCopyVerdict, error) {
	s, err := settings.Load(ctx)
	if err != nil {
		return sessionCopyVerdict{}, fmt.Errorf("load settings: %w", err)
	}
	if !settings.IsSetUpAndEnabled(ctx) || s.RefusesSessionCopies() || s.IsPushSessionsDisabled() {
		return sessionCopyVerdict{}, nil
	}
	isRefs, err := primaryBackendIsGitRefs(ctx)
	if err != nil {
		return sessionCopyVerdict{}, fmt.Errorf("read the checkpoint backend: %w", err)
	}
	if !isRefs {
		return sessionCopyVerdict{state: copySkippedBranchBackend,
			reason: "this repository stores checkpoints on the git-branch backend"}, nil
	}
	sync, err := ResolveCheckpointSyncRemote(ctx)
	if err != nil {
		return sessionCopyVerdict{}, fmt.Errorf("resolve the checkpoint sync remote: %w", err)
	}
	// The copy goes where this repository's checkpoints go: a dedicated
	// checkpoint_remote when one applies (not inherited), else the sync
	// remote. Offline: no network and no ssh.
	ps := resolvePushSettings(ctx, sync.Name)
	if ps.withheld != nil {
		return sessionCopyVerdict{state: copySkippedCheckpointRemote, //nolint:nilerr // a withheld store is a verdict about the repository, not a read failure
			reason: "the checkpoint_remote cannot be used, so checkpoints stay on this machine"}, nil
	}
	return sessionCopyVerdict{state: copyActive, dest: sessionCopyDestKey(ctx, worktree, ps, sync.Name, commonDir)}, nil
}

// sessionCopyDestKey names where a copy goes, without the network or ssh:
// the forge repository of the dedicated checkpoint_remote ps pushes
// checkpoints to, else of remoteName's first push URL; else the
// repository's own common directory (never shared, so never deduplicated)
// with a hash of that URL, so pointing the remote elsewhere is a different
// destination; with no push URL, the common directory alone. Two
// repositories with one destination share a key, so only one of them writes
// the session's copy there.
func sessionCopyDestKey(ctx context.Context, worktree string, ps pushSettings, remoteName, commonDir string) string {
	// A checkpoint_remote keys as "cr:", never as a sync remote's "repo:",
	// so configuring one is a changed destination, not a key move
	// (sessionCopyDestStill moves only "dir:" to "repo:").
	if ps.hasCheckpointURL() {
		if repo, ok := forgeRepository(ps.checkpointURL); ok {
			return "cr:" + repo
		}
		// A store with no forge key is never shared: keyed by repository
		// and store URL, so a changed store is a changed destination.
		return "cr:" + commonDir + ":" + remote.RedactURLOrPath(ps.checkpointURL)
	}
	if remoteName != "" {
		urls, err := gitremote.GetPushURLsInDir(ctx, worktree, gitrepo.EnvWithoutRepoOverrides(), remoteName)
		if err == nil && len(urls) > 0 {
			if repo, ok := forgeRepository(urls[0]); ok {
				return "repo:" + repo
			}
			// Hashed: a URL can carry credentials.
			sum := sha256.Sum256([]byte(urls[0]))
			return "dir:" + commonDir + ":" + hex.EncodeToString(sum[:8])
		}
	}
	return "dir:" + commonDir
}

// sameSessionCopyDest reports whether destination keys a and b name the
// same place, for the one-writer rule: a checkpoint_remote ("cr:") and a
// sync remote ("repo:") on the same forge repository do. The prefix still
// matters elsewhere: configuring a checkpoint_remote is a changed
// destination (sessionCopyDestStill compares whole keys).
func sameSessionCopyDest(a, b string) bool {
	return sessionCopyDestPlace(a) == sessionCopyDestPlace(b)
}

func sessionCopyDestPlace(key string) string {
	for _, prefix := range []string{"cr:", "repo:"} {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			return "forge:" + rest
		}
	}
	return key
}

// forgeRepository names the forge repository url names, the same for every
// protocol and spelling of it (an entire:// mirror names its upstream).
func forgeRepository(url string) (string, bool) {
	info, err := gitremote.ParseURL(url)
	if err != nil {
		return "", false
	}
	r, ok := info.Repository()
	if !ok {
		return "", false
	}
	return strings.ToLower(r.Forge + "/" + r.Owner + "/" + r.Repo), true
}

// sessionCopyDestStill reports whether a target recorded with destination
// recorded still pushes to the same place as current. A repository-local key
// with no push URL (the target was linked before a remote was known) moves to the forge
// repository it now pushes to, unless another target already writes there;
// any other change is a different destination. An error (the targets lock
// busy) decides nothing: the caller retries later.
func sessionCopyDestStill(ctx context.Context, keySHA, commonDir, recorded, current string) (bool, error) {
	if recorded == current {
		return true, nil
	}
	if recorded != "dir:"+commonDir || !strings.HasPrefix(current, "repo:") {
		return false, nil
	}
	moved := false
	err := updateSessionCopyTargets(ctx, keySHA, func(f *sessionCopyTargets) (bool, error) {
		t := f.target(commonDir)
		if t == nil || t.State != copyActive || t.Dest != recorded {
			return false, nil
		}
		for _, other := range f.Targets {
			if other.CommonDir != commonDir && other.State == copyActive && sameSessionCopyDest(other.Dest, current) {
				return false, nil
			}
		}
		t.Dest, moved = current, true
		return true, nil
	})
	return moved, err
}

// ErrSessionCopyNotTarget reports a copy child asked to write somewhere the
// session's targets file does not list as active.
var ErrSessionCopyNotTarget = errors.New("not an active session copy target")

// WriteSessionRefCopy is the copy child's work: it writes the session's copy
// into the repository it runs in and reports whether it committed. It trusts
// only the targets file: the repository must be listed there, active, and
// opened from a worktree the session committed from. It re-checks every
// repository gate, fails closed on redaction, and never creates the personal
// store or a logID: no personal ref, nothing to copy.
func WriteSessionRefCopy(ctx context.Context, req SessionCopyRequest) (bool, error) {
	key, err := cpkg.SessionRefKey(req.Agent, req.SessionID)
	if err != nil {
		return false, err //nolint:wrapcheck // names the agent or session ID
	}
	if !settings.SessionCopiesOn(ctx) {
		return false, nil
	}
	keySHA := cpkg.SessionKeyHash(key)
	worktree, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return false, fmt.Errorf("session copy outside a repository: %w", err)
	}
	commonDir, err := gitdir.CommonDir(ctx)
	if err != nil {
		return false, fmt.Errorf("session copy: %w", err)
	}
	worktree, commonDir = resolvedPath(worktree), resolvedPath(commonDir)
	if commonDir != req.CommonDir {
		return false, fmt.Errorf("%w: the working directory is another repository", ErrSessionCopyNotTarget)
	}
	f, ok, err := readSessionCopyTargets(keySHA)
	if err != nil {
		return false, err
	}
	t := f.target(commonDir)
	if !ok || t == nil || t.State != copyActive || !slices.Contains(t.Worktrees, worktree) {
		return false, ErrSessionCopyNotTarget
	}
	release, ok, err := lockSessionCopy(ctx, key+"\x00"+commonDir)
	if err != nil || !ok {
		return false, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, SessionCopyWorkTimeout)
	defer cancel()

	// A read failure leaves the target as it is: the next write retries.
	verdict, err := sessionCopyRepoVerdict(ctx, worktree, commonDir)
	if err != nil {
		return false, fmt.Errorf("read the repository's settings: %w", err)
	}
	if verdict.state != copyActive {
		stopSessionCopyTarget(ctx, keySHA, commonDir, verdict)
		return false, nil
	}
	if same, err := sessionCopyDestStill(ctx, keySHA, commonDir, t.Dest, verdict.dest); err != nil {
		return false, err
	} else if !same {
		stopSessionCopyTarget(ctx, keySHA, commonDir, verdict)
		return false, nil
	}
	snap, logID, found, err := readPersonalSessionTip(ctx, req.Agent, req.SessionID)
	if err != nil || !found {
		return false, err
	}
	body := snap.Transcript
	if len(body) == 0 {
		return false, nil
	}
	// Turns run in other repositories get their rules first; then the
	// session's paths outside this repository are dropped.
	body = redactForeignTurns(ctx, body, t.Worktrees, commonDir, foreignCache{keySHA: keySHA, commonDir: commonDir})
	body = stripOutsidePaths(body, t.Worktrees)
	if err := EnsureRedactionConfigured(ctx); err != nil {
		return false, fmt.Errorf("redaction: %w", err)
	}
	if err := RedactionRulesUnloaded(); err != nil {
		return false, fmt.Errorf("redaction rules not applied: %w", err)
	}
	repo, err := OpenRepository(ctx)
	if err != nil {
		return false, fmt.Errorf("open the repository: %w", err)
	}
	defer repo.Close()
	redacted, err := cpkg.RedactTranscriptCached(ctx, repo, sessionCopyCacheKey(keySHA), body, redactSessionJSONLBytes)
	if err != nil {
		return false, fmt.Errorf("redact the transcript: %w", err)
	}
	var prompts []string
	if ag, err := agent.Get(req.Agent); err == nil {
		prompts = sessionPrompts(ctx, ag, body)
	}
	ref, err := cpkg.SessionRefName(req.Agent, req.SessionID, logID)
	if err != nil {
		return false, err //nolint:wrapcheck // names the part
	}
	wrote, err := cpkg.WriteSessionRef(ctx, repo, ref, cpkg.SessionRefContent{
		SessionID: req.SessionID, Agent: snap.Meta.Agent, AgentName: req.Agent, LogID: logID,
		StartedAt: snap.Meta.StartedAt, Ended: snap.Meta.Ended, Turns: len(prompts),
		// The whole session's, even when turns were left out of this copy:
		// every copy says the same, so count a session once by its ID.
		TokenUsage: snap.Meta.TokenUsage,
		Prompt:     cpkg.RedactedJoinedPrompts(prompts), Transcript: redacted,
		// Without the CLI version, unlike the personal store's default: an
		// upgrade must not rewrite and re-push every copy.
		Ruleset: redact.ConfigFingerprint(),
		Writer:  t.Writer, ParentlessRewrite: true,
	})
	if err != nil {
		return false, fmt.Errorf("write the session copy: %w", err)
	}
	if err := queueSessionCopy(ctx, repo, ref, t.PushedTip); err != nil {
		return wrote, err
	}
	// A write is activity: it keeps the targets file from being collected.
	_ = updateSessionCopyTargets(ctx, keySHA, func(*sessionCopyTargets) (bool, error) { return wrote, nil }) //nolint:errcheck // best effort; the next write retries
	gcSessionCopyTargets(ctx, time.Now())
	return wrote, nil
}

// readPersonalSessionTip reads the personal store's ref for the session
// without creating the store or minting a logID.
func readPersonalSessionTip(ctx context.Context, agentName types.AgentName, sessionID string) (cpkg.SessionRefSnapshot, string, bool, error) {
	root, err := openPersonalStoreDir(false)
	if err != nil {
		return cpkg.SessionRefSnapshot{}, "", false, nil // no store: nothing to copy
	}
	defer root.Close()
	store, err := openExistingPersonalStore(root)
	if err != nil || store == nil {
		return cpkg.SessionRefSnapshot{}, "", false, err
	}
	defer store.Close()
	dir := filepath.Join(root.Name(), personalStoreRepo)
	// Named with --git-dir: safe.bareRepository=explicit refuses to discover
	// the bare store from its directory.
	ref, logID, found, err := cpkg.FindSessionRef(gitrepo.WithExplicitGitDir(ctx, dir), dir, agentName, sessionID)
	if err != nil || !found {
		return cpkg.SessionRefSnapshot{}, "", false, err //nolint:wrapcheck // checkpoint names the step
	}
	snap, ok, err := cpkg.ReadSessionRefTip(store, ref)
	if err != nil || !ok {
		return cpkg.SessionRefSnapshot{}, "", false, err //nolint:wrapcheck // checkpoint names the ref
	}
	return snap, logID, true, nil
}

// lockSessionCopy takes the copy run lock keyed key. ok is false when
// another copy already waits for it: that one runs after the current one
// and reads the newest tip. Unlike a personal write at turn end, the waiter
// does not give up after sessionRefLockTimeout but outwaits the holder
// (sessionCopyLockWait).
func lockSessionCopy(ctx context.Context, key string) (release func(), ok bool, err error) {
	return lockSessionRun(ctx, key, false, sessionCopyLockWait)
}

// stopSessionCopyTarget records that the repository no longer takes the
// copy (verdict says why) and deletes its local copy ref.
func stopSessionCopyTarget(ctx context.Context, keySHA, commonDir string, verdict sessionCopyVerdict) {
	state, reason := verdict.state, verdict.reason
	switch state {
	case copyActive:
		state, reason = copyDestChanged, "the repository's checkpoint destination changed after the session committed here"
	case "":
		state, reason = copyDropped, "the repository no longer takes session copies (its settings refuse them or turned pushes off)"
	case copySkippedBranchBackend, copySkippedCheckpointRemote, copySharedDestination, copyDestChanged, copyRejected, copyDropped:
	}
	_ = updateSessionCopyTargets(ctx, keySHA, func(f *sessionCopyTargets) (bool, error) { //nolint:errcheck // best effort; the next run retries
		t := f.target(commonDir)
		if t == nil {
			return false, nil
		}
		t.State, t.Reason = state, reason
		return true, nil
	})
	if state == copyDestChanged {
		return
	}
	if repo, err := OpenRepository(ctx); err == nil {
		deleteSessionCopyRefs(ctx, repo, keySHA)
		_ = repo.Close()
	}
}

// stripOutsidePaths drops the fields that say where a transcript line's turn
// ran when that folder (lineCwd) is outside every one of roots: they would
// publish the user's directory layout and other repositories' branches and
// remotes. That is the top-level cwd and gitBranch, or for a Codex
// session_meta or turn_context line the payload's cwd and git. Lines that are
// not JSON objects stay as they are.
func stripOutsidePaths(data []byte, roots []string) []byte {
	var out bytes.Buffer
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i+1], data[i+1:]
		} else {
			data = nil
		}
		out.Write(stripLineOutsidePaths(line, roots))
	}
	return out.Bytes()
}

func stripLineOutsidePaths(line []byte, roots []string) []byte {
	cwd, ok := lineCwd(line)
	if !ok || insideAny(cwd, roots) {
		return line
	}
	if _, topLevel := topLevelCwd(line); !topLevel {
		return codex.StripRolloutLineLocation(line)
	}
	body := bytes.TrimRight(line, "\r\n")
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return line
	}
	delete(obj, "cwd")
	delete(obj, "gitBranch")
	stripped, err := json.Marshal(obj)
	if err != nil {
		return line
	}
	return append(stripped, line[len(body):]...)
}

func insideAny(p string, roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return paths.IsSubpath(root, filepath.Clean(p)) })
}

// queueSessionCopy queues ref for push unless the remote already has its tip.
func queueSessionCopy(ctx context.Context, repo *git.Repository, ref plumbing.ReferenceName, pushedTip string) error {
	r, err := repo.Reference(ref, true)
	if err != nil {
		return fmt.Errorf("read %s: %w", ref, err)
	}
	if r.Hash().String() == pushedTip {
		return nil
	}
	queue, err := cpkg.SessionRefPushQueueForRepo(ctx, repo)
	if err != nil {
		return err //nolint:wrapcheck // checkpoint names the step
	}
	if err := queue.EnqueueRef(repo, ref); err != nil {
		return fmt.Errorf("queue the session copy for push: %w", err)
	}
	return nil
}

// deleteSessionCopyRefs deletes this repository's local refs of the session
// keyed keySHA, and their queue entries, so no later push (a mirror push or
// a re-enabled copy) sends them. Copies already pushed stay on the remote.
func deleteSessionCopyRefs(ctx context.Context, repo *git.Repository, keySHA string) {
	prefix := cpkg.SessionRefDirForHash(keySHA)
	refs, err := repo.References()
	if err != nil {
		return
	}
	var names []plumbing.ReferenceName
	_ = refs.ForEach(func(r *plumbing.Reference) error { //nolint:errcheck // the callback never fails
		if strings.HasPrefix(r.Name().String(), prefix) {
			names = append(names, r.Name())
		}
		return nil
	})
	refs.Close()
	for _, name := range names {
		if err := repo.Storer.RemoveReference(name); err != nil {
			logging.Debug(ctx, "could not delete a local session copy ref", slog.String("error", err.Error()))
		}
	}
	dropQueuedSessionCopies(ctx, repo, func(e cpkg.PushQueueEntry) bool {
		return strings.HasPrefix(e.Ref.String(), prefix)
	})
}

// dropQueuedSessionCopies removes the queued session copies drop selects.
func dropQueuedSessionCopies(ctx context.Context, repo *git.Repository, drop func(cpkg.PushQueueEntry) bool) {
	queue, err := cpkg.SessionRefPushQueueForRepo(ctx, repo)
	if err != nil {
		return
	}
	entries, err := queue.PeekEntries()
	if err != nil {
		return
	}
	var dropping []cpkg.PushQueueEntry
	for _, e := range entries {
		if drop(e) {
			dropping = append(dropping, e)
		}
	}
	if err := queue.RemoveEntries(dropping); err != nil {
		logging.Debug(ctx, "could not drop queued session copies", slog.String("error", err.Error()))
	}
}

// reconcileSessionCopies deletes the local copy refs this repository must
// not push: every one when copies are off, otherwise each whose session does
// not list this repository as an active target (stopped, or its targets file
// collected). Nothing runs for a user who never had a session copy. Best
// effort: a targets file that cannot be read keeps its refs.
func reconcileSessionCopies(ctx context.Context, repo *git.Repository, commonDir string) {
	root, err := openSessionCopyTargetsDir(false)
	if err != nil {
		return
	}
	defer root.Close()
	off := !settings.SessionCopiesOn(ctx)
	worktree, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	refs, err := gitrepo.ListRefs(ctx, worktree, cpkg.SessionRefPrefix)
	if err != nil {
		return
	}
	stale := map[string]bool{}
	for name := range refs {
		keySHA, ok := cpkg.SessionRefKeyHash(name)
		if !ok {
			continue
		}
		if _, seen := stale[keySHA]; seen {
			continue
		}
		f, found, err := readSessionCopyTargetsIn(root, keySHA)
		if err != nil {
			stale[keySHA] = off
			continue
		}
		var t *sessionCopyTarget
		if found {
			t = f.target(commonDir)
		}
		stale[keySHA] = off || t == nil || t.State != copyActive
	}
	for keySHA, drop := range stale {
		if drop {
			deleteSessionCopyRefs(ctx, repo, keySHA)
		}
	}
	if off {
		dropQueuedSessionCopies(ctx, repo, func(cpkg.PushQueueEntry) bool { return true })
	}
}

// SessionCopySpawn is one copy child a personal store write starts.
type SessionCopySpawn struct {
	Worktree string
	Request  SessionCopyRequest
}

// SessionCopySpawns returns the copy children to start after the personal
// store wrote (or tried to write) the session: one per active target, in a
// worktree of it that still exists. Nothing when copies are off.
func SessionCopySpawns(ctx context.Context, agentName types.AgentName, sessionID string) []SessionCopySpawn {
	key, err := cpkg.SessionRefKey(agentName, sessionID)
	if err != nil || !settings.SessionCopiesOn(ctx) {
		return nil
	}
	f, ok, err := readSessionCopyTargets(cpkg.SessionKeyHash(key))
	if err != nil || !ok {
		return nil
	}
	var spawns []SessionCopySpawn
	for _, t := range f.Targets {
		if t.State != copyActive {
			continue
		}
		for _, wt := range t.Worktrees {
			// A worktree that still opens the same repository: a removed
			// linked worktree, or a path reused by another clone, is skipped.
			if cd, err := gitdir.CommonDirForPath(ctx, wt); err == nil && resolvedPath(cd) == t.CommonDir {
				spawns = append(spawns, SessionCopySpawn{Worktree: wt, Request: SessionCopyRequest{Agent: agentName, SessionID: sessionID, CommonDir: t.CommonDir}})
				break
			}
		}
	}
	return spawns
}

// StartSessionCopies starts the copy children SessionCopySpawns returns.
func StartSessionCopies(ctx context.Context, agentName types.AgentName, sessionID string) {
	for _, s := range SessionCopySpawns(ctx, agentName, sessionID) {
		spawnSessionCopy(s.Worktree, s.Request)
	}
}
