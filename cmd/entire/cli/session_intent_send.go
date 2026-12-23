package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/redact"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

const (
	sendSessionIntentCmdName = "__send_session_intent"

	// sessionIntentRespawnAfter keeps the hooks of one turn from each starting
	// a sender while an earlier one may still be running.
	sessionIntentRespawnAfter = time.Minute
	// sessionIntentBlockFor holds back sends after a refusal a quick retry
	// will not fix (not logged in, repository unknown to Entire).
	sessionIntentBlockFor    = time.Hour
	sessionIntentSendTimeout = 15 * time.Second
	// sessionIntentLockWait outlasts another sender's network calls.
	sessionIntentLockWait = 2 * time.Minute
	// sessionIntentResendLockWait bounds the session-start hook's wait for
	// the state locks of sessions whose end it retries, shared by all of them.
	sessionIntentResendLockWait = 2 * time.Second
	// sessionIntentResendsPerStart caps the senders one session start starts
	// for other sessions' unsent ends.
	sessionIntentResendsPerStart = 5
)

// sessionIntentSpawn starts the detached sender. The sender runs from the
// worktree root because it resolves the repository and session state from its
// working directory. The intent itself stays in session state, never on argv.
var sessionIntentSpawn = func(worktreeRoot, sessionID string) {
	execx.SpawnDetached(worktreeRoot, sendSessionIntentCmdName, sessionID)
}

// sessionIntentSendingOn reports whether this worktree shares session intents:
// Entire is set up and enabled here, and session intent is on. Hooks run only
// while Entire is enabled, but `entire session stop`, recovery of an exited
// agent and the detached sender do not, so `entire disable` must read as an
// opt-out here too.
func sessionIntentSendingOn(ctx context.Context) bool {
	return settings.IsSetUpAndEnabled(ctx) && settings.IsSessionIntentEnabled(ctx)
}

// sessionIntentHome reports whether root is the worktree st's session started
// in, by the rule every agent hook uses. Session state is shared by every
// worktree of a repository, but the session's own worktree holds the opt-out
// and the privacy rules its text was promised, so another worktree may only
// report its end, as if opted out. That includes a session resumed in another
// worktree of the repository: it keeps the worktree it started in. A state
// written before worktrees were recorded counts as home.
func sessionIntentHome(st *strategy.SessionState, root string) bool {
	return strategy.HookInSessionHome(root, st)
}

// awayFromHomeAttrs describes a session intent held back because root is not
// the session's worktree: operational metadata only, never the intent itself.
func awayFromHomeAttrs(sessionID, root, home string) []any {
	return []any{slog.String("session_id", sessionID), slog.String("worktree", root), slog.String("session_worktree", home)}
}

// recordSessionIntent stores a session intent the agent just stated and starts
// a sender for it. It makes no network call itself, and a failure never fails
// the hook.
func recordSessionIntent(ctx context.Context, sessionID, intent string) {
	storeSessionIntent(ctx, sessionID, intent, nil)
}

// recordSessionIntentReadAtTurnEnd is recordSessionIntent for an intent read
// from the turn's transcript at turn end, where statedAt is the time of the
// line that states it. Such an intent never replaces one a tool hook
// recorded: it is stored only over no intent, or over one also read at turn
// end and stated before statedAt, so a stale read cannot put an older echo
// back.
func recordSessionIntentReadAtTurnEnd(ctx context.Context, sessionID, intent string, statedAt time.Time) {
	if statedAt.IsZero() {
		return
	}
	storeSessionIntent(ctx, sessionID, intent, &statedAt)
}

