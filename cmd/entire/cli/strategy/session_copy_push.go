package strategy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
)

// Pushing session copies. Copies wait in the repository's own session ref
// queue (checkpoint.SessionRefPushQueueForRepo), never the checkpoint queue:
// a checkpoint ref that is not a fast-forward is fetched and replayed, which
// is wrong for a single-writer snapshot. The user's push never carries them
// itself: pre-push, after every checkpoint gate passed, starts the detached
// worker (DrainSessionCopies), which pushes each queued ref on its own
// porcelain status to where checkpoints went. Nothing is pushed before the
// user's one-time acknowledgement (settings.SessionCopies.Acknowledged).

// SessionCopyPushCmdName is the hidden detached worker that pushes copies.
const SessionCopyPushCmdName = "__session_ref_push"

// sessionCopyPushLock and sessionCopyPushWait, in the git common directory,
// admit one worker and one waiting behind it.
const (
	sessionCopyPushLock = "entire-session-ref-push.lock"
	sessionCopyPushWait = "entire-session-ref-push.wait"
)

// sessionCopyPushChunk bounds the refs one git push carries.
const sessionCopyPushChunk = 100

// sessionCopyFetchPrefix is where a non-fast-forward's remote tip is fetched
// to: per session, apart from checkpoint recovery's temporary refs.
const sessionCopyFetchPrefix = "refs/entire-fetch-tmp/session-copy/"

// spawnSessionCopyPush starts the worker in worktree for the configured
// remote remoteName: a name, never a URL, which can carry credentials. A
// variable so tests can record spawns.
var spawnSessionCopyPush = func(worktree, remoteName string) {
	execx.SpawnDetachedEnv(worktree, sessionCopyPushEnv(), SessionCopyPushCmdName, "--remote", remoteName)
}

// sessionCopyPushEnv is the worker's environment: no repository selectors,
// no one-off git config (an Authorization header set with -c for the user's
// push must not travel elsewhere), and no prompts.
func sessionCopyPushEnv() []string {
	var env []string
	stores := gitrepo.NativeReadSelectorEnvVars()
	for _, kv := range gitrepo.EnvWithoutRepoOverrides() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(stores, name) || name == "GIT_CONFIG_PARAMETERS" || name == "GIT_CONFIG_COUNT" ||
			strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never", "SSH_ASKPASS_REQUIRE=never")
}

// prePushSessionCopies runs at the end of the git-refs pre-push, after every
// checkpoint gate for this push passed: it deletes the copies this
// repository must not push, asks for the acknowledgement once, and starts
// the worker. It never fails the push.
func prePushSessionCopies(ctx context.Context, repo *git.Repository, ps pushSettings, fromGitHook bool) {
	commonDir, err := cpkg.RepositoryCommonDir(repo)
	if err != nil {
		return
	}
	reconcileSessionCopies(ctx, repo, resolvedPath(commonDir))
	queued := queuedSessionCopies(ctx, repo)
	if queued == 0 {
		return
	}
	c, err := settings.LoadSessionCopies(ctx)
	if err != nil || !c.Enabled() {
		return
	}
	if !c.Acknowledged() && !askSessionCopyShare(ctx, fromGitHook, queued) {
		return
	}
	if !isConfiguredRemote(ctx, ps.remote) {
		return
	}
	if held := sessionCopyPushHeld(ctx, repo, ps); held != "" {
		fmt.Fprintf(stderrWriter, "[entire] %d session %s not pushed: %s.\n", queued, pluralWord(queued, "copy", "copies"), held)
		return
	}
	worktree, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	spawnSessionCopyPush(worktree, ps.remote)
}

// queuedSessionCopies counts the session copies waiting to push.
func queuedSessionCopies(ctx context.Context, repo *git.Repository) int {
	queue, err := cpkg.SessionRefPushQueueForRepo(ctx, repo)
	if err != nil {
		return 0
	}
	entries, err := queue.PeekEntries()
	if err != nil {
		return 0
	}
	return len(entries)
}

// SessionCopyShareRemedy is the non-interactive way to acknowledge sharing.
const SessionCopyShareRemedy = "entire personal-repo share-copies --yes"

