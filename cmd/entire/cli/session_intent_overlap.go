package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/spf13/cobra"
)

const (
	fetchSessionIntentOverlapCmdName = "__fetch_session_intent_overlap"

	// overlapCheckWindow is how recently a session must have been seen to be
	// listed. A day, not an hour: overlapping work is often a teammate's
	// session from earlier today that has gone idle, not one running now.
	overlapCheckWindow = 24 * time.Hour
	// overlapCheckMaxClockSkew keeps a row stamped slightly ahead of this
	// machine's clock; one further ahead is not trusted.
	overlapCheckMaxClockSkew = 5 * time.Minute
	// overlapCheckFetchTimeout bounds every network step of one fetch together.
	overlapCheckFetchTimeout = sessionIntentSendTimeout
)

// overlapCheckCache is what one fetch leaves for the session's first prompt.
// Failed carries no reason: the cache only says the list could not be read.
type overlapCheckCache struct {
	FetchedAt time.Time         `json:"fetched_at"`
	Failed    bool              `json:"failed"`
	Rows      []overlapCheckRow `json:"rows"`
}

// overlapCheckRow is one other session as the check shows it. It keeps
// neither the session's ID nor its owner's handles (an SSO handle is an email
// address), only one owner name chosen at fetch time.
type overlapCheckRow struct {
	Agent      string    `json:"agent"`
	Owner      string    `json:"owner"`
	Branch     string    `json:"branch"`
	Intent     string    `json:"intent"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

// overlapCheckSpawn starts the detached fetch. It runs from the worktree root
// because it resolves the repository and settings from its working directory.
var overlapCheckSpawn = func(worktreeRoot, sessionID string) {
	execx.SpawnDetached(worktreeRoot, fetchSessionIntentOverlapCmdName, sessionID)
}

// overlapCheckAgent reports whether ag's sessions get the overlap check. The
// check can stop a session, so it runs only where the person can be told at
// session start: the agent must both inject context and show a session-start
// banner. Today that is Claude Code and Codex; Pi and OpenCode inject context
// but cannot show a banner.
func overlapCheckAgent(ag agent.Agent) bool {
	if _, ok := agent.AsContextInjector(ag); !ok {
		return false
	}
	_, ok := agent.AsHookResponseWriter(ag)
	return ok
}

// startOverlapCheckFetch starts the background fetch of the other sessions'
// intents for a session that gets the overlap check and has not had it yet: a
// resumed, compacted or cleared session that already had its check is left
// alone. It makes no network call and never fails the hook.
func startOverlapCheckFetch(ctx context.Context, ag agent.Agent, sessionID string) {
	if !overlapCheckAgent(ag) || !settings.IsOverlapCheckEnabled(ctx) {
		return
	}
	state, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil || (state != nil && state.OverlapCheckDone) || !isNormalSessionStateAtStart(ctx, ag, state) {
		return
	}
	logCtx := logging.WithComponent(ctx, "session-intent-overlap")
	// A resumed session must never read the rows a previous start fetched.
	if err := strategy.RemoveOverlapCheckCache(ctx, sessionID); err != nil {
		logging.Debug(logCtx, "overlap check stale cache not removed", slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		logging.Debug(logCtx, "overlap check fetch not started", slog.String("session_id", sessionID), slog.String("error", err.Error()))
		return
	}
	overlapCheckSpawn(root, sessionID)
}

// newFetchSessionIntentOverlapCmd is the hidden command session start runs
// detached to fetch the other sessions' intents into the session's cache.
func newFetchSessionIntentOverlapCmd() *cobra.Command {
	var insecureHTTP bool
	cmd := &cobra.Command{
		Use:    fetchSessionIntentOverlapCmdName + " <session-id>",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Detached with discarded output: the log file is the only trace.
			ensureLogger(cmd)
			ctx := logging.WithComponent(cmd.Context(), "session-intent-overlap")
			if err := runFetchSessionIntentOverlap(ctx, args[0], insecureHTTP); err != nil {
				logging.Warn(ctx, "session intent overlap fetch not run", slog.String("error", err.Error()))
				return err
			}
			return nil
		},
	}
	// Hooks never pass this: it lets tests reach a plain HTTP server.
	addInsecureHTTPAuthFlag(cmd, &insecureHTTP)
	return cmd
}

// runFetchSessionIntentOverlap fetches the list and writes the session's
// cache. Only an invalid session ID is an error: nobody watches a detached
// child, so a list it could not get is recorded in the cache as failed.
//
// Never log row content (intents, owners, branches): it is other people's
// text. Counts and the session ID only. Nor a failure's error text, which can
// carry the server's response or a value from the list quoted back: only its
// kind (see overlapFetchFailure).
func runFetchSessionIntentOverlap(ctx context.Context, sessionID string, insecureHTTP bool) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session id: %w", err)
	}
	// Read again here: the setting may have changed since session start.
	s, loadErr := settings.Load(ctx)
	if on := loadErr == nil && s.IsOverlapCheckEnabled(); !on || !settings.IsSetUpAndEnabled(ctx) {
		logging.Debug(ctx, "session intent overlap fetch skipped", slog.String("session_id", sessionID), slog.String("reason", "overlap check off"))
		return nil
	}

	// Rows older than overlapCheckWindow are never shown, so an orphaned
	// cache that old has no use left.
	if n, err := strategy.SweepOrphanOverlapCheckCaches(ctx, overlapCheckWindow, time.Now()); err != nil {
		logging.Debug(ctx, "orphaned overlap check caches not swept", slog.String("error", err.Error()))
	} else if n > 0 {
		logging.Debug(ctx, "orphaned overlap check caches swept", slog.Int("removed", n))
	}

	cache := overlapCheckCache{Rows: []overlapCheckRow{}}
	rows, self, err := listOverlapSessionIntents(ctx, insecureHTTP)
	cache.FetchedAt = time.Now().UTC()
	if err != nil {
		cache.Failed = true
		kind, status := overlapFetchFailure(err)
		attrs := []any{slog.String("session_id", sessionID), slog.String("failure", kind)}
		if status != 0 {
			attrs = append(attrs, slog.Int("status", status))
		}
		logging.Info(ctx, "session intent overlap fetch failed", attrs...)
	} else {
		cache.Rows = overlapRows(rows, sessionID, self, cache.FetchedAt, s.OverlapCheckMaxSessionsValue())
		logging.Debug(ctx, "session intent overlap fetched", slog.String("session_id", sessionID),
			slog.Int("listed", len(rows)), slog.Int("kept", len(cache.Rows)), slog.Bool("self_known", self != ""))
	}
	// The write must not be lost to the network deadline that just expired.
	ctx = context.WithoutCancel(ctx)
	if overlapCheckDecided(ctx, sessionID) {
		return nil
	}
	overlapCheckWriteCache(ctx, sessionID, cache)
	// Checked again after the write: another fetch for the same session (a
	// compact or resume start while this one ran) may have had its cache
	// handed over between the check above and the write. The prompt records
	// the decision before it removes the cache, so whichever of the two runs
	// last removes this one.
	if overlapCheckDecided(ctx, sessionID) {
		if err := strategy.RemoveOverlapCheckCache(ctx, sessionID); err != nil {
			logging.Debug(ctx, "overlap check cache not removed after a late write", slog.String("session_id", sessionID), slog.String("error", err.Error()))
		}
	}
	return nil
}

// overlapCheckDecided reports whether the session's first prompt already
// decided its check, as one before a resume did. A cache written then would
// leave other people's text on disk that no prompt reads or removes. A
// session with no state yet is undecided; one whose state cannot be read is
// treated as decided, since nothing could then record the hand-over either.
func overlapCheckDecided(ctx context.Context, sessionID string) bool {
	state, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil {
		logging.Debug(ctx, "session intent overlap cache not written", slog.String("session_id", sessionID), slog.String("reason", "state unreadable"))
		return true
	}
	if state != nil && state.OverlapCheckDone {
		logging.Debug(ctx, "session intent overlap cache not written", slog.String("session_id", sessionID), slog.String("reason", "already decided"))
		return true
	}
	return false
}

// overlapFetchFailure names the kind of a failed fetch for the log, with the
// HTTP status when the server answered with one, else 0.
func overlapFetchFailure(err error) (kind string, status int) {
	var httpErr *api.HTTPError
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	var timeErr *time.ParseError
	var netErr net.Error
	switch {
	case errors.Is(err, auth.ErrNotLoggedIn):
		return "not_logged_in", 0
	case errors.Is(err, errRepoNotOnboarded):
		return "not_onboarded", 0
	case errors.Is(err, errSessionIntentNoRepo):
		return "no_repo", 0
	case errors.Is(err, errSessionIntentsUnsupported):
		return "unsupported_server", 0
	case errors.Is(err, api.ErrInsecureHTTP):
		return "refused_insecure", 0
	case errors.As(err, &httpErr):
		return "http_status", httpErr.StatusCode
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", 0
	case errors.Is(err, context.Canceled):
		return "canceled", 0
	case errors.As(err, &syntaxErr), errors.As(err, &typeErr), errors.As(err, &timeErr):
		return "decode", 0
	case errors.As(err, &netErr):
		return "network", 0
	}
	return "other", 0
}

// listOverlapSessionIntents opens the repository's client and reads the list
// under one deadline for both. Without insecureHTTP, a plain-HTTP API
// override is refused before any credential is resolved against it.
//
// self is the account the list was read as: the sub claim of the bearer the
// request sent, which is what entire-api stores as the owner of the sessions
// that bearer writes. It is "" when the bearer's claims cannot be read.
func listOverlapSessionIntents(ctx context.Context, insecureHTTP bool) (rows []sessionIntentRow, self string, err error) {
	if !insecureHTTP {
		if err := requireSecureDataOverride(); err != nil {
			return nil, "", err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, overlapCheckFetchTimeout)
	defer cancel()
	client, repoID, err := openSessionIntentRepoClient(ctx, insecureHTTP)
	if err != nil {
		return nil, "", fmt.Errorf("open repo client: %w", err)
	}
	rows, err = listSessionIntents(ctx, client, repoID)
	if err != nil {
		return nil, "", err
	}
	// Read after the list: with a token source, the subject comes from the
	// bearer the list was sent with. Not err itself: it can quote the token.
	if self, err = client.BearerSubject(); err != nil {
		logging.Debug(ctx, "overlap check caller unknown, own sessions kept")
		self = ""
	}
	return rows, self, nil
}

// readOverlapCheckCache reads and decodes the session's cache. found is false
// when there is none, and also when it cannot be read (a symlink, too large,
// not valid JSON): a later turn may still find a good one.
func readOverlapCheckCache(ctx context.Context, sessionID string) (cache overlapCheckCache, found bool) {
	data, found, err := strategy.LoadOverlapCheckCache(ctx, sessionID)
	if err != nil {
		logging.Debug(ctx, "overlap check cache unreadable", slog.String("session_id", sessionID), slog.String("error", err.Error()))
		return overlapCheckCache{}, false
	}
	if !found {
		return overlapCheckCache{}, false
	}
	if err := json.Unmarshal(data, &cache); err != nil {
		// Not err itself: a JSON syntax error quotes the file's text.
		logging.Debug(ctx, "overlap check cache unreadable", slog.String("session_id", sessionID), slog.String("error", "invalid JSON"))
		return overlapCheckCache{}, false
	}
	return cache, true
}

// overlapCheckWriteCache writes the fetch's cache; a seam for tests.
var overlapCheckWriteCache = writeOverlapCheckCache

func writeOverlapCheckCache(ctx context.Context, sessionID string, cache overlapCheckCache) {
	data, err := json.Marshal(cache)
	if err == nil {
		err = strategy.StoreOverlapCheckCache(ctx, sessionID, data)
	}
	if err != nil {
		logging.Warn(ctx, "session intent overlap cache not written", slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
}

// overlapRows keeps the other recent sessions: not startingSessionID, not
// owned by selfAccountID, with an intent that still shows once cleaned as it
// will be rendered, seen within overlapCheckWindow of now (up to
// overlapCheckMaxClockSkew ahead of it), newest first, maxRows at most.
func overlapRows(rows []sessionIntentRow, startingSessionID, selfAccountID string, now time.Time, maxRows int) []overlapCheckRow {
	kept := make([]sessionIntentRow, 0, len(rows))
	for _, row := range rows {
		if row.SessionID == startingSessionID || overlapOwnedBy(row.Owner, selfAccountID) ||
			overlapField(row.Intent, sessionIntentMaxRunes) == "" || !overlapSeenRecently(row.LastSeenAt, now) {
			continue
		}
		kept = append(kept, row)
	}
	slices.SortStableFunc(kept, func(a, b sessionIntentRow) int {
		return cmp.Compare(b.LastSeenAt.UnixNano(), a.LastSeenAt.UnixNano())
	})
	// Each field is trimmed to the length it is rendered at: the rows are
	// other people's data, and the trim keeps a cache of
	// settings.MaxOverlapCheckMaxSessions rows well under
	// strategy.OverlapCheckCacheMaxBytes.
	n := min(len(kept), maxRows)
	out := make([]overlapCheckRow, 0, n)
	for _, row := range kept[:n] {
		out = append(out, overlapCheckRow{
			Agent:      trimRunes(row.Agent, overlapAgentMaxRunes),
			Owner:      trimRunes(overlapOwner(row.Owner), overlapOwnerMaxRunes),
			Branch:     trimRunes(row.Branch, overlapBranchMaxRunes),
			Intent:     trimRunes(row.Intent, sessionIntentMaxRunes),
			LastSeenAt: row.LastSeenAt.UTC(),
		})
	}
	return out
}

// overlapOwnedBy reports whether a row's owner is the caller's account. The
// person already knows what their own sessions do, and listing them would
// crowd teammates out of the rows. When either account is unknown the row is
// kept: a guess could hide a teammate.
func overlapOwnedBy(o *sessionIntentOwner, selfAccountID string) bool {
	return selfAccountID != "" && o != nil && o.AccountID == selfAccountID
}

// trimRunes cuts s to at most n runes.
func trimRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// overlapOwner names a row's owner: the GitHub login, else the Entire
// username, else the display name. Other providers' handles are never used:
// Google's is a made-up ID and an SSO account's is an email address.
func overlapOwner(o *sessionIntentOwner) string {
	if o == nil {
		return ""
	}
	if login := o.githubLogin(); login != "" {
		return login
	}
	if o.Username != "" {
		return o.Username
	}
	return o.DisplayName
}