// storeSessionIntent stores an intent a tool hook caught (statedAt nil, the
// intent is dated now) or one read at turn end and stated at statedAt.
func storeSessionIntent(ctx context.Context, sessionID, intent string, statedAt *time.Time) {
	logCtx := logging.WithComponent(ctx, "session-intent")
	if !sessionIntentSendingOn(ctx) {
		return
	}
	// Secrets never reach session state, so every configured rule must be in
	// effect before the intent is stored.
	if err := ensureSessionIntentRedaction(ctx); err != nil {
		logging.Warn(logCtx, "session intent skipped", slog.String("error", err.Error()))
		return
	}
	text := trimSessionIntent(redact.String(intent))
	if text == "" {
		return
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}

	now := time.Now()
	spawn := false
	awayFrom := ""
	err = strategy.MutateSessionStateOnSaved(ctx, sessionID, func(st *strategy.SessionState) error {
		// Claude's hook is async, so an echo can land after the session
		// ended; only a new turn resumes a session.
		if st.Kind != "" || st.Phase == session.PhaseEnded || st.EndedAt != nil {
			return strategy.ErrMutationSkip
		}
		if !sessionIntentHome(st, root) {
			awayFrom = st.WorktreePath
			return strategy.ErrMutationSkip
		}
		si := st.SessionIntent
		if si == nil {
			si = &session.IntentState{}
			st.SessionIntent = si
		}
		if si.Text == text || si.EndedAt != nil {
			return strategy.ErrMutationSkip
		}
		setAt := now
		if statedAt != nil {
			if si.Text != "" && (!si.ReadAtTurnEnd || !statedAt.After(si.SetAt)) {
				return strategy.ErrMutationSkip
			}
			setAt = *statedAt
		}
		si.Text = text
		si.SetAt = setAt
		si.ReadAtTurnEnd = statedAt != nil
		if !si.Blocked(now) {
			si.SpawnedAt = &now
			spawn = true
		}
		return nil
	}, func() {
		if spawn {
			sessionIntentSpawn(root, sessionID)
		}
	})
	if awayFrom != "" {
		logging.Info(logCtx, "session intent not recorded outside the session's worktree", awayFromHomeAttrs(sessionID, root, awayFrom)...)
	}
	if err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "session intent not recorded", slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
}

func ensureSessionIntentRedaction(ctx context.Context) error {
	if err := strategy.EnsureRedactionConfigured(ctx); err != nil {
		return fmt.Errorf("redaction is not configured: %w", err)
	}
	if err := strategy.RedactionRulesUnloaded(); err != nil {
		return fmt.Errorf("redaction rules did not load: %w", err)
	}
	// The removed OpenAI Privacy Filter used to scrub an intent before it was
	// sent. Settings that still turn it on asked for that, so nothing is
	// stored or sent until they are changed. Unloadable settings are not
	// reported here: sessionIntentSendingOn already reads them as off.
	if s, err := settings.Load(ctx); err == nil && s.RemovedPrivacyFilterEnabled() {
		return fmt.Errorf("%s is enabled, but the OpenAI Privacy Filter has been removed; turn that setting off or remove it", settings.RemovedPrivacyFilterSetting)
	}
	return nil
}