// sessionCopyQuestion is the acknowledgement question; it takes the timeout.
const sessionCopyQuestion = `
A session started outside this repository made commits here. Entire can push
a copy of the whole session with this repository's checkpoints, so this
repository's readers can see it. The copy includes every turn of the session,
also work it does in other folders and repositories. Each copy is redacted with your rules and this
repository's; turns whose working folder is in another repository also
with that repository's rules, or left out if they cannot be applied (work
reached from another folder, by path, gets only your rules and this
repository's). Your answer applies to every repository, now and later.

  [s] Share session copies
  [m] Keep marker checkpoints only (the commits stay linked; no transcript)
  [n] Not now (copies stay on this machine)

Choice [s/m/n] (%s, default n): `

// sessionCopyQuestionTimeout bounds the wait for an answer.
const sessionCopyQuestionTimeout = 60 * time.Second

type sessionCopyAnswer int

const (
	sessionCopyAnswerNotNow sessionCopyAnswer = iota
	sessionCopyAnswerShare
	sessionCopyAnswerMarkerOnly
)

// askSessionCopyQuestion shows the question; tests replace it.
var askSessionCopyQuestion = askSessionCopyQuestionTTY

func askSessionCopyQuestionTTY() sessionCopyAnswer {
	if interactive.UnderTest() {
		return sessionCopyAnswerNotNow
	}
	tty, err := interactive.OpenPromptTTY()
	if err != nil {
		return sessionCopyAnswerNotNow
	}
	defer tty.Close()
	fmt.Fprintf(tty, sessionCopyQuestion, sessionCopyQuestionTimeout)
	return readSessionCopyAnswer(tty, sessionCopyQuestionTimeout)
}

func readSessionCopyAnswer(r io.Reader, timeout time.Duration) sessionCopyAnswer {
	line, err := readPromptAnswer(r, timeout)
	if err != nil {
		return sessionCopyAnswerNotNow
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "s", "share":
		return sessionCopyAnswerShare
	case "m", "marker":
		return sessionCopyAnswerMarkerOnly
	default:
		return sessionCopyAnswerNotNow
	}
}

// askSessionCopyShare asks a person at a terminal whether copies may be
// shared, saves the answer, and reports whether this push may send them.
// Without a terminal it says once how to share them.
func askSessionCopyShare(ctx context.Context, fromGitHook bool, queued int) bool {
	if !fromGitHook || !interactive.CanPromptInteractively() {
		fmt.Fprintf(stderrWriter, "[entire] %d session %s from outside this repository held on this machine. To push them with checkpoints: %s\n",
			queued, pluralWord(queued, "copy", "copies"), SessionCopyShareRemedy)
		return false
	}
	switch askSessionCopyQuestion() {
	case sessionCopyAnswerShare:
		if err := settings.SaveSessionCopies(ctx, true, time.Now()); err != nil {
			fmt.Fprintf(stderrWriter, "[entire] Session copies not pushed: could not save the answer: %v\n", err)
			return false
		}
		fmt.Fprintln(stderrWriter, "[entire] Session copies: shared. Stop with: entire personal-repo share-copies --off")
		return true
	case sessionCopyAnswerMarkerOnly:
		if err := settings.SaveSessionCopies(ctx, false, time.Now()); err != nil {
			fmt.Fprintf(stderrWriter, "[entire] Could not save the answer: %v\n", err)
			return false
		}
		fmt.Fprintln(stderrWriter, "[entire] Session copies: off; commits keep their marker checkpoints.")
		if repo, err := OpenRepository(ctx); err == nil {
			if commonDir, err := cpkg.RepositoryCommonDir(repo); err == nil {
				reconcileSessionCopies(ctx, repo, resolvedPath(commonDir))
			}
			_ = repo.Close()
		}
		return false
	case sessionCopyAnswerNotNow:
	}
	return false
}

func pluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// warnSkippedSessionCopies prints, once per session and repository, why a
// session from outside the repository that committed here got no copy. The
// post-commit hook that records the skip cannot print it (its output is
// discarded), so the next push does.
func warnSkippedSessionCopies(ctx context.Context) {
	commonDir, err := gitdir.CommonDir(ctx)
	if err != nil {
		return
	}
	commonDir = resolvedPath(commonDir)
	for _, f := range sessionCopyTargetsFor(commonDir) {
		t := f.target(commonDir)
		if t.Warned {
			continue
		}
		msg := skippedSessionCopyMessage(t.State)
		if msg == "" {
			continue
		}
		fmt.Fprintln(stderrWriter, "[entire] "+msg)
		_ = updateSessionCopyTargets(ctx, f.KeySHA, func(cur *sessionCopyTargets) (bool, error) { //nolint:errcheck // a failure only repeats the warning
			if ct := cur.target(commonDir); ct != nil && !ct.Warned {
				ct.Warned = true
				return true, nil
			}
			return false, nil
		})
	}
}

// skippedSessionCopyMessage explains a skipped target, or "".
func skippedSessionCopyMessage(state sessionCopyState) string {
	switch state {
	case copySkippedBranchBackend:
		return "A session started outside this repository committed here, but its transcript was not copied: this repository stores checkpoints on the git-branch backend. Switch to the refs backend (the default): entire doctor migrate-checkpoints"
	case copySkippedCheckpointRemote:
		return "A session started outside this repository committed here; its commits are linked, but its transcript was not copied: this repository's checkpoint_remote cannot be used, so its checkpoints stay on this machine. See why: entire status"
	case copyActive, copySharedDestination, copyDestChanged, copyRejected, copyDropped:
	}
	return ""
}

// checkOuterPushSessionCopies refuses a push of the user's own that sends
// session copies (a `git push --mirror`, or refs/entire/* named) while they
// may not be pushed: copies off or not acknowledged, or checkpoints held by
// the manual policy.
func checkOuterPushSessionCopies(ctx context.Context, lines []PrePushRef) error {
	var name string
	for _, line := range lines {
		for _, ref := range []string{line.LocalRef, line.RemoteRef} {
			if strings.HasPrefix(ref, cpkg.SessionRefPrefix) {
				name = ref
			}
		}
	}
	if name == "" {
		return nil
	}
	why := ""
	if c, err := settings.LoadSessionCopies(ctx); err != nil || !c.Acknowledged() {
		why = "session copies have not been shared (" + SessionCopyShareRemedy + ")"
	} else if reason, held := checkpointsHeldBecause(ctx); held {
		why = reason
	}
	if why == "" {
		return nil
	}
	return fmt.Errorf("%w: this push includes %s, and %s. Leave refs/entire/sessions/ out of this push (avoid --mirror)",
		ErrOuterPushCarriesHeldCheckpoints, name, why)
}

// SessionCopyPushResult is what one worker run did.
type SessionCopyPushResult struct {
	Pushed, Failed int
	// Held says why nothing was pushed, when that was on purpose.
	Held string
}