// maybeSendSessionIntent starts a sender from a turn hook when a send is due:
// an intent whose send failed, a "still here", or an unsent "ended". A turn
// start also revives a session that ended and was resumed. Outside the
// session's worktree only an unsent "ended" is due, and nothing is revived:
// the resumed intent could not be sent from there.
func maybeSendSessionIntent(ctx context.Context, sessionID string, turnStart bool) {
	if sessionID == "" || sessionID == unknownSessionID || !sessionIntentSendingOn(ctx) {
		return
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	now := time.Now()
	spawn := false
	awayFrom := ""
	err = strategy.MutateSessionStateOnSaved(ctx, sessionID, func(st *strategy.SessionState) error {
		si := st.SessionIntent
		if si == nil || st.Kind != "" {
			return strategy.ErrMutationSkip
		}
		home := sessionIntentHome(st, root)
		if !home && si.SendDue(now) && !si.SendDueFor(now, false) {
			awayFrom = st.WorktreePath
		}
		revived := home && turnStart && si.EndedAt != nil
		if revived {
			// entire-api resumes an ended session only for an intent stated
			// after the end, and an agent resuming a session does not restate
			// one, so the resumed session restates it now.
			si.EndedAt = nil
			si.EndedSent = false
			si.SentText = ""
			si.SentSetAt = nil
			si.SetAt = now
		}
		// A resume always starts a sender: the one the end started may be
		// sending the end right now, and no later hook may come to send the
		// resumed intent. Senders take turns, so this one sends after it.
		// Rechecked here because the caller's own check may have read the
		// session before another hook started a sender or the session stopped.
		if !si.SendDueFor(now, home) || !hookShouldStartSender(st, now, revived) {
			if revived {
				return nil
			}
			return strategy.ErrMutationSkip
		}
		si.SpawnedAt = &now
		spawn = true
		return nil
	}, func() {
		if spawn {
			sessionIntentSpawn(root, sessionID)
		}
	})
	if awayFrom != "" {
		logging.Debug(logging.WithComponent(ctx, "session-intent"), "session intent send skipped outside the session's worktree",
			awayFromHomeAttrs(sessionID, root, awayFrom)...)
	}
	if err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Debug(logging.WithComponent(ctx, "session-intent"), "session intent send check failed",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
}

// markSessionIntentEnded records that a session with an intent has ended and
// starts a sender to report it (see endSessionIntentState). A session end
// records it in the save that ends the session (markSessionEnded); this covers
// a hook that may be killed before that save, or whose save failed.
func markSessionIntentEnded(ctx context.Context, sessionID string) {
	if sessionID == "" {
		return
	}
	enabled := sessionIntentSendingOn(ctx)
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	spawn := false
	err = strategy.MutateSessionStateOnSaved(ctx, sessionID, func(st *strategy.SessionState) error {
		var ended bool
		ended, spawn = endSessionIntentState(st, time.Now(), enabled && sessionIntentHome(st, root))
		if !ended {
			return strategy.ErrMutationSkip
		}
		return nil
	}, func() {
		if spawn {
			sessionIntentSpawn(root, sessionID)
		}
	})
	if err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Debug(logging.WithComponent(ctx, "session-intent"), "session intent end not recorded",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
}

// endSessionIntentState records on st that its session, which has an intent,
// ended at now, sent or not. It reports whether it recorded the end, and
// whether a sender should then start to report it. With enabled false (intent
// off, Entire disabled, or another worktree than the session's), it does so
// only for an intent entire-api may hold: that intent stays listed, and only
// its end takes it off the list.
func endSessionIntentState(st *strategy.SessionState, now time.Time, enabled bool) (ended, spawn bool) {
	// The end is kept even before the intent is confirmed sent: a send may
	// still be in flight, and the next one then carries the end with it.
	si := st.SessionIntent
	if si == nil || si.Text == "" || si.EndedAt != nil || (!enabled && !si.MayBeSent()) {
		return false, false
	}
	si.EndedAt = &now
	if si.Blocked(now) {
		return true, false
	}
	si.SpawnedAt = &now
	return true, true
}

// resendOverdueSessionIntentEnds starts a sender for each other session in
// states whose end entire-api has not heard: a send that failed, or one held
// back while sends were blocked. No hook runs for an ended session again, so
// the start of a later session in the repository is what retries it. Each
// session's spawn throttle bounds how often, and each start retries at most
// sessionIntentResendsPerStart sessions, leaving the rest to later starts. It
// makes no network call, and a session whose state lock stays held (a
// condensation) is skipped rather than stalling the hook.
func resendOverdueSessionIntentEnds(ctx context.Context, states []*strategy.SessionState, startingSessionID string) {
	now := time.Now()
	var due []string
	for _, st := range states {
		if st.SessionID != startingSessionID && sessionIntentEndOverdue(st, now) {
			due = append(due, st.SessionID)
		}
	}
	if len(due) == 0 {
		return
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	ctx = strategy.WithSessionLockWait(ctx, sessionIntentResendLockWait)
	spawned := 0
	for _, sessionID := range due {
		if spawned == sessionIntentResendsPerStart {
			return
		}
		if resendSessionIntentEnd(ctx, root, sessionID, now) {
			spawned++
		}
	}
}

// sessionIntentEndOverdue reports whether st owes entire-api the end of an
// intent it may hold, with no sender started for it within
// sessionIntentRespawnAfter. An intent entire-api never had has no reader to
// tell, so only a held intent's end is retried; what the sender then posts
// follows its own rules for the worktree it runs in.
func sessionIntentEndOverdue(st *strategy.SessionState, now time.Time) bool {
	si := st.SessionIntent
	if si == nil || st.Kind != "" || !si.EndedDue() || !si.MayBeSent() || !si.SendDue(now) {
		return false
	}
	return si.SpawnedAt == nil || now.Sub(*si.SpawnedAt) >= sessionIntentRespawnAfter
}

// resendSessionIntentEnd starts a sender for sessionID's end if, under its
// state lock, the end is still overdue. It reports whether it started one.
func resendSessionIntentEnd(ctx context.Context, root, sessionID string, now time.Time) bool {
	spawn := false
	err := strategy.MutateSessionStateOnSaved(ctx, sessionID, func(st *strategy.SessionState) error {
		if !sessionIntentEndOverdue(st, now) {
			return strategy.ErrMutationSkip
		}
		st.SessionIntent.SpawnedAt = &now
		spawn = true
		return nil
	}, func() {
		if spawn {
			sessionIntentSpawn(root, sessionID)
		}
	})
	if err != nil {
		if !errors.Is(err, strategy.ErrStateNotFound) {
			logging.Debug(logging.WithComponent(ctx, "session-intent"), "session intent end resend skipped",
				slog.String("session_id", sessionID), slog.String("error", err.Error()))
		}
		return false
	}
	return spawn
}

// newSendSessionIntentCmd is the hidden command hooks start detached to send a
// session's intent, "still here" or "ended" to entire-api.
func newSendSessionIntentCmd() *cobra.Command {
	var insecureHTTP bool
	cmd := &cobra.Command{
		Use:    sendSessionIntentCmdName + " <session-id>",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Detached with discarded output: the log file is the only trace.
			ensureLogger(cmd)
			ctx := logging.WithComponent(cmd.Context(), "session-intent")
			if err := runSendSessionIntent(ctx, args[0], insecureHTTP); err != nil {
				logging.Warn(ctx, "session intent send failed", slog.String("session_id", args[0]), slog.String("error", err.Error()))
				return err
			}
			return nil
		},
	}
	// Hooks never pass this: it lets tests reach a plain HTTP server.
	addInsecureHTTPAuthFlag(cmd, &insecureHTTP)
	return cmd
}

func runSendSessionIntent(ctx context.Context, sessionID string, insecureHTTP bool) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session id: %w", err)
	}
	if !insecureHTTP {
		if err := requireSecureDataOverride(); err != nil {
			logging.Warn(ctx, "session intent send refused", slog.String("session_id", sessionID), slog.String("error", err.Error()))
			return nil
		}
	}
	// One sender at a time, each reading the state after the last one
	// recorded what it sent, so the server and the state agree on what was
	// sent last.
	lockCtx, cancelLock := context.WithTimeout(ctx, sessionIntentLockWait)
	logging.Debug(ctx, "session intent sender waiting for its turn", slog.String("session_id", sessionID))
	logging.Flush(ctx)
	release, err := strategy.LockSessionIntentSend(lockCtx, sessionID)
	cancelLock()
	if err != nil {
		return fmt.Errorf("wait for another session intent sender: %w", err)
	}
	defer release()

	st, enabled, err := loadSessionIntentToSend(ctx, sessionID)
	if err != nil || st == nil {
		return err
	}
	ag, err := agent.GetByAgentType(st.AgentType)
	if err != nil {
		return fmt.Errorf("session agent: %w", err)
	}
	now := time.Now()
	stored := st.SessionIntent.Text
	body, send := sessionIntentBody(ctx, st, enabled, now)
	if !send {
		return nil
	}

	client, repoID, err := openSessionIntentRepoClientWithin(ctx, insecureHTTP)
	if err != nil {
		if errors.Is(err, errSessionIntentNoRepo) || errors.Is(err, errRepoNotOnboarded) || errors.Is(err, auth.ErrNotLoggedIn) {
			blockSessionIntent(ctx, sessionID, now)
			logging.Info(ctx, "session intent send held back", slog.String("session_id", sessionID), slog.String("reason", err.Error()))
			return nil
		}
		return fmt.Errorf("open repo client: %w", err)
	}

	// No deadline on the wait for the state lock: a condensation holds it for
	// tens of seconds at session end, and the hook holding it finishes.
	logging.Debug(ctx, "session intent sender waiting for the session state", slog.String("session_id", sessionID))
	logging.Flush(ctx)
	body, key, err := prepareSessionIntentAttempt(ctx, sessionID, body, enabled)
	if errors.Is(err, errSessionIntentOptedOut) {
		logging.Debug(ctx, "session intent send held back", slog.String("session_id", sessionID), slog.String("reason", "opted out"))
		return nil
	}
	if err != nil {
		return err
	}
	postCtx, cancel := context.WithTimeout(ctx, sessionIntentSendTimeout)
	status, err := postSessionIntent(postCtx, client, repoID, string(ag.Name()), sessionID, key, body)
	cancel()
	if err != nil {
		return err
	}
	return settleSessionIntentSend(ctx, sessionID, stored, body, now, status)
}

// openSessionIntentRepoClientWithin opens the repository's API client under
// the network deadline. Each network step gets its own deadline, which does
// not cover the wait for the state lock.
func openSessionIntentRepoClientWithin(ctx context.Context, insecureHTTP bool) (*api.Client, string, error) {
	ctx, cancel := context.WithTimeout(ctx, sessionIntentSendTimeout)
	defer cancel()
	return openSessionIntentRepoClient(ctx, insecureHTTP)
}

// loadSessionIntentToSend loads sessionID's state, or nil when it has nothing
// to send, and whether a new intent or a "still here" may go out: the
// setting allows it and this is the session's own worktree.
func loadSessionIntentToSend(ctx context.Context, sessionID string) (*strategy.SessionState, bool, error) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("resolve worktree root: %w", err)
	}
	st, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil {
		return nil, false, fmt.Errorf("load session state: %w", err)
	}
	if st == nil || st.Kind != "" || st.SessionIntent == nil {
		return nil, false, nil
	}
	// Read after the wait: an opt-out may have landed while another sender
	// held the lock.
	now := time.Now()
	on, home := sessionIntentSendingOn(ctx), sessionIntentHome(st, root)
	if on && !home && heldBackAwayFromHome(st.SessionIntent, now) {
		logging.Info(ctx, "session intent send held back outside the session's worktree", awayFromHomeAttrs(sessionID, root, st.WorktreePath)...)
	}
	enabled := on && home
	if !st.SessionIntent.SendDueFor(now, enabled) || sessionGoneWithNoEndToSend(st) {
		return nil, false, nil
	}
	return st, enabled, nil
}