// DrainSessionCopies is the worker's work: it pushes the repository's queued
// session copies to where a push to remoteName sends checkpoints, after
// checking every push-time gate again. One worker runs at a time per
// repository and one waits; any other exits. A ref the remote takes leaves
// the queue; a non-fast-forward is pushed with a lease only over a remote
// tip this machine wrote for the session; anything else stays queued, and a
// target whose ref is rejected maxSessionCopyRejections times stops.
func DrainSessionCopies(ctx context.Context, remoteName string) (SessionCopyPushResult, error) {
	var res SessionCopyPushResult
	ctx = remote.WithNonInteractiveSSH(ctx)
	repo, err := OpenRepository(ctx)
	if err != nil {
		return res, fmt.Errorf("open the repository: %w", err)
	}
	defer repo.Close()
	commonDir, err := cpkg.RepositoryCommonDir(repo)
	if err != nil {
		return res, fmt.Errorf("session copies: %w", err)
	}
	commonDir = resolvedPath(commonDir)
	if !isConfiguredRemote(ctx, remoteName) {
		return res, fmt.Errorf("session copies: %q is not a configured remote", remoteName)
	}
	// The gates are read after the lock: a worker may wait for it, and the
	// user may turn copies off meanwhile.
	release, err := lockSessionCopyPush(ctx, commonDir)
	if errors.Is(err, errSessionCopyPushWaiting) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	defer release()
	if c, err := settings.LoadSessionCopies(ctx); err != nil || !c.Enabled() {
		reconcileSessionCopies(ctx, repo, commonDir)
		res.Held = "session copies are off"
		return res, nil
	} else if !c.Acknowledged() {
		res.Held = "session copies have not been shared"
		return res, nil
	}
	// OPF is a per-process redaction setting: read it here, in the worker.
	if err := EnsureRedactionConfigured(ctx); err != nil {
		res.Held = "redaction is not configured: " + err.Error()
		return res, nil
	}
	ps := resolvePushSettings(ctx, remoteName)
	if res.Held = sessionCopyPushHeld(ctx, repo, ps); res.Held != "" {
		return res, nil
	}
	sync, err := ResolveCheckpointSyncRemote(ctx)
	if err != nil {
		return res, fmt.Errorf("session copies: %w", err)
	}
	worktree, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return res, fmt.Errorf("session copies: %w", err)
	}
	queue, err := cpkg.SessionRefPushQueueForRepo(ctx, repo)
	if err != nil {
		return res, err //nolint:wrapcheck // checkpoint names the step
	}
	entries, err := queue.DrainEntries()
	if err != nil || len(entries) == 0 {
		return res, err //nolint:wrapcheck // checkpoint names the step
	}
	// Keyed as the link keyed it: the checkpoint_remote's repository, else
	// the sync remote's, which the held gate proved this push reaches. A
	// push whose checkpoints go elsewhere than the sync remote's (the
	// checkpoint_remote applies to one remote and not the other) leaves the
	// copies for a push through the sync remote.
	dest := sessionCopyDestKey(ctx, worktree, ps, sync.Name, commonDir)
	if remoteName != sync.Name && dest != sessionCopyDestKey(ctx, worktree, resolvePushSettings(ctx, sync.Name), sync.Name, commonDir) {
		res.Held = "this push's checkpoints go elsewhere than " + sync.Name + "'s; copies wait for a push to " + sync.Name
		return res, nil
	}
	target, err := sessionCopyPushTarget(ctx, worktree, ps)
	if err != nil {
		res.Held = "could not resolve where checkpoints go: " + err.Error()
		return res, nil
	}
	d := sessionCopyDrain{
		repo: repo, queue: queue, worktree: worktree, commonDir: commonDir,
		target: target, dest: dest,
	}
	pushing := d.admit(ctx, entries)
	for start := 0; start < len(pushing); start += sessionCopyPushChunk {
		chunk := pushing[start:min(start+sessionCopyPushChunk, len(pushing))]
		if err := d.pushChunk(ctx, chunk, &res); err != nil {
			return res, err
		}
	}
	return res, nil
}

// sessionCopyPushTarget resolves, once, where the copies go: the URL the
// checkpoint refs use (resolveRefsPushDestination), a remote name turned into
// its first push URL here (an error when it has none), so the push, the takeover fetch and the lease all
// use the URL the destination key was derived for, never one git resolves
// again from the name.
func sessionCopyPushTarget(ctx context.Context, worktree string, ps pushSettings) (string, error) {
	// Only the remote name itself is looked up: a checkpoint_remote, or one
	// of several push URLs the checkpoint push already chose, is used as
	// given, whatever its spelling (a path or an ssh alias is no URL).
	dest := resolveRefsPushDestination(ctx, ps)
	target := dest.target
	if dest.checkpointRemote || dest.ignoredPushURLs > 0 || remote.IsURL(target) {
		return target, nil
	}
	// Read as sessionCopyDestKey reads it.
	urls, err := gitremote.GetPushURLsInDir(ctx, worktree, gitrepo.EnvWithoutRepoOverrides(), target)
	if err != nil {
		return "", fmt.Errorf("push URL of %s: %w", target, err)
	}
	if len(urls) == 0 {
		return "", fmt.Errorf("%s has no push URL", target)
	}
	return urls[0], nil
}

// sessionCopyPushHeld says why copies may not go with a push to ps, or "".
// These are the gates the checkpoint push applies, checked again because the
// worker runs later and on its own.
func sessionCopyPushHeld(ctx context.Context, repo *git.Repository, ps pushSettings) string {
	switch {
	case ps.pushDisabled:
		return "checkpoint pushes are off (push_sessions=false)"
	case !ps.primaryIsRefs:
		return "checkpoints use the git-branch backend"
	case ps.withheld != nil:
		return "the checkpoint_remote cannot be used, so checkpoints stay on this machine"
	case redact.OPFEnabled():
		return "OPF re-redaction does not cover session copies"
	// With a checkpoint_remote, checkpoints go there from any push remote.
	case !ps.hasCheckpointURL() && !checkpointSyncAllowedForRemote(ctx, ps.remote, ""):
		return "checkpoints do not sync to this remote"
	}
	if auto, err := automaticCheckpointDelivery(repo); err != nil || !auto {
		return "the checkpoint push policy holds checkpoints"
	}
	if s, err := settings.Load(ctx); err != nil || s.RefusesSessionCopies() {
		return "this repository refuses session copies"
	}
	return ""
}

// sessionCopyPushWaitTimeout bounds a worker's wait for the running one, well
// inside the command's own timeout so a waiter still has time to push.
const sessionCopyPushWaitTimeout = 2 * time.Minute

// errSessionCopyPushWaiting reports another worker already waiting for the
// lock: it will push what this one would have.
var errSessionCopyPushWaiting = errors.New("another session copy push is waiting")

// lockSessionCopyPush takes the worker lock, or returns
// errSessionCopyPushWaiting when another worker already waits.
func lockSessionCopyPush(ctx context.Context, commonDir string) (func(), error) {
	root, err := gitdir.OpenAt(commonDir)
	if err != nil {
		return nil, fmt.Errorf("open the git common directory: %w", err)
	}
	release, err := flock.TryAcquireIn(root, sessionCopyPushLock)
	if err == nil {
		return release, nil
	}
	if !errors.Is(err, flock.ErrLocked) {
		return nil, fmt.Errorf("lock the session copy push: %w", err)
	}
	releaseWait, err := flock.TryAcquireIn(root, sessionCopyPushWait)
	if errors.Is(err, flock.ErrLocked) {
		return nil, errSessionCopyPushWaiting
	}
	if err != nil {
		return nil, fmt.Errorf("lock the session copy push: %w", err)
	}
	defer releaseWait()
	waitCtx, cancel := context.WithTimeout(ctx, sessionCopyPushWaitTimeout)
	defer cancel()
	release, err = flock.AcquireContextIn(waitCtx, root, sessionCopyPushLock)
	if err != nil {
		return nil, fmt.Errorf("wait for the session copy push: %w", err)
	}
	return release, nil
}

// sessionCopyDrain is one worker run's state.
type sessionCopyDrain struct {
	repo      *git.Repository
	queue     *cpkg.PushQueue
	worktree  string
	commonDir string
	// target is passed to git push and fetch: the checkpoint destination.
	target string
	// dest is target's key, compared with each target's link-time key.
	dest string
}

// queuedCopy is one ref to push.
type queuedCopy struct {
	entry  cpkg.PushQueueEntry
	keySHA string
	tip    plumbing.Hash
}

// admit returns the queued refs that may go to this destination, dropping
// the entries of targets that are gone or stopped and marking a target whose
// destination changed. A targets file that cannot be read or updated now
// (the lock busy) keeps its entries queued, unpushed, for the next drain.
func (d *sessionCopyDrain) admit(ctx context.Context, entries []cpkg.PushQueueEntry) []queuedCopy {
	var admitted []queuedCopy
	var drop []cpkg.PushQueueEntry
	for _, e := range entries {
		keySHA, ok := cpkg.SessionRefKeyHash(e.Ref)
		var f sessionCopyTargets
		var found bool
		if ok {
			var err error
			if f, found, err = readSessionCopyTargets(keySHA); err != nil {
				continue
			}
		}
		var t *sessionCopyTarget
		if found {
			t = f.target(d.commonDir)
		}
		ref, refErr := d.repo.Reference(e.Ref, true)
		if t == nil || t.State != copyActive || refErr != nil {
			drop = append(drop, e)
			continue
		}
		same, err := sessionCopyDestStill(ctx, keySHA, d.commonDir, t.Dest, d.dest)
		switch {
		case err != nil:
			continue
		case !same:
			_ = updateSessionCopyTargets(ctx, keySHA, func(cur *sessionCopyTargets) (bool, error) { //nolint:errcheck // reported again next run
				if ct := cur.target(d.commonDir); ct != nil && ct.State == copyActive {
					ct.State, ct.Reason = copyDestChanged, "the repository's checkpoint destination changed after the session committed here"
					return true, nil
				}
				return false, nil
			})
		default:
			admitted = append(admitted, queuedCopy{entry: e, keySHA: keySHA, tip: ref.Hash()})
		}
	}
	if err := d.queue.RemoveEntries(drop); err != nil {
		logging.Debug(ctx, "could not drop stale session copies from the queue", slog.String("error", err.Error()))
	}
	return admitted
}