// heldBackAwayFromHome reports whether si has a new intent or a "still here"
// due, which only the session's own worktree may send.
func heldBackAwayFromHome(si *session.IntentState, now time.Time) bool {
	return si.SendDue(now) && (si.Pending() || si.StillHereDue(now))
}

// sessionIntentBody builds what to send for st. It reports false when the
// intent is held back for now.
func sessionIntentBody(ctx context.Context, st *strategy.SessionState, enabled bool, now time.Time) (sessionIntentSet, bool) {
	si := st.SessionIntent
	var body sessionIntentSet
	if enabled && si.Pending() {
		// The hook stored the intent with the redaction rules applied; they
		// must still be in effect when it is sent.
		if err := ensureSessionIntentRedaction(ctx); err != nil {
			blockSessionIntent(ctx, st.SessionID, now)
			logging.Warn(ctx, "session intent send held back", slog.String("session_id", st.SessionID), slog.String("error", err.Error()))
			return body, false
		}
		body.Intent = trimSessionIntent(redact.String(si.Text))
		body.IntentAt, body.Branch = &si.SetAt, st.Branch
	}
	if si.EndedDue() {
		body.EndedAt = si.EndedAt
	}
	return body, true
}

// settleSessionIntentSend records what entire-api answered to body.
func settleSessionIntentSend(ctx context.Context, sessionID, stored string, body sessionIntentSet, now time.Time, status int) error {
	switch {
	case status >= 200 && status < 300:
		logging.Debug(ctx, "session intent send accepted", slog.String("session_id", sessionID),
			slog.Bool("intent", body.Intent != ""), slog.Bool("ended", body.EndedAt != nil))
		return recordSessionIntentSent(ctx, sessionID, stored, body, now)
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
		blockSessionIntent(ctx, sessionID, now)
		logging.Info(ctx, "session intent send held back", slog.String("session_id", sessionID), slog.Int("status", status))
		return nil
	case sessionIntentRefused(status):
		// entire-api refuses the same body the same way every time, so it is
		// settled rather than resent at every turn end.
		if err := recordSessionIntentSent(ctx, sessionID, stored, body, now); err != nil {
			return err
		}
		return fmt.Errorf("session intent send refused: status %d", status)
	case status == http.StatusConflict:
		// The wrong cell, or the key is held for another body. Retrying under
		// the same key would conflict again, so the retry is a new write.
		dropSessionIntentAttempt(ctx, sessionID)
		return fmt.Errorf("session intent send: status %d", status)
	default:
		return fmt.Errorf("session intent send: status %d", status)
	}
}

// errSessionIntentOptedOut means an opt-out landed before the send and left
// nothing to send.
var errSessionIntentOptedOut = errors.New("session intent opted out")

// sessionIntentEndOnly is what may still go out for si once opted out: the end
// of an intent entire-api may hold, so it leaves the list. It reports false
// when nothing is left to send.
func sessionIntentEndOnly(si *session.IntentState) (sessionIntentSet, bool) {
	if !si.EndedDue() || !si.MayBeSent() {
		return sessionIntentSet{}, false
	}
	return sessionIntentSet{EndedAt: si.EndedAt}, true
}

// errSessionIntentNoRepo marks an origin the sender can never post for: none,
// or one on a forge Entire does not host (GitLab, Bitbucket, self-hosted).
// It backs off like a repository Entire does not know, rather than failing and
// starting a sender on every turn.
var errSessionIntentNoRepo = errors.New("origin is not a repository on Entire")

// openSessionIntentRepoClient opens the API client for origin's repository.
//
// Only a definite answer backs off: no origin, a URL that does not parse, or
// a forge Entire does not host after identity discovery succeeded. A deadline,
// a cancellation, a git command that could not run or a failed SSH alias
// lookup says nothing about origin, so it fails this send and the next turn
// retries. That is why this uses the strict
// gitremote.ResolveInfo: the best-effort resolver leaves an alias's forge
// empty when discovery fails, which would read as unsupported.
func openSessionIntentRepoClient(ctx context.Context, insecureHTTP bool) (*api.Client, string, error) {
	info, err := sessionIntentRepo(ctx)
	if err != nil {
		return nil, "", err
	}
	return newTrailAPIClient(ctx, insecureHTTP, info.Forge, info.Owner, info.Repo)
}