// pushChunk pushes chunk non-force and settles each ref on its own status.
// It returns an error only when git never reached the remote, which stops
// the run with the rest queued.
func (d *sessionCopyDrain) pushChunk(ctx context.Context, chunk []queuedCopy, res *SessionCopyPushResult) error {
	specs := make([]string, 0, len(chunk))
	for _, c := range chunk {
		specs = append(specs, c.tip.String()+":"+c.entry.Ref.String())
	}
	out, pushErr := remote.PushWithOptions(ctx, remote.PushOptions{Remote: d.target, RefSpecs: specs, Dir: d.worktree})
	status := parsePorcelainPush(out.Output)
	reached := false
	for _, c := range chunk {
		st, ok := status[c.entry.Ref]
		switch {
		case ok && st.landed:
			reached = true
			d.landed(ctx, c, res)
		case ok && isNonFastForwardRejection(st.summary):
			reached = true
			d.takeover(ctx, c, res)
		case ok:
			reached = true
			d.rejected(ctx, c, st.summary, res)
		default:
			res.Failed++
		}
	}
	if pushErr != nil && !reached {
		return fmt.Errorf("push session copies to %s: %w", remote.RedactURLOrPath(d.target), pushErr)
	}
	return nil
}

// landed records a delivered ref.
func (d *sessionCopyDrain) landed(ctx context.Context, c queuedCopy, res *SessionCopyPushResult) {
	res.Pushed++
	if err := d.queue.RemoveEntries([]cpkg.PushQueueEntry{c.entry}); err != nil {
		logging.Debug(ctx, "could not clear a pushed session copy from the queue", slog.String("error", err.Error()))
	}
	_ = updateSessionCopyTargets(ctx, c.keySHA, func(f *sessionCopyTargets) (bool, error) { //nolint:errcheck // only re-pushes an up-to-date ref
		t := f.target(d.commonDir)
		if t == nil {
			return false, nil
		}
		t.PushedTip, t.Rejections = c.tip.String(), 0
		return true, nil
	})
}

// pushedTo is where a push to d.target delivers: the target itself when it
// is a URL, else its remote's (first) push URL, so a takeover reads the tip
// from the repository the copy was pushed to even when the remote's pushurl
// differs from its fetch URL. When git cannot say, the target as given.
func (d *sessionCopyDrain) pushedTo(ctx context.Context) string {
	if remote.IsURL(d.target) {
		return d.target
	}
	if urls, err := remote.GetPushURLs(ctx, d.target); err == nil && len(urls) > 0 {
		return urls[0]
	}
	return d.target
}