// sessionIntentRepo resolves origin to the repository session intents are
// sent and listed for. errSessionIntentNoRepo marks an origin that can never
// name one; see openSessionIntentRepoClient.
func sessionIntentRepo(ctx context.Context) (*gitremote.Info, error) {
	// GetRemoteURL would report every git failure (an unreadable config,
	// safe.directory, a deadline) as a missing remote.
	urls, found, err := gitremote.GetRemoteURLsInDirIfSet(ctx, "", nil, "origin")
	switch {
	case err != nil:
		return nil, fmt.Errorf("read origin: %w", err)
	case !found:
		return nil, fmt.Errorf("%w: no origin remote", errSessionIntentNoRepo)
	}
	info, err := gitremote.ResolveInfo(ctx, "", nil, urls[0])
	switch {
	case info == nil && err != nil:
		return nil, fmt.Errorf("%w: parse origin: %w", errSessionIntentNoRepo, err)
	case err != nil:
		return nil, fmt.Errorf("resolve origin identity: %w", err)
	}
	if info.Forge != mirrorCloneForge && info.Forge != nativeCloneForge {
		return nil, fmt.Errorf("%w: unsupported forge %q", errSessionIntentNoRepo, info.Forge)
	}
	return info, nil
}

// sessionIntentRefused reports whether entire-api refused the body itself, so
// sending it again would be refused again. Every other failure, including a
// status from a proxy or a server without the route, is retried.
func sessionIntentRefused(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// prepareSessionIntentAttempt settles the body to send and returns it with the
// Idempotency-Key to send it under, saved with it before the send. A send that
// fails, or a sender that dies mid-send, is then retried under the same key,
// which entire-api treats as the same write.
//
// Opening the client and the wait for the state lock, which a condensation can
// hold for tens of seconds at session end, both come after the setting was
// read. So a sender that may send a new intent or a "still here" reads it
// again here, under the lock, right before the send; off, only the end of an
// intent entire-api may hold goes out, and errSessionIntentOptedOut means
// nothing does. Only a request already on its way can still carry what was
// stated before an opt-out.
func prepareSessionIntentAttempt(ctx context.Context, sessionID string, body sessionIntentSet, enabled bool) (sessionIntentSet, string, error) {
	key := uuid.NewString()
	err := strategy.MutateSessionState(ctx, sessionID, func(st *strategy.SessionState) error {
		si := st.SessionIntent
		if si == nil {
			return strategy.ErrMutationSkip
		}
		if enabled && !sessionIntentSendingOn(ctx) {
			var send bool
			if body, send = sessionIntentEndOnly(si); !send {
				return errSessionIntentOptedOut
			}
		}
		attempt := &session.IntentAttempt{
			Key: key, Intent: body.Intent, IntentAt: body.IntentAt, Branch: body.Branch, EndedAt: body.EndedAt,
		}
		if si.Attempt != nil && si.Attempt.Key != "" && si.Attempt.SameContent(attempt) {
			key = si.Attempt.Key
			return strategy.ErrMutationSkip
		}
		si.Attempt = attempt
		return nil
	})
	if err != nil {
		return sessionIntentSet{}, "", fmt.Errorf("save session intent attempt: %w", err)
	}
	return body, key, nil
}

func dropSessionIntentAttempt(ctx context.Context, sessionID string) {
	err := strategy.MutateSessionState(ctx, sessionID, func(st *strategy.SessionState) error {
		if st.SessionIntent == nil || st.SessionIntent.Attempt == nil {
			return strategy.ErrMutationSkip
		}
		st.SessionIntent.Attempt = nil
		return nil
	})
	if err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Debug(ctx, "session intent attempt not dropped", slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
}

// trimSessionIntent cuts an intent to entire-api's limit. The parser already
// caps it, but redaction can make it longer.
func trimSessionIntent(s string) string {
	if utf8.RuneCountInString(s) <= sessionIntentMaxRunes {
		return s
	}
	return string([]rune(s)[:sessionIntentMaxRunes])
}

// recordSessionIntentSent marks what entire-api has settled. stored is the
// intent as stored, which sent carries, redacted and trimmed. entire-api now
// holds it even if the agent stated another intent meanwhile, or a turn start
// resumed the session, so that one differs from SentText or SentSetAt and
// stays pending, as does a new end.
func recordSessionIntentSent(ctx context.Context, sessionID, stored string, sent sessionIntentSet, now time.Time) error {
	err := strategy.MutateSessionState(ctx, sessionID, func(st *strategy.SessionState) error {
		si := st.SessionIntent
		if si == nil {
			return strategy.ErrMutationSkip
		}
		if sent.Intent != "" {
			si.SentText = stored
			si.SentSetAt = sent.IntentAt
		}
		if sent.EndedAt != nil && si.EndedAt != nil && si.EndedAt.Equal(*sent.EndedAt) {
			si.EndedSent = true
		}
		si.SeenAt = &now
		si.BlockedUntil = nil
		si.Attempt = nil
		return nil
	})
	if err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		return fmt.Errorf("record session intent sent: %w", err)
	}
	return nil
}

func blockSessionIntent(ctx context.Context, sessionID string, now time.Time) {
	until := now.Add(sessionIntentBlockFor)
	err := strategy.MutateSessionState(ctx, sessionID, func(st *strategy.SessionState) error {
		if st.SessionIntent == nil {
			return strategy.ErrMutationSkip
		}
		st.SessionIntent.BlockedUntil = &until
		st.SessionIntent.Attempt = nil
		return nil
	})
	if err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Debug(ctx, "session intent block not recorded", slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
}