// takeover handles a non-fast-forward: the copy was rewritten (a parentless
// commit), or this machine's history for it was lost (a reclone). The
// remote tip is fetched to a temporary ref; when this machine wrote it for
// the session, the ref is pushed with a lease on that tip. A remote tip
// anyone else wrote is never overwritten: it counts as a rejection.
func (d *sessionCopyDrain) takeover(ctx context.Context, c queuedCopy, res *SessionCopyPushResult) {
	tmp := plumbing.ReferenceName(sessionCopyFetchPrefix + c.keySHA)
	defer func() { _ = d.repo.Storer.RemoveReference(tmp) }() //nolint:errcheck // a stale temporary ref is overwritten next time
	_, err := remote.Fetch(ctx, remote.FetchOptions{
		Remote: d.pushedTo(ctx), RefSpecs: []string{"+" + c.entry.Ref.String() + ":" + tmp.String()}, NoTags: true, NoFilter: true,
	})
	if err != nil {
		res.Failed++
		return
	}
	fetched, err := d.repo.Reference(tmp, true)
	if err != nil {
		res.Failed++
		return
	}
	commit, err := d.repo.CommitObject(fetched.Hash())
	f, _, ferr := readSessionCopyTargets(c.keySHA)
	if err != nil || ferr != nil || !f.ownsWriter(cpkg.SessionRefWriter(commit.Message)) {
		d.rejected(ctx, c, "the remote holds this session's copy from another writer", res)
		return
	}
	out, err := remote.PushWithOptions(ctx, remote.PushOptions{
		Remote: d.target, Dir: d.worktree,
		ExtraArgs: []string{"--force-with-lease=" + c.entry.Ref.String() + ":" + fetched.Hash().String()},
		RefSpecs:  []string{c.tip.String() + ":" + c.entry.Ref.String()},
	})
	if st := parsePorcelainPush(out.Output)[c.entry.Ref]; st.landed {
		d.landed(ctx, c, res)
		return
	}
	if err != nil {
		res.Failed++
		return
	}
	d.rejected(ctx, c, "the remote ref moved during the push", res)
}

// rejected counts a rejection of c's ref; at maxSessionCopyRejections in a
// row the target stops and its local copy is deleted.
func (d *sessionCopyDrain) rejected(ctx context.Context, c queuedCopy, why string, res *SessionCopyPushResult) {
	res.Failed++
	logging.Warn(ctx, "session copy rejected by the remote", slog.String("reason", why))
	stopped := false
	_ = updateSessionCopyTargets(ctx, c.keySHA, func(f *sessionCopyTargets) (bool, error) { //nolint:errcheck // counted again next run
		t := f.target(d.commonDir)
		if t == nil {
			return false, nil
		}
		t.Rejections++
		if t.Rejections >= maxSessionCopyRejections {
			t.State, t.Reason, stopped = copyRejected, "the remote rejected the copy: "+why, true
		}
		return true, nil
	})
	if stopped {
		deleteSessionCopyRefs(ctx, d.repo, c.keySHA)
	}
}

// SessionCopyReport is what status and doctor say about session copies in
// the current repository. Local state only.
type SessionCopyReport struct {
	// Enabled and Acknowledged are the user's setting; SettingErr is set
	// when it cannot be read (copies are then off).
	Enabled, Acknowledged bool
	SettingErr            error
	// Queued counts the copies waiting to push.
	Queued int
	// Notes explain targets in this repository that are not copied.
	Notes []string
	// Copies counts this repository's targets that are active.
	Copies int
}

// SessionCopyStatus reports session copies for the current repository.
func SessionCopyStatus(ctx context.Context) SessionCopyReport {
	var rep SessionCopyReport
	c, err := settings.LoadSessionCopies(ctx)
	rep.SettingErr = err
	rep.Enabled, rep.Acknowledged = err == nil && c.Enabled(), err == nil && c.Acknowledged()
	repo, err := OpenRepository(ctx)
	if err != nil {
		return rep
	}
	defer repo.Close()
	rep.Queued = queuedSessionCopies(ctx, repo)
	commonDir, err := cpkg.RepositoryCommonDir(repo)
	if err != nil {
		return rep
	}
	commonDir = resolvedPath(commonDir)
	for _, f := range sessionCopyTargetsFor(commonDir) {
		t := f.target(commonDir)
		switch t.State {
		case copyActive:
			rep.Copies++
		case copySkippedBranchBackend, copySkippedCheckpointRemote:
			rep.Notes = append(rep.Notes, skippedSessionCopyMessage(t.State))
		case copySharedDestination:
			rep.Notes = append(rep.Notes, "A session's copy for this repository's checkpoint destination is written from "+t.DestOwner+".")
		case copyDestChanged, copyRejected, copyDropped:
			rep.Notes = append(rep.Notes, "A session copy stopped: "+t.Reason+". A new commit from that session here starts it again.")
		}
	}
	return rep
}
