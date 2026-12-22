package strategy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitops"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/stringutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
	"github.com/entireio/cli/cmd/entire/cli/transcript/imageextract"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/perf"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// ttyResult represents the outcome of a TTY confirmation prompt.
type ttyResult int

const (
	ttyResultLink       ttyResult = iota // Link: add the checkpoint trailer
	ttyResultSkip                        // Skip: don't add the trailer
	ttyResultLinkAlways                  // Link and remember: add trailer + save "always" preference
)

// CommitLinkingPromptLogMsg is logged when prepare-commit-msg shows the
// commit-linking prompt. E2E fails any test whose logs contain it: every E2E
// commit comes from an agent or the harness, and neither can answer.
const CommitLinkingPromptLogMsg = "prepare-commit-msg: prompting to link commit"

// confirmPromptTimeout bounds how long askConfirmTTY waits for an answer. The
// prompt runs inside git's prepare-commit-msg hook, so an unanswered prompt
// hangs the commit itself; a terminal can pass the probe yet be one nobody can
// see (a hidden console behind a Windows desktop app). Someone at the terminal
// answers a yes/no question well within this, and the default it falls back to
// is the one Enter selects.
const confirmPromptTimeout = 15 * time.Second

// errPromptTimedOut reports that readPromptAnswer gave up waiting.
var errPromptTimedOut = errors.New("no answer before the prompt timed out")

// readPromptAnswer reads one line from r, giving up after timeout. A terminal
// that takes a read deadline is read with one, and one that can wait for input
// (macOS /dev/tty) is read only once input arrives, so giving up leaves nothing
// reading it: the hook may go on to prompt again (a git credential prompt
// during the upload), and a leftover read would take that line. Otherwise a
// read still blocked when it gives up is left behind, and the caller's
// terminal Close releases it (see interactive.PromptTTY.Close).
func readPromptAnswer(r io.Reader, timeout time.Duration) (string, error) {
	if d, ok := r.(interface{ SetReadDeadline(t time.Time) error }); ok {
		if err := d.SetReadDeadline(time.Now().Add(timeout)); err == nil {
			line, err := bufio.NewReader(r).ReadString('\n')
			_ = d.SetReadDeadline(time.Time{}) //nolint:errcheck // the deadline was just set on the same handle
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return "", errPromptTimedOut
			}
			return line, err //nolint:wrapcheck // callers distinguish errPromptTimedOut and treat other errors as no answer
		}
	}
	if w, ok := r.(interface {
		WaitForInput(timeout time.Duration) (bool, error)
	}); ok {
		if ready, err := w.WaitForInput(timeout); err == nil {
			if !ready {
				return "", errPromptTimedOut
			}
			// The terminal is line-buffered, so input ready to read is a whole line.
			return bufio.NewReader(r).ReadString('\n') //nolint:wrapcheck // as above
		}
	}
	type answer struct {
		line string
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		answered <- answer{line: line, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case a := <-answered:
		return a.line, a.err
	case <-timer.C:
		return "", errPromptTimedOut
	}
}

// askConfirmTTY prompts via the controlling terminal whether to link a commit
// to session context.
// This requires a controlling terminal — callers must check
// interactive.CanPromptInteractively() first and handle the no-TTY case
// (agent subprocesses, CI) themselves.
//
// header is displayed as the first line (e.g., "Entire: Active Claude Code session").
// detail lines are displayed indented below the header.
func askConfirmTTY(header string, details []string, prompt string, defaultYes bool) ttyResult {
	defaultResult := ttyResultSkip
	if defaultYes {
		defaultResult = ttyResultLink
	}

	// In test mode, don't try to interact with the real TTY — use the default.
	if interactive.UnderTest() {
		return defaultResult
	}

	// Open the controlling terminal for both reading and writing. This works even
	// when stdin/stderr are redirected (e.g., human runs git commit -m where
	// stdin is not a pipe).
	tty, err := interactive.OpenPromptTTY()
	if err != nil {
		return defaultResult
	}
	defer tty.Close()

	// Write to tty directly, not stderr, since git hooks may redirect stderr to /dev/null
	fmt.Fprintf(tty, "\n%s\n", header)
	for _, line := range details {
		fmt.Fprintf(tty, "  %s\n", line)
	}

	// Show prompt with option descriptions
	fmt.Fprintf(tty, "\n%s\n", prompt)
	if defaultYes {
		fmt.Fprint(tty, "  [Y]es / [n]o / [a]lways (remember my choice): ")
	} else {
		fmt.Fprint(tty, "  [y]es / [N]o / [a]lways (remember my choice): ")
	}

	response, err := readPromptAnswer(tty, confirmPromptTimeout)
	if errors.Is(err, errPromptTimedOut) {
		fmt.Fprintf(tty, "\nNo answer within %s; using the default.\n", confirmPromptTimeout)
	}
	if err != nil {
		return defaultResult
	}

	response = strings.TrimSpace(strings.ToLower(response))
	switch response {
	case "y", "yes":
		return ttyResultLink
	case "n", "no":
		return ttyResultSkip
	case "a", "always":
		return ttyResultLinkAlways
	default:
		// Empty or invalid input - use default
		return defaultResult
	}
}

// saveCommitLinkingAlways persists commit_linking = "always" to settings.local.json.
// Uses raw JSON merge to set only the commit_linking field without affecting other
// fields. This avoids writing unintended defaults (e.g., enabled: true) when the
// local settings file doesn't exist yet.
func saveCommitLinkingAlways(ctx context.Context) error {
	// Read-modify-write through the settings package: it owns the confined read
	// and the atomic write, and the raw map preserves every field this hook has
	// no opinion about.
	localPath, raw, _, err := settings.LoadLocalRaw(ctx)
	if err != nil {
		return err //nolint:wrapcheck // LoadLocalRaw already names the file and the failure
	}

	raw["commit_linking"] = json.RawMessage(`"` + settings.CommitLinkingAlways + `"`)

	if err := settings.SaveLocalRaw(ctx, localPath, raw); err != nil {
		return err //nolint:wrapcheck // SaveLocalRaw already names the file and the failure
	}
	return nil
}

// CommitMsg is called by the git commit-msg hook after the user edits the message.
// If the message contains only our trailer (no actual user content), strip it
// so git will abort the commit due to empty message.

func (s *ManualCommitStrategy) CommitMsg(ctx context.Context, commitMsgFile string) error { //nolint:unparam // error return is part of the hook contract; callers check it
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // Path comes from git hook
	if err != nil {
		return nil //nolint:nilerr // Hook must be silent on failure
	}

	message := string(content)

	// Check if our trailer is present (ParseCheckpoint validates format, so found==true means valid)
	if _, found := trailers.ParseCheckpoint(message); !found {
		// No trailer, nothing to do
		return nil
	}

	// Check if there's any user content (non-comment, non-trailer lines)
	if !hasUserContent(message, gitCommentConfig(ctx), gitOpensEditor()) {
		// No user content - strip the trailer so git aborts
		message = stripCheckpointTrailer(message)
		if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil {
			return nil //nolint:nilerr // Hook must be silent on failure
		}
	}

	return nil
}

// PostRewrite is called by the git post-rewrite hook after amend/rebase
// operations. It keeps session linkage aligned with rewritten commit SHAs in
// the current worktree.
func (s *ManualCommitStrategy) PostRewrite(ctx context.Context, rewriteType string, r io.Reader) error {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	if rewriteType != "amend" && rewriteType != "rebase" {
		logging.Debug(logCtx, "post-rewrite: unsupported rewrite type, skipping",
			slog.String("rewrite_type", rewriteType),
		)
		return nil
	}

	rewrites, err := parsePostRewritePairs(r)
	if err != nil {
		return err
	}
	if len(rewrites) == 0 {
		return nil
	}

	// Best-effort: a hook must not fail the user's amend or rebase.
	worktreePath, err := paths.WorktreeRoot(ctx)
	if err != nil {
		logging.Debug(logCtx, "post-rewrite: no worktree root, skipping",
			slog.String("error", err.Error()))
		return nil
	}

	sessions, err := s.findSessionsForWorktree(ctx, worktreePath)
	if err != nil {
		logging.Debug(logCtx, "post-rewrite: could not list sessions, skipping",
			slog.String("error", err.Error()))
		return nil
	}
	if len(sessions) == 0 {
		return nil
	}

	for _, sess := range sessions {
		sessionID := sess.SessionID
		mutErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
			if !remapSessionForRewrite(state, rewrites) {
				return ErrMutationSkip
			}
			logging.Info(logCtx, "post-rewrite: remapped session linkage",
				slog.String("session_id", state.SessionID),
				slog.String("rewrite_type", rewriteType),
				slog.String("base_commit", truncateHash(state.BaseCommit)),
			)
			return nil
		})
		if mutErr != nil && !errors.Is(mutErr, ErrStateNotFound) {
			logging.Warn(logCtx, "post-rewrite: failed to remap session linkage",
				slog.String("session_id", sessionID),
				slog.String("error", mutErr.Error()),
			)
		}
	}

	return nil
}

func parsePostRewritePairs(r io.Reader) ([]rewritePair, error) {
	scanner := bufio.NewScanner(r)
	var pairs []rewritePair
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("invalid post-rewrite mapping line: %q", line)
		}
		pairs = append(pairs, rewritePair{
			OldSHA: fields[0],
			NewSHA: fields[1],
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan post-rewrite input: %w", err)
	}
	return pairs, nil
}

// hasUserContent reports whether git will record anything in message besides
// Entire-Checkpoint trailers and the sign-offs git's empty check skips.
// Comment lines count as git's cleanup mode treats them in a message it opened
// in the editor or not (edited; see dropsComments), and the scissors line and
// everything below it never count. The prefix is the one prepare-commit-msg
// wrote its explanation with, when the message still carries it: for
// core.commentChar=auto that is git's choice, which the user's edits can hide.
func hasUserContent(message string, cfg commentConfig, edited bool) bool {
	commentPrefix, explained := explanationPrefix(message)
	if !explained {
		commentPrefix = cfg.prefixFor(message, edited)
	}
	message = trailers.CutAtScissors(message, commentPrefix)
	if cfg.dropsComments(edited) {
		message = trailers.StripEditorComments(message, commentPrefix)
	}
	trailerPrefix := trailers.CheckpointTrailerKey + ":"
	for _, line := range strings.Split(message, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, trailerPrefix) && !strings.HasPrefix(line, signOffPrefix) {
			return true
		}
	}
	return false
}

// signOffPrefix starts the `commit -s` lines git's empty-message check skips.
const signOffPrefix = "Signed-off-by: "

// explanationPrefix returns the comment prefix prepare-commit-msg wrote its
// explanation with, and whether the message carries that explanation.
func explanationPrefix(message string) (string, bool) {
	for _, line := range strings.Split(message, "\n") {
		if prefix, _, ok := strings.Cut(line, trailerExplanation); ok && prefix != "" {
			return prefix, true
		}
	}
	return "", false
}

// stripCheckpointTrailer removes the Entire-Checkpoint trailer line from the message.
func stripCheckpointTrailer(message string) string {
	trailerPrefix := trailers.CheckpointTrailerKey + ":"
	var result []string
	for _, line := range strings.Split(message, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), trailerPrefix) {
			result = append(result, line)
		}
	}
	return strings.Join(result, "\n")
}

// isGitSequenceOperation checks if git is currently in the middle of a rebase,
// cherry-pick, or revert operation. During these operations, commits are being
// replayed and should not be linked to agent sessions.
//
// Detects:
//   - rebase: .git/rebase-merge/ or .git/rebase-apply/ directories
//   - cherry-pick: .git/CHERRY_PICK_HEAD file
//   - revert: .git/REVERT_HEAD file
func isGitSequenceOperation(ctx context.Context) bool {
	// Get git directory (handles worktrees and relative paths correctly)
	gitDir, err := GetGitDir(ctx)
	if err != nil {
		return false // Can't determine, assume not in sequence operation
	}

	// These markers live in the PER-WORKTREE git dir, not the common dir, which
	// is why this opens gitDir rather than using gitdir.Open.
	root, err := gitdir.OpenAt(gitDir)
	if err != nil {
		return false // Can't determine, assume not in sequence operation
	}

	// Check for rebase state directories, then cherry-pick and revert state files.
	for _, marker := range []string{"rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if _, err := root.Lstat(marker); err == nil {
			return true
		}
	}

	return false
}

// GitOperationInProgress names the git operation the worktree is in the middle
// of (rebase or am, cherry-pick, revert, merge, bisect), or returns "" when
// none is. A command about to move a branch must not do so mid-operation. A
// git dir that can't be read reports none, as isGitSequenceOperation does.
func GitOperationInProgress(ctx context.Context) string {
	gitDir, err := GetGitDir(ctx)
	if err != nil {
		return ""
	}
	// Per-worktree markers; see isGitSequenceOperation.
	root, err := gitdir.OpenAt(gitDir)
	if err != nil {
		return ""
	}
	for _, m := range []struct{ marker, op string }{
		{"rebase-merge", "a rebase"},
		{"rebase-apply", "a rebase or am"},
		{"CHERRY_PICK_HEAD", "a cherry-pick"},
		{"REVERT_HEAD", "a revert"},
		{"MERGE_HEAD", "a merge"},
		{"BISECT_LOG", "a bisect"},
	} {
		if _, err := root.Lstat(m.marker); err == nil {
			return m.op
		}
	}
	return ""
}

// PrepareCommitMsg is called by the git prepare-commit-msg hook.
// Adds an Entire-Checkpoint trailer to the commit message with a stable checkpoint ID.
// Only adds a trailer if there's actually new session content to condense.
// The actual condensation happens in PostCommit - if the user removes the trailer,
// the commit will not be linked to the session (useful for "manual" commits).
// For amended commits, preserves the existing checkpoint ID.
//
// The source parameter indicates how the commit was initiated:
//   - "" or "template": normal editor flow - adds trailer with explanatory comment
//   - "message": using -m or -F flag - prompts user interactively via /dev/tty
//   - "merge": skip trailer entirely (the merged commits keep their own)
//   - "squash": git's seeded squash message - inherits the squashed trailers, then matches as usual
//   - "commit": amend operation - preserves existing trailer or restores from LastCheckpointID
//

func (s *ManualCommitStrategy) PrepareCommitMsg(ctx context.Context, commitMsgFile string, source string) error {
	ctx = withGitDir(withCommentConfig(withCommitAncestry(ctx)))
	logCtx := logging.WithComponent(ctx, "checkpoint")

	// Skip during rebase, cherry-pick, or revert operations
	// These are replaying existing commits and should not be linked to agent sessions
	if isGitSequenceOperation(ctx) {
		logging.Debug(logCtx, "prepare-commit-msg: skipped during git sequence operation",
			slog.String("strategy", "manual-commit"),
			slog.String("source", source),
		)
		return nil
	}

	// A trailer naming a checkpoint deleted from this clone goes first: kept,
	// post-commit would condense into the dead ID and re-create it.
	strippedDeleted := stripDeletedCheckpointTrailers(ctx, commitMsgFile)

	// Inherited trailers link the squashed commits' checkpoints; matching still
	// runs so work the session holds gets a checkpoint of its own.
	inherited := s.inheritSquashedCheckpointTrailers(ctx, commitMsgFile, source)
	recordInheritedTrailers(ctx, inherited)

	// A merge commit is skipped: the merged commits keep their own trailers.
	if source == "merge" {
		logging.Debug(logCtx, "prepare-commit-msg: skipped for source",
			slog.String("strategy", "manual-commit"),
			slog.String("source", source),
		)
		return nil
	}

	// Handle amend (source="commit") separately: preserve or restore trailer
	if source == "commit" {
		return s.prepareAmendCommitMsg(ctx, commitMsgFile, strippedDeleted)
	}

	repo, err := openRepositoryTimed(ctx)
	if err != nil {
		return nil
	}
	defer repo.Close()
	// Commits redone after a reset are links too: their trailers ride along.
	inherited, redone := s.withRedoneTrailers(ctx, repo, commitMsgFile, source, inherited)
	if redone.onlyRedone() {
		return nil // everything staged is work the inherited checkpoints hold
	}

	_, findSessionsSpan := perf.Start(ctx, "find_sessions_for_worktree")
	worktreePath, err := paths.WorktreeRoot(ctx)
	if err != nil {
		findSessionsSpan.RecordError(err)
		findSessionsSpan.End()
		return nil
	}

	// Union of worktree matching and identity matching (the committing
	// process's ancestry) — see findSessionsForCommitLinking; neither
	// suppresses the other. We match by worktree (not BaseCommit) because
	// the user may have made intermediate commits without entering new
	// prompts, causing HEAD to diverge
	sessions, err := s.findSessionsForCommitLinking(ctx, worktreePath)
	if s.prepareCommitMsgNotForSessions(ctx, logCtx, commitMsgFile, source, sessions, err) {
		findSessionsSpan.RecordError(err)
		findSessionsSpan.End()
		return nil
	}
	findSessionsSpan.End()
	// Recorded with the trailer, so post-commit keeps these sessions.
	ctx = withLinkedSessions(ctx, linkedSessionIDs(sessions))

	// Fast path: skip content detection for mid-turn agent commits. A session
	// whose agent provably did not make this commit is left to content
	// detection below.
	provenance := newCommitProvenance(ctx, sessions)
	if s.tryAgentCommitFastPath(ctx, commitMsgFile, provenance.withoutForeign(sessions), source, inherited) {
		return nil
	}

	// Check if any session has new content to condense
	_, filterSessionsSpan := perf.Start(ctx, "filter_sessions_with_content")
	sessionsWithContent := s.filterSessionsWithNewContent(ctx, repo, sessions, redone, provenance)
	filterSessionsSpan.End()

	if len(sessionsWithContent) == 0 {
		// No new content — no trailer needed
		logging.Debug(logCtx, "prepare-commit-msg: no content to link",
			slog.String("strategy", "manual-commit"),
			slog.String("source", source),
			slog.Int("sessions_found", len(sessions)),
		)
		return nil
	}
	// Recorded with the trailer, so post-commit keeps trusting the sessions
	// stamped on their shape alone, however they settle in between.
	ctx = withTrustedSessions(ctx, trustedSessionIDs(provenance.withoutForeign(sessionsWithContent), time.Now()))
	ctx = withStampedWork(ctx, sessionsWithContent)

	// Read current commit message
	_, readCommitMessageSpan := perf.Start(ctx, "read_commit_message")
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		readCommitMessageSpan.RecordError(err)
		readCommitMessageSpan.End()
		return nil
	}

	message := string(content)
	rules := messageCommentRules(ctx, message)

	// A trailer prepare already stamped is kept (the hook ran again); any
	// other is a link
	if existingCpID, found := stampedTrailer(ctx, message, rules, inherited); found {
		readCommitMessageSpan.End()
		logging.Debug(logCtx, "prepare-commit-msg: trailer already exists",
			slog.String("strategy", "manual-commit"),
			slog.String("source", source),
			slog.String("existing_checkpoint_id", existingCpID.String()),
		)
		return nil
	}
	readCommitMessageSpan.End()

	// Resolve the checkpoint ID and session metadata.
	_, resolveMetadataSpan := perf.Start(ctx, "resolve_session_metadata")
	checkpointID, err := checkpointIDForSessions(ctx, sessionsWithContent)
	if err != nil {
		resolveMetadataSpan.RecordError(err)
		resolveMetadataSpan.End()
		return fmt.Errorf("failed to generate checkpoint ID: %w", err)
	}

	agentType, commitLinking := s.trailerPromptContext(ctx, sessionsWithContent)
	resolveMetadataSpan.End()

	// Add trailer differently based on commit source
	// NOTE: TTY confirmation (askConfirmTTY) is intentionally NOT wrapped in a span
	// because it blocks on user input and would skew timing.
	switch source {
	case commitSourceMessage:
		// Using -m or -F: behavior depends on TTY availability and commit_linking setting
		switch {
		case !interactive.CanPromptInteractively():
			// No TTY (agent subprocess, CI) — auto-link without prompting
			message = addCheckpointTrailerAboveComments(message, checkpointID, rules)
		case commitLinking == settings.CommitLinkingAlways:
			// User previously chose "always" — auto-link without prompting
			message = addCheckpointTrailerAboveComments(message, checkpointID, rules)
		default:
			// Human at terminal — prompt interactively
			header := "Entire: Active " + string(agentType) + " session detected"
			var details []string
			if displayPrompt := s.displayLastPrompt(ctx, sessionsWithContent); displayPrompt != "" {
				details = append(details, "Last prompt: "+displayPrompt)
			}

			logging.Info(logCtx, CommitLinkingPromptLogMsg,
				slog.String("strategy", "manual-commit"),
				slog.String("source", source),
			)
			result := askConfirmTTY(header, details, "Link this commit to session context?", true)
			if result == ttyResultSkip {
				logging.Debug(logCtx, "prepare-commit-msg: user declined trailer",
					slog.String("strategy", "manual-commit"),
					slog.String("source", source),
				)
				return nil
			}
			if result == ttyResultLinkAlways {
				// Persist preference so future commits auto-link (non-fatal if it fails)
				if saveErr := saveCommitLinkingAlways(ctx); saveErr != nil {
					logging.Warn(logCtx, "prepare-commit-msg: failed to save commit_linking=always",
						slog.String("error", saveErr.Error()),
					)
				}
			}
			message = addCheckpointTrailerAboveComments(message, checkpointID, rules)
		}
	default:
		if rules.edited && rules.stripped {
			// Normal editor flow: add trailer with explanatory comment (will be stripped by git)
			message = addCheckpointTrailerWithComment(message, checkpointID, string(agentType), rules.prefix)
		} else {
			// --no-edit, or a cleanup mode that keeps comment lines: the
			// explanation would be recorded with the commit
			message = addCheckpointTrailerAboveComments(message, checkpointID, rules)
		}
	}

	if !recordStampedTrailer(ctx, checkpointID) {
		return nil
	}
	logging.Info(logCtx, "prepare-commit-msg: trailer added",
		slog.String("strategy", "manual-commit"),
		slog.String("source", source),
		slog.String("checkpoint_id", checkpointID.String()),
	)

	// Write updated message back
	_, writeCommitMessageSpan := perf.Start(ctx, "write_commit_message")
	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from git hook arg
		writeCommitMessageSpan.RecordError(err)
		writeCommitMessageSpan.End()
		return nil
	}
	writeCommitMessageSpan.End()

	return nil
}

// prepareCommitMsgNotForSessions reports whether this repository's sessions
// are not linked to the commit: listing them failed or found none (hooks must
// be resilient, so it silently skips), or the commit is a session's homed in
// another repository (prepareCrossRepoCommitMsg).
func (s *ManualCommitStrategy) prepareCommitMsgNotForSessions(ctx, logCtx context.Context, commitMsgFile, source string, sessions []*SessionState, listErr error) bool {
	if listErr == nil && s.prepareCrossRepoCommitMsg(ctx, commitMsgFile, sessions) {
		return true
	}
	if listErr != nil || len(sessions) == 0 {
		logging.Debug(logCtx, "prepare-commit-msg: no active sessions",
			slog.String("strategy", "manual-commit"),
			slog.String("source", source),
		)
		return true
	}
	return false
}

// trailerPromptContext returns what the trailer prompt shows and whether to
// ask: the first session's agent type and the commit_linking setting.
func (s *ManualCommitStrategy) trailerPromptContext(ctx context.Context, sessions []*SessionState) (types.AgentType, string) {
	var agentType types.AgentType
	if len(sessions) > 0 {
		agentType = sessions[0].AgentType
	}

	// Load commit_linking setting to decide whether to prompt
	commitLinking := settings.CommitLinkingPrompt // safe default
	if stngs, loadErr := settings.Load(ctx); loadErr == nil {
		commitLinking = stngs.GetCommitLinking()
	}
	return agentType, commitLinking
}

// displayLastPrompt returns the first session's last prompt for the trailer
// prompt: whitespace collapsed, truncated rune-safe.
func (s *ManualCommitStrategy) displayLastPrompt(ctx context.Context, sessions []*SessionState) string {
	if len(sessions) == 0 {
		return ""
	}
	return stringutil.TruncateRunes(stringutil.CollapseWhitespace(s.getLastPrompt(ctx, sessions[0])), 80, "...")
}

// openRepositoryTimed opens the repository under an "open_repository" perf span.
func openRepositoryTimed(ctx context.Context) (*git.Repository, error) {
	_, span := perf.Start(ctx, "open_repository")
	defer span.End()
	repo, err := OpenRepository(ctx)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	return repo, nil
}

// inheritSquashedCheckpointTrailers handles a commit made while `git merge
// --squash` is in progress (SQUASH_MSG present): the squashed commits'
// Entire-Checkpoint trailers are carried into the message when a staged path is
// one the recorded commits changed. `commit -m` reports source "message", not "squash", so this runs
// before the source switch — but only for those two sources: an amend must
// keep its own logic even when an abandoned squash left SQUASH_MSG behind.
// Returns the inherited IDs; nil when there are none or the message is
// unusable. Ordinary matching runs afterwards either way.
func (s *ManualCommitStrategy) inheritSquashedCheckpointTrailers(ctx context.Context, commitMsgFile, source string) []id.CheckpointID {
	if source != commitSourceMessage && source != "squash" {
		return nil
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	gitDir, err := GetGitDir(ctx)
	if err != nil {
		return nil
	}
	// SQUASH_MSG lives in the PER-WORKTREE git dir, like the sequencer markers.
	// The root is the shared registry handle (gitdir.OpenAt): never close it.
	root, err := gitdir.OpenAt(gitDir)
	if err != nil {
		return nil
	}
	squashMsg, err := osroot.ReadFileNoFollow(root, "SQUASH_MSG")
	if err != nil || !strings.Contains(string(squashMsg), trailers.CheckpointTrailerKey) {
		return nil // no squash in progress (or unreadable: fall through to normal matching), or nothing to inherit
	}
	repo, err := OpenRepository(ctx)
	if err != nil {
		return nil
	}
	defer repo.Close()
	squashed := squashedCommits(repo, squashMsg)
	inherited := withoutDeletedCheckpoints(ctx, squashedCheckpoints(ctx, squashed))
	if len(inherited) == 0 {
		return nil
	}
	touched, err := squashTouchesStagedPath(ctx, squashed)
	if err != nil {
		stripInheritedCheckpointTrailers(commitMsgFile, inherited)
		logging.Warn(logCtx, "prepare-commit-msg: could not read staged paths to check the squash message; not inheriting its trailers",
			slog.String("source", source),
			slog.String("error", err.Error()))
		return nil
	}
	if !touched {
		stripInheritedCheckpointTrailers(commitMsgFile, inherited)
		logging.Debug(logCtx, "prepare-commit-msg: ignored stale squash message whose commits changed none of the staged paths",
			slog.String("source", source),
			slog.Int("inherited", len(inherited)))
		return nil
	}
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		return nil // nothing inherited; let ordinary matching report its own failure
	}
	message := string(content)
	rules := messageCommentRules(ctx, message)
	// Only the final block links: git seeds an editor squash message with the
	// squashed commits' messages, their trailers indented in the body.
	present := make(map[string]bool)
	for _, cpID := range preparedFinalTrailers(message, rules) {
		present[cpID.String()] = true
	}
	added := 0
	for _, cpID := range inherited {
		if present[cpID.String()] {
			continue
		}
		message = addCheckpointTrailerAboveComments(message, cpID, rules)
		added++
	}
	if added == 0 {
		logging.Debug(logCtx, "prepare-commit-msg: squash in progress, message already carries the squashed trailers",
			slog.String("source", source),
			slog.Int("inherited", len(inherited)))
		return inherited
	}
	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from git hook arg
		return nil // nothing landed; hooks stay silent, ordinary matching may still try
	}
	logging.Info(logCtx, "prepare-commit-msg: inherited checkpoint trailers from the squashed commits",
		slog.String("strategy", "manual-commit"),
		slog.String("source", source),
		slog.Int("inherited", len(inherited)),
		slog.Int("added", added))
	return inherited
}

// squashedCommits returns the commits Git recorded in SQUASH_MSG, in its
// order, leaving out any this repository cannot read. Git writes each one's
// `commit <sha>` header unindented and indents its message, so a message line
// naming another commit is not a header.
func squashedCommits(repo *git.Repository, squashMsg []byte) []*object.Commit {
	var commits []*object.Commit
	for _, line := range strings.Split(string(squashMsg), "\n") {
		hash, ok := strings.CutPrefix(line, "commit ")
		if !ok || !plumbing.IsHash(hash) {
			continue
		}
		if commit, err := repo.CommitObject(plumbing.NewHash(hash)); err == nil {
			commits = append(commits, commit)
		}
	}
	return commits
}

// squashedCheckpoints returns the checkpoints the squashed commits link, each
// read from the recorded commit as LinkedCheckpoints reads it. SQUASH_MSG
// indents their messages, so a checkpoint a body only mentions would read
// just like a trailer there.
func squashedCheckpoints(ctx context.Context, squashed []*object.Commit) []id.CheckpointID {
	linked := linkedCheckpointsReader(ctx)
	var ids []id.CheckpointID
	for _, commit := range squashed {
		for _, cpID := range linked(commit.Message) {
			if !slices.Contains(ids, cpID) {
				ids = append(ids, cpID)
			}
		}
	}
	return ids
}

// squashTouchesStagedPath reports whether a staged path is one that a
// squashed commit changed. Git leaves SQUASH_MSG behind when a squash is
// abandoned, so the file alone is not proof that the current staged work
// belongs to those commits; matching paths rather than content keeps a squash
// whose files were touched up before committing.
// An error means the staged paths could not be read, so the answer is unknown.
func squashTouchesStagedPath(ctx context.Context, squashed []*object.Commit) (bool, error) {
	files, err := getStagedFiles(ctx)
	if err != nil {
		return false, err
	}
	if len(files) == 0 {
		return false, nil
	}
	staged := make(map[string]bool, len(files))
	for _, f := range files {
		staged[f] = true
	}
	return slices.ContainsFunc(squashed, func(commit *object.Commit) bool { return commitChangesAnyPath(commit, staged) }), nil
}

// commitChangesAnyPath reports whether c changed one of wanted relative to its
// first parent (or added it, for a root commit).
func commitChangesAnyPath(c *object.Commit, wanted map[string]bool) bool {
	tree, err := c.Tree()
	if err != nil {
		return false
	}
	var parentTree *object.Tree
	if parent, err := c.Parents().Next(); err == nil {
		if parentTree, err = parent.Tree(); err != nil {
			return false
		}
	}
	changes, err := object.DiffTree(parentTree, tree)
	if err != nil {
		return false
	}
	for _, change := range changes {
		if wanted[change.To.Name] || wanted[change.From.Name] {
			return true
		}
	}
	return false
}

func stripInheritedCheckpointTrailers(commitMsgFile string, inherited []id.CheckpointID) {
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		return
	}
	remove := make(map[string]bool, len(inherited))
	for _, cpID := range inherited {
		remove[trailers.CheckpointTrailerKey+": "+cpID.String()] = true
	}
	lines := strings.Split(string(content), "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !remove[strings.TrimSpace(line)] {
			kept = append(kept, line)
		}
	}
	if err := os.WriteFile(commitMsgFile, []byte(strings.Join(kept, "\n")), 0o600); err != nil { //nolint:gosec // path from git hook arg
		return // hooks stay silent on failure
	}
}

// handleAmendCommitMsg handles the prepare-commit-msg hook for amend operations
// (source="commit"). It preserves existing trailers or restores from LastCheckpointID.
func (s *ManualCommitStrategy) handleAmendCommitMsg(ctx context.Context, commitMsgFile string, strippedDeleted bool) error {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	// Read current commit message
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		return nil
	}

	message := string(content)

	// If the final trailer block already has a live trailer, keep it unchanged;
	// an ID elsewhere in the message is not this commit's link. A deleted ID
	// still mentioned somewhere (not as a whole trailer line, so not stripped)
	// does not count: preserving on it would keep the dead checkpoint linked.
	// Every final-block trailer is also a mention, so a message without one
	// skips reading the comment prefix from git config.
	if mentioned := trailers.ParseAllCheckpoints(message); len(mentioned) > 0 {
		if live := withoutDeletedCheckpoints(ctx, preparedFinalTrailers(message, messageCommentRules(ctx, message))); len(live) > 0 {
			logging.Debug(logCtx, "prepare-commit-msg: amend preserves existing trailer",
				slog.String("strategy", "manual-commit"),
				slog.String("checkpoint_id", live[0].String()),
			)
			return nil
		}
		if len(withoutDeletedCheckpoints(ctx, mentioned)) == 0 {
			strippedDeleted = true
		}
	}

	// No trailer in message — check if any session has LastCheckpointID to restore
	worktreePath, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return nil
	}

	sessions, err := s.findSessionsForWorktree(ctx, worktreePath)
	if err != nil || len(sessions) == 0 {
		return nil
	}

	// For amend, HEAD^ is the commit being amended, and HEAD is where we are now.
	// We need to match sessions whose BaseCommit equals HEAD (the commit being amended
	// was created from this base). This prevents stale sessions from injecting
	// unrelated checkpoint IDs.
	repo, repoErr := OpenRepository(ctx)
	if repoErr != nil {
		return nil
	}
	defer repo.Close()
	head, headErr := repo.Head()
	if headErr != nil {
		return nil
	}
	currentHead := head.Hash().String()

	// Find first matching session with LastCheckpointID to restore.
	// LastCheckpointID is set after condensation completes.
	for _, state := range sessions {
		if state.BaseCommit != currentHead {
			continue
		}
		if state.LastCheckpointID.IsEmpty() {
			continue
		}
		// A delete lists the ID before clearing it from session state, so an
		// amend racing that window must not restore it.
		if len(withoutDeletedCheckpoints(ctx, []id.CheckpointID{state.LastCheckpointID})) == 0 {
			continue
		}
		cpID := state.LastCheckpointID
		source := "LastCheckpointID"

		// Restore the trailer. It is not recorded as stamped: post-commit
		// condenses into an existing checkpoint for the session that owns it
		// without a stamp, and a record left by a cancelled amend would let a
		// later commit naming this ID skip its own trailer.
		message = addCheckpointTrailerAboveComments(message, cpID, messageCommentRules(ctx, message))
		if writeErr := os.WriteFile(commitMsgFile, []byte(message), 0o600); writeErr != nil { //nolint:gosec // path from git hook arg
			return nil
		}

		logging.Info(logCtx, "prepare-commit-msg: restored trailer on amend",
			slog.String("strategy", "manual-commit"),
			slog.String("checkpoint_id", cpID.String()),
			slog.String("session_id", state.SessionID),
			slog.String("source", source),
		)
		return nil
	}

	if strippedDeleted {
		// The amended commit's checkpoint was deleted. Work a session still
		// holds gets a fresh checkpoint (see stampFreshCheckpointForAmend for
		// how this differs from an ordinary commit's linking).
		s.stampFreshCheckpointForAmend(ctx, repo, worktreePath, commitMsgFile)
		return nil
	}

	// No checkpoint ID found - leave message unchanged
	logging.Debug(logCtx, "prepare-commit-msg: amend with no checkpoint to restore",
		slog.String("strategy", "manual-commit"),
	)
	return nil
}

// stampFreshCheckpointForAmend links an amend whose deleted checkpoint trailer
// was removed to a new checkpoint when a session has new content for it. With
// nothing new, the amend simply carries no trailer.
//
// It runs only the core of ordinary linking: find the linkable sessions, keep
// those with new content, pick their checkpoint ID, and append a plain
// trailer. It deliberately skips the rest of PrepareCommitMsg's path: no
// mid-turn agent fast path, no TTY link prompt, and no explanatory editor
// comment beside the trailer. An amend's
// source is always "commit", and the old trailer it replaces carried no
// comment either.
func (s *ManualCommitStrategy) stampFreshCheckpointForAmend(ctx context.Context, repo *git.Repository, worktreePath, commitMsgFile string) {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	sessions, err := s.findSessionsForCommitLinking(ctx, worktreePath)
	if err != nil || len(sessions) == 0 {
		return
	}
	ctx = withLinkedSessions(ctx, linkedSessionIDs(sessions))
	provenance := newCommitProvenance(ctx, sessions)
	withContent := s.filterSessionsWithNewContent(ctx, repo, sessions, redo{}, provenance)
	if len(withContent) == 0 {
		return
	}
	ctx = withTrustedSessions(ctx, trustedSessionIDs(provenance.withoutForeign(withContent), time.Now()))
	cpID, err := checkpointIDForSessions(ctx, withContent)
	if err != nil {
		return
	}
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		return
	}
	message := string(content)
	message = addCheckpointTrailerAboveComments(message, cpID, messageCommentRules(ctx, message))
	if !recordStampedTrailer(ctx, cpID) {
		return
	}
	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from git hook arg
		return
	}
	logging.Info(logCtx, "prepare-commit-msg: amend of a deleted checkpoint linked to a new one",
		slog.String("strategy", "manual-commit"),
		slog.String("checkpoint_id", cpID.String()),
	)
}

// withoutDeletedCheckpoints drops IDs deleted from this clone, so inheriting
// trailers (squash, redo) cannot put back one stripDeletedCheckpointTrailers
// removed. An unreadable list filters nothing: hooks fail open.
func withoutDeletedCheckpoints(ctx context.Context, ids []id.CheckpointID) []id.CheckpointID {
	if len(ids) == 0 {
		return ids
	}
	deleted, err := checkpoint.LoadDeletedCheckpoints(ctx)
	if err != nil || len(deleted) == 0 {
		return ids
	}
	kept := make([]id.CheckpointID, 0, len(ids))
	for _, cpID := range ids {
		if !deleted.Contains(cpID) {
			kept = append(kept, cpID)
		}
	}
	return kept
}

// stripDeletedCheckpointTrailers removes Entire-Checkpoint trailers naming
// checkpoints deleted from this clone, reporting whether the message file was
// actually rewritten. Every whole (possibly indented) trailer line after the
// subject and above any scissors line is considered, by the same matcher that
// decides what to remove (see trailers.RemoveCheckpointTrailers). A list that
// cannot be read strips nothing: hooks fail open.
func stripDeletedCheckpointTrailers(ctx context.Context, commitMsgFile string) bool {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	deleted, err := checkpoint.LoadDeletedCheckpoints(ctx)
	if err != nil {
		logging.Debug(logCtx, "prepare-commit-msg: deleted checkpoints list unavailable",
			slog.String("error", err.Error()))
		return false
	}
	if len(deleted) == 0 {
		return false
	}
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		return false
	}
	stripped, removed := trailers.RemoveCheckpointTrailers(string(content), deleted.Contains)
	if len(removed) == 0 {
		return false
	}
	if err := os.WriteFile(commitMsgFile, []byte(stripped), 0o600); err != nil { //nolint:gosec // path from git hook arg
		logging.Debug(logCtx, "prepare-commit-msg: could not rewrite message without deleted trailers",
			slog.String("error", err.Error()))
		return false
	}
	logging.Info(logCtx, "prepare-commit-msg: removed trailers of deleted checkpoints",
		slog.Int("removed", len(removed)))
	return true
}

// PostCommit is called by the git post-commit hook after a commit is created.
// Uses the session state machine to determine what action to take per session:
//   - ACTIVE → condense immediately (each commit gets its own checkpoint)
//   - IDLE → condense immediately
//   - ENDED → condense if files touched, discard if empty
//
// After condensation, remaining uncommitted files are carried forward in
// session state (FilesTouched) so the next commit gets its own checkpoint.

// postCommitActionHandler implements session.ActionHandler for PostCommit.
// Each session in the loop gets its own handler with per-session context.
// Handler methods use the *State parameter from ApplyTransition (same pointer
// as the state being transitioned) rather than capturing state separately.
type postCommitActionHandler struct {
	s                          *ManualCommitStrategy
	ctx                        context.Context
	repo                       *git.Repository
	checkpointID               id.CheckpointID
	head                       *plumbing.Reference
	commit                     *object.Commit
	newHead                    string
	repoDir                    string
	committedFileSet           map[string]struct{}
	hasNew                     bool
	filesTouchedBefore         []string
	touchedFileHashes          map[string]string // TouchedFileHashes before condensation cleared them
	sessionsWithCommittedFiles int               // number of processable sessions that have tracked files
	// liveTaskClaimsCommit reports whether the session's in-flight subagents
	// modified a committed file. Evaluated lazily: only the read-only gate
	// needs it, and only for a session it would otherwise drop.
	liveTaskClaimsCommit func() bool
	// foreign marks a session whose agent provably did not make this commit
	// (see commitProvenance); it condenses only on committed-file overlap.
	foreign bool
	// agentCommitFiles is set when the session's own agent made this commit
	// mid-turn (isAgentOwnCommit): its checkpoint credits these committed
	// files (wholeCommitCreditFiles).
	agentCommitFiles map[string]struct{}
	// trustedByPrepare marks a session prepare-commit-msg stamped this
	// commit's trailer for without overlap evidence (trustedSessionIDs), in a
	// commit no session's tracked files claim. It keeps the overlap-check
	// bypass once the session has settled, so the trailer prepare wrote is
	// condensed into.
	trustedByPrepare bool

	// Cached git objects — resolved once per PostCommit invocation to avoid
	// redundant reads across filesOverlapWithContent, filesWithRemainingAgentChanges,
	// and CondenseSession.
	headTree   *object.Tree // HEAD commit tree (shared across all sessions)
	parentTree *object.Tree // HEAD's first parent tree (shared, nil for initial commits)

	// Output: set by handler methods, read by caller after TransitionAndLog.
	// condensed is true only when CondenseSession wrote data to the metadata branch.
	// Both failures and skips (no transcript/files) leave condensed=false, which
	// keeps the session's pending work and defers FullyCondensed marking.
	condensed bool
	// newSkillEvents are the skill events condensation appended to session
	// state; the PostCommit loop forwards them to telemetry after the
	// session's MutateSessionState saves.
	newSkillEvents []agent.SkillEvent
	// condensedSignal is the missed-opportunity adoption signal snapshotted
	// by condensation; emitted by the PostCommit loop after the session's
	// MutateSessionState saves.
	condensedSignal *commitCondensedSignal
	// condensedTelemetry is the commit-scoped emitter; the handler passes its
	// memoized gate into condensation so the search-usage transcript scan is
	// skipped entirely when telemetry is opted out or not opted in.
	condensedTelemetry *commitCondensedEmitter
	// storedRoot is the .entire root condensation read the session's stored
	// transcript and prompt copy from (storedSessionRoot), resolved once and
	// reused by the release after carry-forward so both act on the same copy.
	storedRoot *os.Root
}

// searchProbeGate adapts the emitter's memoized telemetry gate to the
// condenseOpts shape; nil when no emitter was wired (defensive — PostCommit
// always wires one), which condensation reads as "don't scan".
func (h *postCommitActionHandler) searchProbeGate() func() bool {
	if h.condensedTelemetry == nil {
		return nil
	}
	return func() bool { return h.condensedTelemetry.searchProbeAllowed(h.ctx) }
}

func (h *postCommitActionHandler) HandleCondense(state *session.State) error {
	logCtx := logging.WithComponent(h.ctx, "checkpoint")
	now := time.Now()
	hasLiveTask := idleWithLiveTaskRecord(state, now)
	liveTaskEvidence := hasFreshLiveTaskRecord(state, now)
	shouldCondense := h.shouldCondenseWithOverlapCheck(state.Phase.IsActive(), state.LastInteractionTime, hasLiveTask || h.trustedByPrepare, liveTaskEvidence)

	logging.Debug(logCtx, "post-commit: HandleCondense decision",
		slog.String("session_id", state.SessionID),
		slog.String("phase", string(state.Phase)),
		slog.Bool("has_new", h.hasNew),
		slog.Bool("idle_with_live_task", hasLiveTask),
		slog.Bool("trusted_by_prepare", h.trustedByPrepare),
		slog.Bool("live_task_evidence", liveTaskEvidence),
		slog.Int("task_records", len(state.TaskRecords)),
		slog.Bool("should_condense", shouldCondense),
	)

	if shouldCondense {
		h.storedRoot = storedSessionRootOrNil(h.ctx, state)
		h.condensed, h.newSkillEvents, h.condensedSignal = h.s.condenseAndUpdateState(h.ctx, h.repo, h.checkpointID, state, h.head, h.committedFileSet, condenseOpts{
			repoDir:            h.repoDir,
			writtenByCommit:    h.newHead,
			searchProbeAllowed: h.searchProbeGate(),
			storedRoot:         h.storedRoot,
			agentCommitFiles:   h.agentCommitFiles,
		})
	} else {
		h.s.updateBaseCommitIfChanged(h.ctx, state, h.newHead, h.repoDir)
	}
	return nil
}

func (h *postCommitActionHandler) HandleCondenseIfFilesTouched(state *session.State) error {
	logCtx := logging.WithComponent(h.ctx, "checkpoint")
	now := time.Now()
	shouldCondense := len(state.FilesTouched) > 0 && h.shouldCondenseWithOverlapCheck(state.Phase.IsActive(), state.LastInteractionTime, idleWithLiveTaskRecord(state, now), hasFreshLiveTaskRecord(state, now))

	logging.Debug(logCtx, "post-commit: HandleCondenseIfFilesTouched decision",
		slog.String("session_id", state.SessionID),
		slog.String("phase", string(state.Phase)),
		slog.Bool("has_new", h.hasNew),
		slog.Int("files_touched", len(state.FilesTouched)),
		slog.Bool("should_condense", shouldCondense),
	)

	if shouldCondense {
		h.storedRoot = storedSessionRootOrNil(h.ctx, state)
		h.condensed, h.newSkillEvents, h.condensedSignal = h.s.condenseAndUpdateState(h.ctx, h.repo, h.checkpointID, state, h.head, h.committedFileSet, condenseOpts{
			repoDir:            h.repoDir,
			writtenByCommit:    h.newHead,
			searchProbeAllowed: h.searchProbeGate(),
			storedRoot:         h.storedRoot,
			agentCommitFiles:   h.agentCommitFiles,
		})
	} else {
		h.s.updateBaseCommitIfChanged(h.ctx, state, h.newHead, h.repoDir)
	}
	return nil
}

// isAgentOwnCommit reports whether the session's own agent made this commit
// during an ACTIVE turn: positive provenance evidence (commitProvenance), a
// non-merge commit, and no rebase or cherry-pick replaying older commits. A
// commit the agent makes is its work even when a file in it predates the
// session's baseline (a file copied in before the first prompt), so its
// checkpoint credits every committed file. This covers nested agents (codex
// exec inside Claude: both sessions are named, both count) and a `!git commit`
// typed inside the agent, which runs under the agent's process. Merges keep
// the recorded ∩ committed rule: they carry other branches' work. A user
// commit after the turn ends is not ACTIVE and keeps that rule too.
func isAgentOwnCommit(origin commitOrigin, state *SessionState, commit *object.Commit, rebaseInProgress bool) bool {
	return origin == originAgentMade && state.Phase.IsActive() && commit != nil &&
		commit.NumParents() <= 1 && !rebaseInProgress
}

// wholeCommitCreditFiles returns the committed files an agent's own commit
// (isAgentOwnCommit) credits to its session, or nil for a cherry-pick
// (including one finished by hand after a conflict), a revert, or a commit
// that re-commits a path an earlier reset dropped (see resetDroppedPaths).
// Merges, rebases and squashes are excluded before this. An amend credits only
// the files it changed in the amended commit; the rest are the pre-amend
// commit's work. Because the amend rewrites the same checkpoint, priorFiles
// supplies what the session already credited there, and those still in the
// commit are kept. A commit HEAD's reflog does not record (unreadable, or
// core.logAllRefUpdates=false) earns nothing: withholding is the safe side.
func wholeCommitCreditFiles(ctx context.Context, repoDir string, commit *object.Commit, committed map[string]struct{}, priorFiles func() []string) map[string]struct{} {
	entries := headReflog(ctx)
	if len(entries) == 0 || !entries[0].newHash.Equal(commit.Hash) {
		return nil
	}
	latest := entries[0]
	action := reflogAction(latest.msg)
	if strings.HasPrefix(action, "commit") {
		dropped, ok := resetDroppedPaths(ctx, repoDir, entries[1:])
		if !ok {
			return nil
		}
		for f := range dropped {
			if _, ok := committed[f]; ok {
				// e.g. `git reset --soft HEAD~N && git commit [--amend]`: the
				// commit carries the replaced commits' work.
				return nil
			}
		}
	}
	switch action {
	case "commit (amend)":
		amended, err := gitops.DiffTreeFiles(ctx, repoDir, latest.oldHash.String(), commit.Hash.String())
		if err != nil {
			logging.Warn(logging.WithComponent(ctx, "checkpoint"), "post-commit: git diff-tree for an amend failed; no whole-commit credit",
				slog.String("error", err.Error()))
			return nil
		}
		credited := make(map[string]struct{}, len(amended))
		for f := range amended {
			if _, ok := committed[f]; ok {
				credited[f] = struct{}{}
			}
		}
		for _, f := range priorFiles() {
			if _, ok := committed[f]; ok {
				credited[f] = struct{}{}
			}
		}
		return credited
	case "commit (cherry-pick)":
		// A conflicted cherry-pick finished with `git commit`: git has removed
		// CHERRY_PICK_HEAD by post-commit, so only the reflog tells.
		return nil
	case "commit", "commit (initial)":
		return committed
	default:
		return nil
	}
}

// reflogAction is the action of a reflog message: the text before ": ", so a
// tool's GIT_REFLOG_ACTION such as "commit-custom-tool" is not a commit.
func reflogAction(msg string) string {
	action, _, _ := strings.Cut(msg, ": ")
	return action
}

// resetDroppedPaths returns the paths a reset dropped, when the nearest entry
// before the commit that moved HEAD (looking past earlier commits, stashes and
// branch switches that leave HEAD where it is) is a reset; nil otherwise. The
// paths are the tree diff between the reset's old and new HEAD, so dropped
// commits still on a remote count too. ok is false when that diff cannot be
// read, so the caller withholds credit.
func resetDroppedPaths(ctx context.Context, repoDir string, entries []reflogEntry) (map[string]struct{}, bool) {
	for _, e := range entries {
		switch action := reflogAction(e.msg); {
		case strings.HasPrefix(action, "commit"), e.oldHash == e.newHash:
			continue
		case action == "reset":
			dropped, err := gitops.DiffTreeFiles(ctx, repoDir, e.newHash.String(), e.oldHash.String())
			if err != nil {
				return nil, false
			}
			return dropped, true
		}
		return nil, true
	}
	return nil, true
}

// checkpointSessionFiles returns the files_touched sessionID already has in
// checkpointID, or nil when the checkpoint or session is not stored yet.
func (s *ManualCommitStrategy) checkpointSessionFiles(ctx context.Context, repo *git.Repository, checkpointID id.CheckpointID, sessionID string) []string {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	warn := func(err error) {
		logging.Warn(logCtx, "post-commit: cannot read the amended checkpoint; its earlier files are not kept",
			slog.String("checkpoint_id", checkpointID.String()), slog.String("error", err.Error()))
	}
	store, err := s.getPersistentStore(ctx, repo)
	if err != nil {
		warn(err)
		return nil
	}
	summary, err := store.Read(ctx, checkpointID)
	if errors.Is(err, checkpoint.ErrCheckpointNotFound) || (err == nil && summary == nil) {
		return nil
	}
	if err != nil {
		warn(err)
		return nil
	}
	for i := range summary.Sessions {
		meta, err := store.ReadSessionMetadata(ctx, checkpointID, i)
		if err != nil {
			warn(err)
			continue
		}
		if meta != nil && meta.SessionID == sessionID {
			return meta.FilesTouched
		}
	}
	return nil
}

// shouldCondenseWithOverlapCheck returns true if the session should be condensed
// into this commit. Two shapes skip the overlap check: an ACTIVE session with
// recent interaction, and an IDLE session with a fresh in-flight task record.
// trusted carries the second, and also a session prepare-commit-msg stamped
// this commit's trailer for in either shape, however it has settled since,
// when no session's tracked files claim the commit (trustedByPrepare). Both
// are still subject to the read-only gate — a session with no tracked files
// while another session claims the committed files is somebody else's commit,
// unless a running subagent of the session wrote one of them (liveTaskEvidence; an
// ACTIVE session counts too, since it keeps working while its subagent runs). Every
// other session (a stale ACTIVE one, an IDLE one with no fresh in-flight
// record, an ENDED one) must show file-overlap evidence between its tracked files and the
// committed files, and so must a session whose agent provably did not make the
// commit, though for that one a running subagent's committed edit counts.
func (h *postCommitActionHandler) shouldCondenseWithOverlapCheck(isActive bool, lastInteraction *time.Time, trusted, liveTaskEvidence bool) bool {
	if !h.hasNew {
		return false
	}
	// PrepareCommitMsg already vetted the trailer for these two shapes, and an
	// in-flight record has no files yet, so overlap is unsatisfiable for it.
	// LastInteractionTime keeps a stale ACTIVE session (agent killed without a
	// Stop hook) from condensing into every subsequent commit.
	if !h.foreign && ((isActive && isRecentInteraction(lastInteraction)) || trusted) {
		if h.sessionsWithCommittedFiles > 0 && len(h.filesTouchedBefore) == 0 && !h.liveTaskCoauthored(liveTaskEvidence) {
			logging.Debug(logging.WithComponent(h.ctx, "checkpoint"), "post-commit: skipping read-only session (no tracked files, other sessions claim committed files)",
				slog.Bool("is_active", isActive),
				slog.Int("sessions_with_committed_files", h.sessionsWithCommittedFiles),
			)
			return false
		}
		return true
	}
	// A running subagent's edit is overlap too: its files reach
	// filesTouchedBefore only when it completes. This keeps a foreign parent
	// whose subagent wrote a committed file.
	if h.liveTaskCoauthored(liveTaskEvidence) {
		return true
	}
	if len(h.filesTouchedBefore) == 0 {
		return false // No files tracked = no overlap evidence
	}
	// Only check files that were actually changed in this commit.
	// Without this, files that exist in the tree but weren't changed
	// would pass the "modified file" check in filesOverlapWithContent
	// (because the file exists in the parent tree), causing stale
	// sessions to be incorrectly condensed.
	var committedTouchedFiles []string
	for _, f := range h.filesTouchedBefore {
		if _, ok := h.committedFileSet[f]; ok {
			committedTouchedFiles = append(committedTouchedFiles, f)
		}
	}
	if len(committedTouchedFiles) == 0 {
		return false
	}
	return filesOverlapWithContent(h.ctx, h.touchedFileHashes, h.commit, committedTouchedFiles, overlapOpts{
		headTree:      h.headTree,
		parentTree:    h.parentTree,
		hasParentTree: true,
	})
}

// liveTaskFetchBudget is how long the co-authorship checks of all a commit's
// sessions may spend together, counted from the start of the commit's session
// loop. They are best-effort, and a running subagent's files are recorded when
// it completes anyway. Condensation's re-exports of completed tasks, which
// cannot be redone, are not bounded by it: each session's condensation keeps
// its own agent.SubagentFetchBudget.
const liveTaskFetchBudget = 10 * time.Second

type liveTaskFetchDeadlineKey struct{}

// withCoauthorshipFetchDeadline sets the deadline the commit's co-authorship
// checks share. It sets no fetch budget on ctx itself, so condensation's
// re-exports still start their own per session.
func withCoauthorshipFetchDeadline(ctx context.Context, now time.Time) context.Context {
	return context.WithValue(ctx, liveTaskFetchDeadlineKey{}, now.Add(liveTaskFetchBudget))
}

// ensureCoauthorshipFetchDeadline is withCoauthorshipFetchDeadline unless ctx
// already carries one, which it never extends.
func ensureCoauthorshipFetchDeadline(ctx context.Context, now time.Time) context.Context {
	if _, ok := ctx.Value(liveTaskFetchDeadlineKey{}).(time.Time); ok {
		return ctx
	}
	return withCoauthorshipFetchDeadline(ctx, now)
}

// withLiveTaskFetchDeadline caps ctx's fetch budget at the commit's
// co-authorship deadline, when one is set.
func withLiveTaskFetchDeadline(ctx context.Context) context.Context {
	if deadline, ok := ctx.Value(liveTaskFetchDeadlineKey{}).(time.Time); ok {
		return agent.WithSubagentFetchDeadline(ctx, deadline)
	}
	return ctx
}

// liveTaskCoauthored reports whether a session with a live task record
// contributed to this commit through a running subagent. The subagent's edits
// are not in FilesTouched until it completes, so without this a session
// co-authoring a commit that another session also claims looks read-only.
// liveTaskEvidence is hasFreshLiveTaskRecord's answer for the session.
func (h *postCommitActionHandler) liveTaskCoauthored(liveTaskEvidence bool) bool {
	return liveTaskEvidence && h.liveTaskClaimsCommit != nil && h.liveTaskClaimsCommit()
}

const (
	staleEndedSessionWarnThreshold = 3                   // warn when ≥ this many stale sessions
	staleEndedSessionWarnInterval  = 24 * time.Hour      // rate-limit window
	staleEndedSessionWarnFile      = ".warn-stale-ended" // sentinel file name in entire-sessions/
)

// stderrWriter is the destination for user-facing warnings emitted outside of
// Cobra command output (e.g. from PostCommit). Tests can swap this to capture
// output without mutating the process-global os.Stderr.
var stderrWriter io.Writer = os.Stderr

// noticeTerminal writes a notice where the person who ran git sees it and
// reports whether it reached one. The installed post-commit hook discards
// stderr (see buildHookSpecs), so with a person at a terminal the notice goes
// to that terminal, as askConfirmTTY's prompt does. Under test, or with nobody
// to read it, it goes to stderrWriter instead and reports false.
func noticeTerminal(line string) bool {
	if !interactive.UnderTest() && interactive.CanPromptInteractively() {
		if tty, err := interactive.OpenPromptTTY(); err == nil {
			defer tty.Close()
			fmt.Fprintln(tty, line)
			return true
		}
	}
	fmt.Fprintln(stderrWriter, line)
	return false
}

type legacyDivergedNoticeKey struct{}

// withLegacyDivergedNotice scopes noticeLegacyDiverged to one commit.
func withLegacyDivergedNotice(ctx context.Context) context.Context {
	return context.WithValue(ctx, legacyDivergedNoticeKey{}, &sync.Once{})
}

// noticeLegacyDiverged tells the person that checkpointID was refused because
// its v1 copies diverged. Every session that owns the checkpoint fails on it
// in the same commit, so within a commit's context it prints once.
func noticeLegacyDiverged(ctx context.Context, checkpointID id.CheckpointID) {
	text := fmt.Sprintf("[entire] Checkpoint %s was not saved. This commit's session work will be saved with your next "+
		"commit instead. Run 'entire doctor migrate-checkpoints' to fix it.", checkpointID)
	if once, ok := ctx.Value(legacyDivergedNoticeKey{}).(*sync.Once); ok {
		once.Do(func() { noticeTerminal(text) })
		return
	}
	noticeTerminal(text)
}

// warnStaleEndedSessions emits a rate-limited warning to the terminal when too
// many non-FullyCondensed ENDED sessions are accumulating.
func warnStaleEndedSessions(ctx context.Context, count int) {
	warnStaleEndedSessionsTo(ctx, count, noticeTerminal)
}

func warnStaleEndedSessionsTo(ctx context.Context, count int, show func(string) bool) {
	root, err := gitdir.Open(ctx)
	if err != nil {
		return // fail-open
	}
	warnFile := session.SessionStateDirName + "/" + staleEndedSessionWarnFile
	if info, statErr := root.Lstat(warnFile); statErr == nil {
		if time.Since(info.ModTime()) < staleEndedSessionWarnInterval {
			return // rate-limited
		}
	}
	seen := show(fmt.Sprintf(
		"\nentire: %d ended session(s) are accumulating and slowing down commits.\n"+
			"Run 'entire doctor' to condense them and restore commit performance.\n",
		count,
	))
	if !seen {
		// Nobody saw it, so the window stays open for the next commit.
		return
	}
	//nolint:errcheck // Best-effort warning — fail-open if file ops fail
	_ = osroot.MkdirAllNoSymlink(root, session.SessionStateDirName, 0o750)
	//nolint:errcheck // Best-effort sentinel file write
	_ = jsonutil.WriteFileAtomicIn(root, warnFile, []byte{}, 0o644)
}

// activeSessionInteractionThreshold is the maximum age of LastInteractionTime
// for an ACTIVE session to be considered genuinely active. 24h is generous
// because LastInteractionTime only updates at TurnStart, not per-tool-call.
const activeSessionInteractionThreshold = 24 * time.Hour

// isRecentInteraction returns true if lastInteraction is non-nil and within
// activeSessionInteractionThreshold of now.
func isRecentInteraction(lastInteraction *time.Time) bool {
	return lastInteraction != nil && time.Since(*lastInteraction) < activeSessionInteractionThreshold
}

// idleWithLiveTaskRecord reports whether state is an IDLE session with a
// recently-started task record that is still in flight — the second shape
// trusted to link and condense commits without overlap evidence. An in-flight
// background subagent may be the process making this commit, and its files are
// not known until it completes, so presence is the only evidence available.
// A completed record is not trusted: its subagent can no longer be committing,
// and completion already merged its files into FilesTouched, so the ordinary
// overlap check decides for it. Trusting it let a read-only reviewer's record
// condense into another session's commit.
//
// ENDED is excluded because an ENDED session's records belong to its own final
// condensation, not to this commit. Bounded per record's StartedAt: a subagent
// that dies without a completion signal must not make every later no-TTY commit
// a trailer candidate forever. 24h matches activeSessionInteractionThreshold's
// generosity.
//
// Shared by tryAgentCommitFastPath's eligibility check,
// filterSessionsWithNewContent's trailer gate, and
// shouldCondenseWithOverlapCheck's overlap-check bypass so the trigger and
// the condensation trust can never drift apart into two different rules.
func idleWithLiveTaskRecord(state *SessionState, now time.Time) bool {
	return state.Phase == session.PhaseIdle && hasFreshLiveTaskRecord(state, now)
}

// condensesWithoutOverlap reports whether state has, at now, one of the two
// shapes shouldCondenseWithOverlapCheck condenses without file-overlap
// evidence: ACTIVE with recent interaction, or IDLE with a fresh in-flight
// task record (idleWithLiveTaskRecord).
func condensesWithoutOverlap(state *SessionState, now time.Time) bool {
	return (state.Phase.IsActive() && isRecentInteraction(state.LastInteractionTime)) || idleWithLiveTaskRecord(state, now)
}

// trustedSessionIDs returns the IDs of the states, none foreign to the commit,
// that prepare-commit-msg stamps a trailer for on their shape alone
// (condensesWithoutOverlap at now). Prepare records them with the trailer
// (withTrustedSessions), and post-commit keeps that trust for them: the commit
// can wait on the TTY prompt or the message editor for any length of time,
// and meanwhile a read-only subagent can finish or a read-only turn end.
// Judged afresh, such a session has no tracked files to show overlap, and the
// commit would keep a trailer naming a checkpoint that is never written.
func trustedSessionIDs(states []*SessionState, now time.Time) []string {
	var ids []string
	for _, state := range states {
		if condensesWithoutOverlap(state, now) {
			ids = append(ids, state.SessionID)
		}
	}
	return ids
}

// hasFreshLiveTaskRecord reports whether a session that has not ENDED has a
// task record in flight that started within activeSessionInteractionThreshold.
// It decides only whether a running subagent's edits are evidence for a
// commit, never whether to skip the overlap check (idleWithLiveTaskRecord):
// an ACTIVE session keeps working while its background subagent runs, so the
// evidence applies in either phase.
func hasFreshLiveTaskRecord(state *SessionState, now time.Time) bool {
	if state.Phase == session.PhaseEnded {
		return false
	}
	for _, task := range state.LiveTaskRecords() {
		if now.Sub(task.StartedAt) < activeSessionInteractionThreshold {
			return true
		}
	}
	return false
}

func (h *postCommitActionHandler) HandleDiscardIfNoFiles(state *session.State) error {
	if len(state.FilesTouched) == 0 {
		logging.Debug(logging.WithComponent(h.ctx, "checkpoint"), "post-commit: skipping empty ended session (no files to condense)",
			slog.String("session_id", state.SessionID),
		)
	}
	h.s.updateBaseCommitIfChanged(h.ctx, state, h.newHead, h.repoDir)
	return nil
}

func (h *postCommitActionHandler) HandleWarnStaleSession(_ *session.State) error {
	// Not produced by EventGitCommit; no-op for exhaustiveness.
	return nil
}

// During rebase/cherry-pick/revert operations, phase transitions are skipped entirely.
//

// beforeCondense, when set, runs in PostCommit for the sessions about to be
// condensed into the commit's checkpoint, before any of them is. It runs
// outside every session lock and may change their state; it reports whether
// it did, and PostCommit then reads the sessions again. See SetBeforeCondense.
var beforeCondense func(ctx context.Context, sessions []*SessionState) bool

// settledSessions runs, for the sessions PostCommit is about to condense into
// cpID, the commit's checkpoint, what may change their state outside every
// session lock: the beforeCondense hook, and the wait for a post-commit that
// took its stamps before this one's take (at tookAt) to condense them
// (awaitEarlierCondensations). When either may have changed them, it reads
// the set again so commit claims see the change.
func (s *ManualCommitStrategy) settledSessions(ctx context.Context, worktreePath string, sessions []*SessionState, tookAt time.Time, cpID id.CheckpointID) []*SessionState {
	changed := beforeCondense != nil && beforeCondense(ctx, sessions)
	if !awaitEarlierCondensations(ctx, sessions, cpID, tookAt) && !changed {
		return sessions
	}
	if reloaded, err := s.findSessionsForCommitLinking(ctx, worktreePath); err == nil && len(reloaded) > 0 {
		return reloaded
	}
	return sessions
}

// SetBeforeCondense registers the hook PostCommit runs for the sessions it is
// about to condense (nil clears it). The cli registers the Codex child-ledger
// refresh here, so child task records are reconciled in exactly the set
// PostCommit stores.
func SetBeforeCondense(fn func(ctx context.Context, sessions []*SessionState) bool) {
	beforeCondense = fn
}

func (s *ManualCommitStrategy) PostCommit(ctx context.Context) error {
	ctx = withLegacyDivergedNotice(withGitDir(withCommitAncestry(ctx)))
	logCtx := logging.WithComponent(ctx, "checkpoint")

	_, openRepoSpan := perf.Start(ctx, "open_repository_and_head")
	repo, err := OpenRepository(ctx)
	if err != nil {
		openRepoSpan.RecordError(err)
		openRepoSpan.End()
		return nil
	}
	defer repo.Close()

	// Get HEAD commit to check for trailer
	head, err := repo.Head()
	if err != nil {
		openRepoSpan.RecordError(err)
		openRepoSpan.End()
		return nil
	}

	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		openRepoSpan.RecordError(err)
		openRepoSpan.End()
		return nil
	}

	// Condense into the trailer prepare stamped, never into an inherited one.
	// Only this commit's records are taken, in one step under their lock
	// (takeStampRecords), and their sessions entries released on return.
	records := takeStampRecords(ctx, commit)
	defer releaseStampedSessions(ctx, records.sessions)
	ids, moved, foldsIn := linkedTrailersOf(ctx, commit, records)
	checkpointID, targetPreexisting, found := s.condensationTarget(ctx, repo, ids, records.stamped)
	openRepoSpan.End()

	if !found {
		// No trailer — user removed it or it was never added (mid-turn commit).
		// Still update BaseCommit for active sessions so future commits can match.
		// A redo that stamped nothing (pure, or partial with no session's
		// other work) settles the held files the inherited checkpoints have.
		s.reconcileRedoneFiles(ctx, repo, commit, records.redone)
		s.postCommitUpdateBaseCommitOnly(ctx, head)
		return nil
	}
	if targetPreexisting {
		ctx = withPreexistingTarget(ctx, checkpointID)
	}
	if slices.Contains(moved, checkpointID) {
		ctx = withRecordedCommitLink(ctx, head.Hash().String())
	}
	ctx = withAgentStampOf(ctx, checkpointID, records.stamped, records.agentStamps)

	_, findSessionsSpan := perf.Start(ctx, "find_sessions_for_worktree")
	worktreePath, err := paths.WorktreeRoot(ctx)
	if err != nil {
		findSessionsSpan.RecordError(err)
		findSessionsSpan.End()
		return nil
	}

	// Union of worktree and identity matching — must resolve the same way
	// PrepareCommitMsg did, or the stamped trailer and the condensed session
	// diverge (a dangling trailer). So it keeps the sessions prepare recorded
	// for this trailer, however long the prompt or editor took in between,
	// its trust in the ones it stamped on their shape alone, and for an
	// existing target the session that owns it (ownsPreexistingTarget).
	stamp := records.sessions[checkpointID]
	if !targetPreexisting && s.postCommitCrossRepo(ctx, repo, commit, checkpointID, worktreePath, stamp.SessionIDs) {
		findSessionsSpan.End()
		// B's own active sessions did not make this commit, but HEAD moved
		// under them; keep their BaseCommit in step as the no-trailer path does.
		s.postCommitUpdateBaseCommitOnly(ctx, head)
		return nil
	}
	ctx = withTrustedSessions(withLinkedSessions(ctx, stamp.SessionIDs), stamp.TrustedSessionIDs)
	sessions, err := s.findSessionsForCommitLinking(ctx, worktreePath)
	findSessionsSpan.RecordError(err)
	findSessionsSpan.End()

	if err != nil || len(sessions) == 0 {
		logging.Warn(logCtx, "post-commit: no active sessions despite trailer",
			slog.String("strategy", "manual-commit"),
			slog.String("checkpoint_id", checkpointID.String()),
		)
		return nil
	}
	sessions = s.settledSessions(ctx, worktreePath, sessions, records.takenAt, checkpointID)
	provenance := newCommitProvenance(ctx, sessions)
	provenance.creditWithheld = foldsIn

	// Build transition context
	isRebase := isGitSequenceOperation(ctx)
	transitionCtx := session.TransitionContext{
		IsRebaseInProgress: isRebase,
	}

	if isRebase {
		logging.Debug(logCtx, "post-commit: rebase/sequence in progress, skipping phase transitions",
			slog.String("strategy", "manual-commit"),
		)
	}

	newHead := head.Hash().String()

	// Pre-resolve HEAD tree and parent tree once for the entire PostCommit.
	// These are immutable within this hook invocation and used by multiple
	// per-session functions (filesOverlapWithContent, filesWithRemainingAgentChanges).
	_, resolveTreesSpan := perf.Start(ctx, "resolve_commit_trees")
	headTree, parentTree := commitAndParentTrees(commit)

	committedFileSet := filesChangedInCommit(ctx, worktreePath, commit, headTree, parentTree)
	resolveTreesSpan.End()

	sessionsWithCommittedFiles := s.collectCommittedFileClaims(ctx, sessions, committedFileSet)

	// One emitter per commit: the prior-history git-log scan and the settings
	// load are commit-scoped, not session-scoped. Nothing resolves until a
	// session actually condenses, so a commit that condenses nothing costs
	// nothing. newHead pins the probe to this commit — HEAD may have moved by
	// the time it runs.
	condensedTelemetry := newCommitCondensedEmitter(worktreePath, newHead)

	trailerOwned := anySessionOwnsCheckpoint(sessions, checkpointID)
	overlapped := newOverlapLinks(checkpointID, stamp)

	// Stale ENDED sessions still holding pending work once this commit has
	// processed them, judged on the post-processing state: counting the
	// pre-loop snapshot would warn about sessions this commit just condensed.
	staleEnded := 0

	loopCtx, processSessionsLoop := perf.StartLoop(withCoauthorshipFetchDeadline(ctx, time.Now()), "process_sessions")
	for _, sess := range sessions {
		if sess.FullyCondensed && sess.Phase == session.PhaseEnded {
			overlapped.note(sess)
			continue
		}
		sessionID := sess.SessionID
		iterCtx, iterSpan := processSessionsLoop.Iteration(loopCtx)
		var newSkillEvents []agent.SkillEvent
		var condensedSignal *commitCondensedSignal
		entryOnly := sess.LinkedByWorktreeEntry
		mutErr := MutateSessionStateOnSaved(iterCtx, sessionID, func(state *SessionState) error {
			// Judged again under the lock: a home moved here is stored at its
			// new path, and a worktree re-added at the home's path commits
			// as a guest (one linked by identity; it can't match by path).
			switch followMovedHome(iterCtx, state, worktreePath) {
			case homeNotHere, homeReplaced:
				state.HomeNotHere = true
			case homeUnknown, homeHere, homeMovedHere:
			}
			// The same view of this worktree the linking set judged it by.
			leave, inView := enterWorktreeView(iterCtx, state, worktreePath)
			state.LinkedByWorktreeEntry = entryOnly
			var condensed bool
			newSkillEvents, condensedSignal, condensed = s.postCommitProcessSessionLocked(iterCtx, repo, state, &transitionCtx, checkpointID,
				head, commit, newHead, worktreePath, headTree, parentTree,
				committedFileSet, sessionsWithCommittedFiles, condensedTelemetry, provenance.origin(sessionID))
			state.LinkedByWorktreeEntry, state.HomeNotHere = false, false
			if inView {
				leave()
			}
			trailerOwned = trailerOwned || condensed
			overlapped.note(state)
			if IsCondensableEndedSession(state) {
				staleEnded++
			}
			return nil
		}, func() {
			EmitSkillInvocationTelemetry(iterCtx, newSkillEvents)
			condensedTelemetry.emit(iterCtx, condensedSignal)
		})
		if mutErr != nil && !errors.Is(mutErr, ErrStateNotFound) {
			logging.Warn(logCtx, "post-commit: session mutation failed",
				slog.String("session_id", sessionID),
				slog.String("error", mutErr.Error()))
		}
		iterSpan.End()
	}
	processSessionsLoop.End()

	overlapped.write(ctx, s, repo, newHead)
	logUnclaimedCheckpointTrailer(logCtx, checkpointID, sessions, trailerOwned, isRebase)

	if staleEnded >= staleEndedSessionWarnThreshold {
		warnStaleEndedSessions(ctx, staleEnded)
	}

	return nil
}

// anySessionOwnsCheckpoint reports whether any session already recorded cpID as
// its most recent condensation. Ownership is what makes an Entire-Checkpoint
// trailer resolvable, and it survives across commits: condenseAndUpdateState
// stores the ID in LastCheckpointID so a later amend can restore the same
// trailer. So a session owning cpID means the checkpoint exists, whether it was
// written by this commit or the one being amended.
//
// Read from the pre-loop session snapshot, so it still counts a session that
// PostCommit's loop skips as fully-condensed and ENDED — an amend whose owning
// session has since finished.
func anySessionOwnsCheckpoint(sessions []*SessionState, cpID id.CheckpointID) bool {
	for _, state := range sessions {
		if state.LastCheckpointID == cpID {
			return true
		}
	}
	return false
}

// logUnclaimedCheckpointTrailer records a commit whose Entire-Checkpoint
// trailer no session condensed into. The case worth catching is a
// trailer/condense divergence: PrepareCommitMsg stamped a session it judged
// eligible and PostCommit then declined to condense it, leaving `entire
// explain` on that commit resolving to nothing. Both halves individually look
// like routine skips, so the divergence is invisible without this line.
//
// Two cases reach "no session condensed" while the checkpoint exists, and both
// are excluded here: `claimed` covers amend, seeded from LastCheckpointID by
// the commit being amended; `isSequenceOp` covers cherry-pick, revert, and
// rebase replay, where the trailer rides along from a source commit whose
// session may not exist in this worktree at all.
//
// `claimed` must come from postCommitProcessSessionLocked's condensed result,
// never from its *commitCondensedSignal: newCommitCondensedSignal returns nil
// for an amend that re-condenses a checkpoint it already reported, so the
// telemetry signal is absent in exactly the case that must count as claimed.
//
// DEBUG, not WARN, because those are not all of them: `git merge --squash` and
// `git commit -C` copy a trailer out of an existing commit message without
// being sequencer operations, and PrepareCommitMsg deliberately never stamps a
// squash (see its source switch), so no local session owns the inherited ID
// and this cannot tell that from the real bug.
//
// Distinguishing those exactly would mean recording, at stamp time, that
// Entire minted this trailer for this commit. PrepareCommitMsg writes no
// session state at all today, so that adds a lock-taking write to a read-only
// hook on the latency-critical path — not worth it for a diagnostic. An
// authoritative check belongs in `entire doctor`, which can afford to ask the
// checkpoint store whether the ID resolves.
func logUnclaimedCheckpointTrailer(logCtx context.Context, checkpointID id.CheckpointID, sessions []*SessionState, claimed, isSequenceOp bool) {
	if claimed || isSequenceOp {
		return
	}
	phases := make([]string, 0, len(sessions))
	totalTaskRecords := 0
	for _, state := range sessions {
		phases = append(phases, string(state.Phase))
		totalTaskRecords += len(state.TaskRecords)
	}
	logging.Debug(logCtx, "post-commit: no session condensed into the commit's checkpoint trailer",
		slog.String("strategy", "manual-commit"),
		slog.String("checkpoint_id", checkpointID.String()),
		slog.Int("sessions", len(sessions)),
		slog.Any("session_phases", phases),
		slog.Int("task_records", totalTaskRecords),
	)
}

// liveTaskFilesInCommit reports whether any of state's in-flight task records
// modified a committed file, per the subagent's own transcript. A running
// subagent's edits reach FilesTouched only at completion, so this is the only
// evidence that a record-bearing IDLE session co-authored a commit another
// session also claims. Each record's transcript is resolved the way
// materializeTaskRecords resolves it: the declared path, then the agent-layout
// fallback. A record with neither (OpenCode's, until its stop hook runs) is
// asked of the agent itself (agent.LiveSubagentFileReporter), within the
// commit's co-authorship fetch budget; a report that fails or runs out of
// budget is no evidence.
func (s *ManualCommitStrategy) liveTaskFilesInCommit(ctx context.Context, state *SessionState, committedFileSet map[string]struct{}) bool {
	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		return false
	}
	return liveTaskFilesInCommitFor(ctx, ag, state, committedFileSet)
}

func liveTaskFilesInCommitFor(ctx context.Context, ag agent.Agent, state *SessionState, committedFileSet map[string]struct{}) bool {
	analyzer, hasAnalyzer := agent.AsTranscriptAnalyzer(ag)
	reporter, hasReporter := agent.AsLiveSubagentFileReporter(ag)
	if !hasAnalyzer && !hasReporter {
		return false
	}
	for _, record := range state.LiveTaskRecords() {
		if record.AgentID == "" || validation.ValidateAgentID(record.AgentID) != nil ||
			validation.ValidateToolUseID(record.ToolUseID) != nil {
			continue
		}
		files, found := liveTaskTranscriptFiles(ctx, analyzer, state, record)
		if !found && hasReporter {
			var reportErr error
			files, reportErr = agent.LiveSubagentModifiedFiles(ctx, reporter, record.AgentID, record.ToolUseID, record.StartedAt)
			if reportErr != nil {
				logging.Debug(logging.WithComponent(ctx, "checkpoint"), "post-commit: no live subagent report for the co-authorship check",
					slog.String("session_id", state.SessionID),
					slog.String("tool_use_id", record.ToolUseID),
					slog.String("error", reportErr.Error()))
				continue
			}
		}
		for _, f := range normalizeTranscriptFilePaths(ctx, state, files) {
			if _, committed := committedFileSet[f]; committed {
				return true
			}
		}
	}
	return false
}

// liveTaskTranscriptFiles returns the files a live record's transcript on
// disk names, and whether one was found.
func liveTaskTranscriptFiles(ctx context.Context, analyzer agent.TranscriptAnalyzer, state *SessionState, record session.TaskRecord) ([]string, bool) {
	if analyzer == nil {
		return nil, false
	}
	for _, transcriptPath := range []string{record.DeclaredTranscriptPath, resolveTaskTranscriptPath(state, record.AgentID)} {
		if transcriptPath == "" || !fileExists(transcriptPath) {
			continue
		}
		files, _, extractErr := analyzer.ExtractModifiedFilesFromOffset(ctx, transcriptPath, 0)
		if extractErr != nil {
			continue
		}
		return files, true
	}
	return nil, false
}

// collectCommittedFileClaims counts sessions whose tracked files overlap with
// committed files. When no persisted FilesTouched claims the
// commit, it falls back to hasLiveTranscriptClaimant; the read-only gate only asks
// whether any claimant exists, so that fallback reports at most one.
func (s *ManualCommitStrategy) collectCommittedFileClaims(ctx context.Context, sessions []*SessionState, committedFileSet map[string]struct{}) int {
	claimants := 0
	for _, state := range sessions {
		if state.FullyCondensed && state.Phase == session.PhaseEnded {
			continue
		}
		for _, f := range state.FilesTouched {
			if _, ok := committedFileSet[f]; ok {
				claimants++
				break // count each session at most once
			}
		}
	}
	if claimants == 0 && s.hasLiveTranscriptClaimant(ctx, sessions, committedFileSet) {
		claimants = 1
	}
	return claimants
}

// hasLiveTranscriptClaimant reports whether any session whose claim on the
// commit exists only in its live transcript modified a committed file. Two
// kinds have such a claim: an ACTIVE session committing mid-turn, which has
// not run SaveStep yet, so its persisted FilesTouched is empty or left over
// from an earlier turn; and an IDLE session with no persisted files whose new
// work no turn end recorded (liveTranscriptCheckApplies) and whose transcript
// grew since, which PrepareCommitMsg linked on those edits when the commit is
// at its home (transcriptEditsApplyHere). Without this check, the read-only
// gate in shouldCondenseWithOverlapCheck sees no claimant and lets a file-less
// session (a reviewer running a background subagent) condense into the commit.
// Callers invoke it only when persisted FilesTouched found no claimant, so an
// ordinary commit pays no transcript parse, and it stops at the first claimant
// because each scan can reread a large transcript.
func (s *ManualCommitStrategy) hasLiveTranscriptClaimant(ctx context.Context, sessions []*SessionState, committedFileSet map[string]struct{}) bool {
	for _, state := range sessions {
		// The IDLE session must also have new transcript work, as
		// sessionHasNewContentFromLiveTranscript requires: a Claude Code
		// subagent's edits are read from its whole transcript, so without it
		// edits a checkpoint already holds would claim the commit.
		idleTranscriptOnly := state.Phase == session.PhaseIdle && len(state.FilesTouched) == 0 &&
			liveTranscriptCheckApplies(ctx, state) && transcriptEditsApplyHere(ctx, state) &&
			s.hasNewTranscriptWork(ctx, state)
		if !state.Phase.IsActive() && !idleTranscriptOnly {
			continue
		}
		prepareTranscriptForState(ctx, state)
		for _, f := range s.extractModifiedFilesFromLiveTranscript(ctx, state, uncheckpointedTranscriptStart(state)) {
			if _, ok := committedFileSet[f]; ok {
				return true
			}
		}
	}
	return false
}

// postCommitHasNewContent reports whether state has new content for the
// commit (needed for TransitionContext and condensation). Fail-open: if the
// content check errors, it assumes new content exists so we don't silently
// skip data that should have been condensed.
//
// For ACTIVE sessions: the commit has a checkpoint trailer (verified by the
// caller), meaning PrepareCommitMsg already determined this commit is
// session-related. The trailer is only added when either:
//   - No TTY (agent/subagent committing) — added unconditionally
//   - TTY (human committing) — added after content detection confirmed agent work
//
// In both cases, PrepareCommitMsg already validated this commit. We trust
// that decision here. Transcript-based re-validation is unreliable because
// subagent transcripts may not be available yet (subagent still running).
func (s *ManualCommitStrategy) postCommitHasNewContent(ctx context.Context, repo *git.Repository, state *SessionState, committedFileSet map[string]struct{}) bool {
	if state.Phase.IsActive() {
		return true
	}
	// Only an IDLE session can condense on its transcript's edits; an ENDED
	// one without persisted files takes the discard action, and counting those
	// edits as new content would keep it from ever being marked FullyCondensed.
	var opts contentCheckOpts
	if state.Phase == session.PhaseIdle {
		opts.committedFiles = committedFileSet
	}
	hasNew, err := s.sessionHasNewContent(ctx, repo, state, opts)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "checkpoint"), "post-commit: error checking session content, assuming new content",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()),
		)
		return true
	}
	return hasNew
}

// postCommitFilesTouchedBefore saves FilesTouched BEFORE TransitionAndLog —
// the handler's condensation clears it, but the original list is needed for
// carry-forward computation. Only ACTIVE sessions fall back to transcript
// extraction, and an IDLE one whose new work no turn end recorded:
// sessionHasNewContent judged that one by its live transcript, as
// PrepareCommitMsg did, so its overlap must come from the same edits. Other
// IDLE/ENDED sessions have FilesTouched already populated by
// SaveStep/mergeFilesTouched; an ENDED session without them takes the discard
// action and condenses nothing.
func (s *ManualCommitStrategy) postCommitFilesTouchedBefore(ctx context.Context, state *SessionState, foreign bool) []string {
	switch {
	case state.Phase.IsActive() && foreign:
		return s.filesTouchedWithLiveTranscript(ctx, state)
	case state.Phase.IsActive():
		return s.resolveFilesTouched(ctx, state)
	case len(state.FilesTouched) > 0:
		return slices.Clone(state.FilesTouched)
	case state.Phase == session.PhaseIdle && liveTranscriptCheckApplies(ctx, state) && transcriptEditsApplyHere(ctx, state):
		return s.filesTouchedWithLiveTranscript(ctx, state)
	}
	return nil
}

// postCommitProcessSessionLocked handles a single session within the PostCommit loop.
// Pre-resolved git objects (headTree, parentTree) are shared across all sessions.
//
// The third result reports whether this session condensed into checkpointID.
// It is distinct from the second (the telemetry signal, which is nil for an
// amend re-condensing an already-reported checkpoint) and cannot be inferred
// from state afterwards: carry-forward on a partial commit clears
// LastCheckpointID that condenseAndUpdateState had just set, so the post-loop
// state of a successful partial condensation is indistinguishable from never
// having condensed.
//
// MUST be called from inside MutateSessionState. Mutations to state are persisted
// by the caller's outer save — calling this function standalone silently loses
// every field change (StepCount, FilesTouched, CheckpointTranscriptStart, …).
func (s *ManualCommitStrategy) postCommitProcessSessionLocked(
	ctx context.Context,
	repo *git.Repository,
	state *SessionState,
	transitionCtx *session.TransitionContext,
	checkpointID id.CheckpointID,
	head *plumbing.Reference,
	commit *object.Commit,
	newHead string,
	repoDir string,
	headTree, parentTree *object.Tree,
	committedFileSet map[string]struct{},
	sessionsWithCommittedFiles int,
	condensedTelemetry *commitCondensedEmitter,
	origin commitOrigin,
) (newSkillEvents []agent.SkillEvent, condensedSignal *commitCondensedSignal, condensed bool) {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	if state.LinkedByWorktreeEntry && !overlapsFiles(state.FilesTouched, committedFileSet) {
		// Linked only by its record of this worktree, and the commit holds
		// none of those files: not this session's commit.
		return newSkillEvents, condensedSignal, false
	}
	reservedCheckpointID := state.PendingCondensationID()
	if reservedCheckpointID != id.EmptyCheckpointID && reservedCheckpointID != checkpointID {
		logging.Warn(logCtx, "post-commit: preserving interrupted condensation with a different checkpoint ID",
			slog.String("session_id", state.SessionID),
			slog.String("reserved_checkpoint_id", reservedCheckpointID.String()),
			slog.String("commit_checkpoint_id", checkpointID.String()))
		return newSkillEvents, condensedSignal, false
	}

	_, checkContentSpan := perf.Start(ctx, "check_session_content")
	foreign := origin == originForeign
	// Prepare stamped this trailer for the session on its shape alone (see
	// trustedSessionIDs). For a commit no session's tracked files claim, that
	// trust is all that resolves the trailer, so the session's content is
	// taken as prepare found it, as for an ACTIVE session, even after a
	// read-only turn has ended. A claimed commit is the claimant's, as the
	// read-only gate decides while a subagent still runs, and the session's
	// own files, its subagent's among them, must overlap the commit. An ENDED
	// session's work belongs to its own final condensation.
	trusted := !foreign && state.Phase != session.PhaseEnded && sessionsWithCommittedFiles == 0 &&
		slices.Contains(trustedSessions(ctx), state.SessionID)
	hasNew := trusted || s.postCommitHasNewContent(ctx, repo, state, committedFileSet)
	transitionCtx.HasFilesTouched = len(state.FilesTouched) > 0
	filesTouchedBefore := s.postCommitFilesTouchedBefore(ctx, state, foreign)
	// Like FilesTouched, the recorded hashes are cleared by condensation but
	// needed afterwards for the carry-forward decision.
	touchedFileHashesBefore := maps.Clone(state.TouchedFileHashes)
	checkContentSpan.End()

	logging.Debug(logCtx, "post-commit: carry-forward prep",
		slog.String("session_id", state.SessionID),
		slog.Bool("is_active", state.Phase.IsActive()),
		slog.String("transcript_path", state.TranscriptPath),
		slog.Int("files_touched_before", len(filesTouchedBefore)),
		slog.Any("files", filesTouchedBefore),
	)

	var agentCommitFiles map[string]struct{}
	if isAgentOwnCommit(origin, state, commit, transitionCtx.IsRebaseInProgress) {
		agentCommitFiles = wholeCommitCreditFiles(ctx, repoDir, commit, committedFileSet, func() []string {
			return s.checkpointSessionFiles(ctx, repo, checkpointID, state.SessionID)
		})
	}

	// Run the state machine transition with handler for strategy-specific actions.
	_, transitionAndCondenseSpan := perf.Start(ctx, "transition_and_condense")
	handler := &postCommitActionHandler{
		s:                          s,
		ctx:                        ctx,
		repo:                       repo,
		checkpointID:               checkpointID,
		head:                       head,
		commit:                     commit,
		newHead:                    newHead,
		repoDir:                    repoDir,
		committedFileSet:           committedFileSet,
		hasNew:                     hasNew,
		filesTouchedBefore:         filesTouchedBefore,
		touchedFileHashes:          touchedFileHashesBefore,
		headTree:                   headTree,
		parentTree:                 parentTree,
		sessionsWithCommittedFiles: sessionsWithCommittedFiles,
		// Memoized: the gate can be consulted more than once per session, and
		// each consultation may export a running subagent.
		liveTaskClaimsCommit: sync.OnceValue(func() bool {
			return s.liveTaskFilesInCommit(withLiveTaskFetchDeadline(ctx), state, committedFileSet)
		}),
		condensedTelemetry: condensedTelemetry,
		foreign:            foreign,
		agentCommitFiles:   agentCommitFiles,
		trustedByPrepare:   trusted,
	}

	if err := TransitionAndLog(ctx, state, session.EventGitCommit, *transitionCtx, handler); err != nil {
		logging.Warn(logCtx, "post-commit action handler error",
			slog.String("error", err.Error()))
	}
	transitionAndCondenseSpan.End()

	// Record checkpoint ID for ACTIVE sessions so HandleTurnEnd can finalize
	// with full transcript. IDLE/ENDED sessions already have complete transcripts.
	// NOTE: This check runs AFTER TransitionAndLog updated the phase. It relies on
	// ACTIVE + GitCommit → ACTIVE (phase stays ACTIVE). If that state machine
	// transition ever changed, this guard would silently stop recording IDs.
	if handler.condensed && state.Phase.IsActive() {
		state.TurnCheckpointIDs = append(state.TurnCheckpointIDs, checkpointID.String())
	}

	// Carry forward remaining uncommitted files so the next commit gets its
	// own checkpoint ID. This applies to ALL phases — if a user splits their
	// commit across two `git commit` invocations, each gets a 1:1 checkpoint.
	// Uses content-aware comparison: if user did `git add -p` and committed
	// partial changes, the file still has remaining agent changes to carry forward.
	// Guest-linked sessions are excluded: the remaining-files decision compares
	// THIS worktree's files with hashes recorded in the home worktree, and
	// would rewrite the home worktree's pending files with foreign data (see
	// condenseAndUpdateState).
	_, carryForwardSpan := perf.Start(ctx, "carry_forward_files")
	if handler.condensed && committedAtHome(repoDir, state) {
		remainingFiles := filesWithRemainingAgentChanges(ctx, repo, touchedFileHashesBefore, commit, filesTouchedBefore, committedFileSet, overlapOpts{
			headTree: headTree,
		})
		state.FilesTouched = remainingFiles
		state.TouchedFileHashes = touchedFileHashesBefore
		pruneTouchedFileHashes(state)
		logging.Debug(logCtx, "post-commit: carry-forward decision (content-aware)",
			slog.String("session_id", state.SessionID),
			slog.Int("files_touched_before", len(filesTouchedBefore)),
			slog.Int("committed_files", len(committedFileSet)),
			slog.Int("remaining_files", len(remainingFiles)),
			slog.Any("remaining", remainingFiles),
			slog.Any("committed_files", committedFileSet),
		)
		// Files still waiting here or in another worktree keep the session
		// pending and the next checkpoint self-contained.
		if state.HasPendingFiles() {
			carryForwardRemainingFiles(logCtx, state)
		}

		// Release the staged prompt.txt and full.jsonl only when ALL files are
		// committed. If carry-forward files remain they must persist, so the
		// next condensation (triggered by the next commit) can still read them.
		// Released through the root the condensation read them from.
		if !state.HasPendingFiles() {
			clearStagedFilesIn(ctx, handler.storedRoot, state.SessionID, state.WorktreePath)
		}
	}
	carryForwardSpan.End()

	// Mark ENDED sessions as fully condensed when there's nothing left to do.
	// Either we just condensed (no carry-forward remains) or there was never any
	// new content. PostCommit will skip these on future commits; they persist only
	// for LastCheckpointID (amend trailer restoration).
	if state.Phase == session.PhaseEnded && !state.HasPendingFiles() && (handler.condensed || !hasNew) {
		state.FullyCondensed = true
	}

	// Pin a review session to the single checkpoint it was just condensed into.
	// A review is a read-only one-shot: it touches no files, so it never accrues
	// pending files and the FullyCondensed branch above never fires for
	// it. Left active, it stays in this worktree's session set and gets
	// re-condensed into every subsequent commit — which is how one review ends
	// up attributed to many unrelated checkpoints (its prompt rendering once per
	// checkpoint on the session page). Once condensed, its transcript is captured
	// and it has nothing further to contribute, so mark it terminal here. Gated
	// on handler.condensed so it only fires after the review actually landed in a
	// checkpoint — a review skipped by the read-only gate is never written to a
	// checkpoint and stays eligible to attach to a later one.
	if state.Kind.IsReview() && handler.condensed {
		if state.EndedAt == nil {
			endedAt := time.Now().UTC()
			state.EndedAt = &endedAt
		}
		state.Phase = session.PhaseEnded
		state.FullyCondensed = true
	}

	// State is saved by the outer MutateSessionState in PostCommit.

	return handler.newSkillEvents, handler.condensedSignal, handler.condensed
}

// advanceWindowAfterCondense moves the session's checkpoint window past what
// the condensation stored. A checkpoint the agent-commit fast path stamped for
// this session but wrote without a transcript (agentStampedFor) stored none of
// it, so the window stays put and the next checkpoint covers that transcript,
// rather than restarting at 0 and re-covering earlier checkpoints.
func advanceWindowAfterCondense(ctx context.Context, state *SessionState, result *CondenseResult) {
	if result.TotalTranscriptLines == 0 && agentStampedFor(ctx, result.CheckpointID, state.SessionID) {
		return
	}
	state.AdvanceCheckpointWindow(result.TotalTranscriptLines)
}

// condenseAndUpdateState runs condensation for a session and updates state afterward.
// Returns whether condensation succeeded, plus the skill events it appended to
// session state (for telemetry after the surrounding session gate releases).
func (s *ManualCommitStrategy) condenseAndUpdateState(
	ctx context.Context,
	repo *git.Repository,
	checkpointID id.CheckpointID,
	state *SessionState,
	head *plumbing.Reference,
	committedFiles map[string]struct{},
	opts condenseOpts,
) (condensed bool, newSkillEvents []agent.SkillEvent, condensedSignal *commitCondensedSignal) {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	if stampedByAnotherCommit(ctx, checkpointID, state) {
		logging.Warn(logCtx, "refusing to condense into a checkpoint this session did not stamp",
			slog.String("session_id", state.SessionID),
			slog.String("checkpoint_id", checkpointID.String()))
		return false, nil, nil
	}
	result, err := s.CondenseSession(ctx, repo, checkpointID, state, committedFiles, opts)
	if err != nil {
		logging.Warn(logCtx, "condensation failed",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()),
		)
		if errors.Is(err, checkpoint.ErrLegacyCheckpointDiverged) {
			// The work stays pending, so the next commit's checkpoint takes
			// it; this commit keeps a trailer for a checkpoint without it.
			noticeLegacyDiverged(ctx, checkpointID)
		}
		return false, nil, nil
	}

	if result.Skipped {
		logging.Debug(logCtx, "condensation skipped, session state unchanged",
			slog.String("session_id", state.SessionID),
			slog.String("checkpoint_id", checkpointID.String()),
		)
		return false, nil, nil
	}

	// Snapshot the content-free adoption signal now (cheap, I/O-free); the
	// PostCommit loop emits it after this session's gate releases, alongside
	// the skill events — settings load, git-log probe, and detached spawn
	// must not extend the lock hold.
	//
	// Snapshotted before the guest-worktree branch below: a guest-linked
	// commit is still a commit — the transcript was condensed and the trailer
	// stamped — so the payload describes something real, and skipping it would
	// under-count exactly the cross-worktree sessions.
	condensedSignal = newCommitCondensedSignal(state, result, committedFiles)

	// Guest-linked commit (identity-matched from a sibling worktree): the
	// transcript is condensed and the trailer stamped, but every mutation of
	// worktree-coupled state below is skipped. The session's BaseCommit
	// tracks the HEAD of ITS worktree, which this commit did not move. The
	// pending files and their recorded hashes must survive too: clearing them
	// (or letting the caller recompute them via carry-forward, which compares
	// files in the current — wrong — worktree) would replace the home
	// worktree's in-flight state with the committing worktree's files.
	isHome := committedAtHome(opts.repoDir, state)
	if !isHome {
		state.LastCheckpointID = result.CheckpointID
		pendingStepCount := state.StepCount
		resetCheckpointWindow(state)
		// The checkpoint window was consumed, but the home worktree's pending
		// work was not. Keep its existing SaveStep count, which keeps the
		// session pending (State.HasPendingWork) until a home commit consumes it.
		state.StepCount = pendingStepCount
		advanceWindowAfterCondense(ctx, state, result)
		state.CheckpointTranscriptSize = result.TranscriptSizeBaseline
		logging.Info(logCtx, "session guest-condensed from a sibling worktree; home worktree state untouched",
			slog.String("strategy", "manual-commit"),
			slog.String("session_id", state.SessionID),
			slog.String("checkpoint_id", result.CheckpointID.String()),
			slog.String("home_worktree", state.WorktreePath),
		)
		return true, result.NewSkillEvents, condensedSignal
	}

	// Update session state for the new base commit
	newHead := head.Hash().String()
	state.BaseCommit = newHead
	resetCheckpointWindow(state)
	advanceWindowAfterCondense(ctx, state, result)
	state.CheckpointTranscriptSize = result.TranscriptSizeBaseline
	state.FilesTouched = nil
	state.TouchedFileHashes = nil

	// NOTE: filesystem prompt.txt is NOT cleared here. The caller (PostCommit handler)
	// decides whether to clear it based on carry-forward: if remaining files exist,
	// the prompt must persist so the next condensation can read it.

	// Save checkpoint ID so subsequent commits can reuse it (e.g., amend restores trailer).
	state.LastCheckpointID = result.CheckpointID

	logging.Info(logCtx, "session condensed",
		slog.String("strategy", "manual-commit"),
		slog.String("session_id", state.SessionID),
		slog.String("checkpoint_id", result.CheckpointID.String()),
		slog.Int("checkpoints_condensed", result.CheckpointsCount),
		slog.Int("transcript_lines", result.TotalTranscriptLines),
	)

	return true, result.NewSkillEvents, condensedSignal
}

// updateBaseCommitIfChanged updates BaseCommit to newHead if it changed.
// Only updates ACTIVE sessions. IDLE/ENDED sessions should NOT have their
// BaseCommit updated, as this would cause them to be incorrectly associated
// with a new base commit and potentially condensed on future commits.
func (s *ManualCommitStrategy) updateBaseCommitIfChanged(ctx context.Context, state *SessionState, newHead, worktreePath string) {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	// Only update ACTIVE sessions. IDLE/ENDED sessions are kept around for
	// LastCheckpointID reuse and should not be advanced to HEAD.
	if !state.Phase.IsActive() {
		logging.Debug(logCtx, "post-commit: updateBaseCommitIfChanged skipped non-active session",
			slog.String("session_id", state.SessionID),
			slog.String("phase", string(state.Phase)),
		)
		return
	}
	// Guest-linked sessions (identity-matched from a sibling worktree) keep
	// their BaseCommit on their home worktree's HEAD — see
	// condenseAndUpdateState for the rationale.
	if !committedAtHome(worktreePath, state) {
		return
	}
	if state.BaseCommit != newHead {
		state.BaseCommit = newHead
		logging.Debug(logCtx, "post-commit: updated BaseCommit",
			slog.String("session_id", state.SessionID),
			slog.String("new_head", truncateHash(newHead)),
		)
	}
}

// postCommitUpdateBaseCommitOnly updates BaseCommit for all sessions on the current
// worktree when a commit has no Entire-Checkpoint trailer. This prevents BaseCommit
// from going stale, which would cause future PrepareCommitMsg calls to skip the
// session (BaseCommit != currentHeadHash filter).
//
// Unlike the full PostCommit flow, this does NOT fire EventGitCommit or trigger
// condensation — it only keeps BaseCommit in sync with HEAD.
func (s *ManualCommitStrategy) postCommitUpdateBaseCommitOnly(ctx context.Context, head *plumbing.Reference) {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	worktreePath, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return // Silent failure — hooks must be resilient
	}

	// Exact matches only: this path rewrites BaseCommit, which must track the
	// HEAD of the session's own worktree. A trailer-less commit here says
	// nothing about HEAD movement in a sibling worktree, so a
	// fallback-matched session's base must not follow it.
	sessions, err := s.findExactSessionsForWorktree(ctx, worktreePath)
	if err != nil || len(sessions) == 0 {
		return
	}

	newHead := head.Hash().String()
	for _, sess := range sessions {
		if !sess.Phase.IsActive() || sess.BaseCommit == newHead {
			continue
		}
		sessionID := sess.SessionID
		oldBase := sess.BaseCommit
		mutErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
			if !state.Phase.IsActive() || state.BaseCommit == newHead {
				return ErrMutationSkip
			}
			// Judged again under the lock, as the post-commit loop does.
			switch followMovedHome(ctx, state, worktreePath) {
			case homeNotHere, homeReplaced:
				return ErrMutationSkip
			case homeUnknown, homeHere, homeMovedHere:
			}
			logging.Debug(logCtx, "post-commit (no trailer): updating BaseCommit",
				slog.String("session_id", state.SessionID),
				slog.String("old_base", truncateHash(oldBase)),
				slog.String("new_head", truncateHash(newHead)),
			)
			state.BaseCommit = newHead
			return nil
		})
		if mutErr != nil && !errors.Is(mutErr, ErrStateNotFound) {
			logging.Warn(logCtx, "failed to update session state",
				slog.String("session_id", sessionID),
				slog.String("error", mutErr.Error()))
		}
	}
}

// truncateHash safely truncates a git hash to 7 chars for logging.
func truncateHash(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	return h
}

// filterSessionsWithNewContent returns the sessions this commit may claim a
// trailer for: those with new content beyond what was already condensed, minus
// those whose only new content is a task record idleWithLiveTaskRecord declines
// (stale, completed, or in the wrong phase). Such a record is not stranded — its
// transcript-so-far is materialized by the session's final condensation at
// endSessionNow, and by any later commit that does stamp a trailer — but it
// must not mint an Entire-Checkpoint the commit's own condensation then
// declines to write. Note the record is NOT rescued by this commit's own
// PostCommit: withholding the trailer means PostCommit returns at its
// no-trailer early exit before reaching any session.
// Computes the staged files list once and reuses it across all sessions to avoid
// redundant `git diff --cached` calls (previously called up to 3 times per session).
// Staged paths a redo's inherited checkpoints already hold count as no
// session's new work: the overlap check then sees only the redo's other staged
// paths, from the same rename-free view of the commit index the redo compared
// (a rename-detecting list would report a deletion paired with a held file
// as that file alone). The caller returns before this for a commit that
// stages nothing else.
//
// A session in provenance's foreign set must show staged-file overlap: its
// task records and transcript growth are not evidence about a commit its
// agent did not make, though a running subagent that wrote a staged file is.
func (s *ManualCommitStrategy) filterSessionsWithNewContent(ctx context.Context, repo *git.Repository, sessions []*SessionState, redone redo, provenance commitProvenance) []*SessionState {
	logCtx := logging.WithComponent(ctx, "manual-commit")
	// A running subagent's evidence can mean an agent export per live task
	// record; they share the commit's co-authorship deadline so a slow or hung
	// export cannot hold up the user's git commit.
	ctx = ensureCoauthorshipFetchDeadline(ctx, time.Now())
	var result []*SessionState

	// Compute staged files once for all sessions.
	// On error, pass nil — sessionHasNewContent treats nil stagedFiles as
	// "unavailable" and skips overlap checks, falling through to other heuristics.
	var stagedFiles []string
	if len(redone.paths) > 0 {
		stagedFiles = redone.others
	} else {
		var err error
		stagedFiles, err = getStagedFiles(ctx)
		if err != nil {
			logging.Debug(logCtx,
				"filterSessionsWithNewContent: getStagedFiles failed, skipping overlap checks",
				slog.String("error", err.Error()),
			)
			stagedFiles = nil
		}
	}

	for _, state := range sessions {
		// Skip fully-condensed ended sessions — no new content possible.
		if state.FullyCondensed && state.Phase == session.PhaseEnded {
			logging.Debug(logCtx, "filterSessionsWithNewContent: skipping fully-condensed ended session",
				slog.String("session_id", state.SessionID),
			)
			continue
		}
		checked := state
		if provenance.isForeign(state.SessionID) {
			if len(stagedFiles) == 0 {
				continue
			}
			// A running subagent's edit is staged-file overlap, as in
			// post-commit's shouldCondenseWithOverlapCheck.
			if hasFreshLiveTaskRecord(state, time.Now()) && s.liveTaskFilesInCommit(withLiveTaskFetchDeadline(ctx), state, fileSet(stagedFiles)) {
				result = append(result, state)
				continue
			}
			withoutRecords := *state
			withoutRecords.TaskRecords = nil
			if state.Phase.IsActive() {
				withoutRecords.FilesTouched = s.filesTouchedWithLiveTranscript(ctx, state)
			}
			checked = &withoutRecords
		}
		hasNew, err := s.sessionHasNewContent(ctx, repo, checked, contentCheckOpts{stagedFiles: stagedFiles})
		if err != nil {
			logging.Debug(logCtx, "filterSessionsWithNewContent: error checking session, skipping it",
				slog.String("session_id", state.SessionID),
				slog.String("error", err.Error()),
			)
			continue
		}
		if !hasNew {
			logging.Debug(logCtx, "filterSessionsWithNewContent: session has no new content",
				slog.String("session_id", state.SessionID),
				slog.String("phase", string(state.Phase)),
				slog.Int("files_touched", len(state.FilesTouched)),
			)
			continue
		}
		if state.LinkedByWorktreeEntry && !overlapsFiles(state.FilesTouched, fileSet(stagedFiles)) {
			logging.Debug(logCtx, "filterSessionsWithNewContent: linked by its record of this worktree, but none of those files is staged",
				slog.String("session_id", state.SessionID),
			)
			continue
		}
		if s.staleRecordIsOnlyContent(ctx, repo, state, stagedFiles) {
			logging.Debug(logCtx, "filterSessionsWithNewContent: session's only content is a stale task record, not stamping a trailer",
				slog.String("session_id", state.SessionID),
				slog.String("phase", string(state.Phase)),
				slog.Int("task_records", len(state.TaskRecords)),
			)
			continue
		}
		result = append(result, state)
	}

	return result
}

// staleRecordIsOnlyContent reports whether the sole reason state has new
// content is a task record idleWithLiveTaskRecord declines. The re-check runs
// against a copy with the records removed, so a session that also grew a
// transcript, tracked files, or steps is never excluded; it is reached only for
// the rare record-bearing session that already failed the freshness bound, so
// the common path pays nothing. Errors fail open toward stamping.
func (s *ManualCommitStrategy) staleRecordIsOnlyContent(ctx context.Context, repo *git.Repository, state *SessionState, stagedFiles []string) bool {
	if !state.HasTaskContent() ||
		(state.Phase.IsActive() && isRecentInteraction(state.LastInteractionTime)) ||
		idleWithLiveTaskRecord(state, time.Now()) {
		return false
	}
	withoutRecords := *state
	withoutRecords.TaskRecords = nil
	hasOther, err := s.sessionHasNewContent(ctx, repo, &withoutRecords, contentCheckOpts{stagedFiles: stagedFiles})
	return err == nil && !hasOther
}

// contentCheckOpts holds pre-computed values for sessionHasNewContent to avoid
// redundant work across multiple sessions in a single hook invocation.
type contentCheckOpts struct {
	// stagedFiles is the pre-computed list of staged files (from getStagedFiles).
	// nil means staged files are unavailable (error or PostCommit context where
	// files are already committed) — callers skip overlap checks and fall through
	// to other heuristics (e.g., transcript growth).
	// Non-nil empty means successfully resolved but no files are staged.
	stagedFiles []string
	// committedFiles is PostCommit's stand-in for stagedFiles in the
	// live-transcript check: the files the commit changed. Without it that
	// check finds no overlap after the commit, declining a session
	// PrepareCommitMsg linked on the same transcript.
	committedFiles map[string]struct{}
}

// commitFiles is the set the live-transcript check overlaps with: the commit's
// files when PostCommit supplied them, otherwise the staged files.
func (o contentCheckOpts) commitFiles() map[string]struct{} {
	if o.committedFiles != nil {
		return o.committedFiles
	}
	return fileSet(o.stagedFiles)
}

// liveTranscriptCheckApplies reports whether sessionHasNewContent judges a
// session by its live transcript's edits: no turn end has recorded a step
// since the last checkpoint, or one did but left neither files nor a stored
// transcript. PrepareCommitMsg links such a session on those edits, so
// PostCommit must take an IDLE one's condensation overlap, and its claim on the
// commit, from the same edits.
func liveTranscriptCheckApplies(ctx context.Context, state *SessionState) bool {
	if state.StepCount == 0 {
		return true
	}
	if len(state.FilesTouched) > 0 {
		return false
	}
	_, hasTranscriptFile := storedTranscriptSize(ctx, state)
	return !hasTranscriptFile
}

// transcriptEditsApplyHere reports whether the live transcript's edits can
// describe a commit in the hook's worktree: they are made relative to the
// session's home, so in any other worktree they match only files that happen
// to share a name (ENT-3537's stacked worktrees). A state with no recorded
// home is judged wherever it is asked about, as before homes were recorded.
func transcriptEditsApplyHere(ctx context.Context, state *SessionState) bool {
	if state.WorktreePath == "" {
		return true
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return false
	}
	return committedAtHome(root, state)
}

// sessionHasNewContent checks if a session has new transcript content
// beyond what was already condensed.
// The opts parameter provides pre-computed values to avoid redundant work.
func (s *ManualCommitStrategy) sessionHasNewContent(ctx context.Context, repo *git.Repository, state *SessionState, opts contentCheckOpts) (bool, error) {
	logCtx := logging.WithComponent(ctx, "manual-commit")

	// Task records are pending checkpoint content that registers on neither turn-end steps nor transcript growth.
	if state.HasTaskContent() {
		logging.Debug(logCtx, "sessionHasNewContent: session has task records",
			slog.String("session_id", state.SessionID),
			slog.Int("task_records", len(state.TaskRecords)),
		)
		return true, nil
	}

	// No turn-end step since the last condensation, or no record a turn end
	// left behind: any new work lives only in the live transcript.
	if liveTranscriptCheckApplies(ctx, state) {
		logging.Debug(logCtx, "sessionHasNewContent: no turn-end record, checking live transcript",
			slog.String("session_id", state.SessionID),
			slog.Int("step_count", state.StepCount),
		)
		// An ACTIVE session's mid-turn edits keep their existing handling.
		if !state.Phase.IsActive() && !transcriptEditsApplyHere(ctx, state) {
			logging.Debug(logCtx, "sessionHasNewContent: live transcript edits are relative to another worktree",
				slog.String("session_id", state.SessionID),
			)
			return false, nil
		}
		return s.sessionHasNewContentFromLiveTranscript(ctx, state, opts.commitFiles())
	}

	// Use the size of the stored turn-end transcript (sanitized, written by
	// every Stop) for a fast growth check, rather than reading the content
	// (potentially tens of MB) just to count lines. That size is in the same
	// coordinate as CheckpointTranscriptSize; see storedTranscriptSize.
	transcriptBlobSize, hasTranscriptFile := storedTranscriptSize(ctx, state)

	// No stored transcript (e.g. released after a condensation that left
	// carry-forward files): liveTranscriptCheckApplies has already taken the
	// session without FilesTouched, so these are carry-forward files.
	if !hasTranscriptFile {
		// Carry-forward files - check if staged files overlap AND have
		// matching content (content-aware check).
		if len(opts.stagedFiles) > 0 {
			// PrepareCommitMsg context: check staged files overlap with content
			result := stagedFilesOverlapWithContent(ctx, repo, state.TouchedFileHashes, opts.stagedFiles, state.FilesTouched)
			logging.Debug(logCtx, "sessionHasNewContent: no transcript, carry-forward with staged files",
				slog.String("session_id", state.SessionID),
				slog.Int("files_touched", len(state.FilesTouched)),
				slog.Int("staged_files", len(opts.stagedFiles)),
				slog.Bool("result", result),
			)
			return result, nil
		}
		// PostCommit context: no staged files, but we have carry-forward files.
		// Return true and let the caller do the overlap check with committed files.
		logging.Debug(logCtx, "sessionHasNewContent: no transcript, carry-forward without staged files (post-commit context)",
			slog.String("session_id", state.SessionID),
			slog.Int("files_touched", len(state.FilesTouched)),
		)
		return true, nil
	}

	// Check if there's new content to condense. Two cases:
	// 1. Transcript has grown since last condensation (new prompts/responses)
	// 2. FilesTouched has files not yet committed (carry-forward scenario)
	//
	// For PrepareCommitMsg context, we verify staged files overlap with session's files
	// using content-aware matching to detect reverted files.
	// For PostCommit context, stagedFiles is nil/empty (files already committed),
	// so we return true and let the caller do the overlap check via filesOverlapWithContent.

	// Fast path: compare blob size against stored size from last condensation.
	// This avoids reading the full transcript content just to count items.
	var hasTranscriptGrowth bool
	switch {
	case state.CheckpointTranscriptSize > 0:
		// A stored transcript smaller than the baseline means the two are not
		// in the same coordinate (the baseline predates a sanitizer that now
		// removes more, or the transcript was rewritten), so the sizes cannot
		// prove there is no new content. Assume growth, as for a legacy
		// session; the next condensation re-bases the baseline.
		hasTranscriptGrowth = transcriptBlobSize != state.CheckpointTranscriptSize
	case state.CheckpointTranscriptStart > 0:
		// Legacy session: condensed at least once (has line count) but no size tracking.
		// Cannot safely compare sizes — conservatively assume growth so condensation
		// can do the full content check. After one condensation with the new CLI,
		// CheckpointTranscriptSize will be populated and this path won't be hit again.
		hasTranscriptGrowth = true
	default:
		// Never condensed (CheckpointTranscriptStart == 0): any content means growth.
		hasTranscriptGrowth = transcriptBlobSize > 0
	}
	hasUncommittedFiles := len(state.FilesTouched) > 0

	logging.Debug(logCtx, "sessionHasNewContent: transcript size check",
		slog.String("session_id", state.SessionID),
		slog.Int64("transcript_blob_size", transcriptBlobSize),
		slog.Int64("checkpoint_transcript_size", state.CheckpointTranscriptSize),
		slog.Bool("has_transcript_growth", hasTranscriptGrowth),
		slog.Bool("has_uncommitted_files", hasUncommittedFiles),
	)

	if !hasTranscriptGrowth && !hasUncommittedFiles {
		return false, nil // No new content and no carry-forward files
	}

	// Check if staged files overlap with session's files with content-aware matching.
	// This is primarily for PrepareCommitMsg; in PostCommit, stagedFiles is nil/empty.
	if len(opts.stagedFiles) > 0 {
		result := stagedFilesOverlapWithContent(ctx, repo, state.TouchedFileHashes, opts.stagedFiles, state.FilesTouched)
		logging.Debug(logCtx, "sessionHasNewContent: staged files overlap check",
			slog.String("session_id", state.SessionID),
			slog.Int("staged_files", len(opts.stagedFiles)),
			slog.Bool("result", result),
		)
		return result, nil
	}

	// No staged files - either PostCommit context or edge case.
	//
	// For recently-active IDLE sessions, the staged set is already gone by
	// PostCommit, but carry-forward files from the just-ended turn must still
	// count as "new content". The caller performs the stricter committed-file
	// overlap check before actually condensing, which prevents false positives
	// from unrelated commits.
	//
	// Stale IDLE sessions and ENDED sessions should NOT take this path. Those
	// states may retain FilesTouched from older work, and treating that alone as
	// fresh content would incorrectly condense old sessions into unrelated commits.
	if hasUncommittedFiles && state.Phase == session.PhaseIdle && isRecentInteraction(state.LastInteractionTime) {
		logging.Debug(logCtx, "sessionHasNewContent: no staged files, returning true due to recent idle carry-forward files",
			slog.String("session_id", state.SessionID),
			slog.Bool("has_transcript_growth", hasTranscriptGrowth),
			slog.Bool("has_uncommitted_files", hasUncommittedFiles),
			slog.String("phase", string(state.Phase)),
		)
		return true, nil
	}

	// No staged files and no carry-forward files: transcript growth is the only
	// remaining signal that there is new session content to condense.
	logging.Debug(logCtx, "sessionHasNewContent: no staged files, returning transcript growth",
		slog.String("session_id", state.SessionID),
		slog.Bool("has_transcript_growth", hasTranscriptGrowth),
		slog.Bool("has_uncommitted_files", hasUncommittedFiles),
	)
	return hasTranscriptGrowth, nil
}

// sessionHasNewContentFromLiveTranscript checks if a session has new content
// by examining the live transcript file. This is used when no turn-end step
// has been recorded since the last condensation (no Stop with file changes
// yet) but the agent may have done work.
//
// Returns true if:
//  1. The transcript has grown since the last condensation, AND
//  2. The new transcript portion contains file modifications, AND
//  3. At least one modified file is among the commit's files
//
// The overlap check ensures we don't add checkpoint trailers to commits that are
// unrelated to the agent's recent changes.
//
// commitFiles is the commit's file set (contentCheckOpts.commitFiles): the
// staged files in PrepareCommitMsg, the committed ones in PostCommit, so both
// hooks reach the same answer.
//
// This handles the scenario where the agent commits mid-session before Stop.
func (s *ManualCommitStrategy) sessionHasNewContentFromLiveTranscript(ctx context.Context, state *SessionState, commitFiles map[string]struct{}) (bool, error) {
	logCtx := logging.WithComponent(ctx, "checkpoint")

	// Hook-captured files are evidence of new work on their own: FilesTouched
	// is cleared by condensation, so anything in it is uncondensed. Transcript
	// growth is only consulted when the hooks recorded nothing, because for a
	// late-transcript writer the file is still empty mid-turn — before agy's
	// first Stop, position and CheckpointTranscriptStart are both zero — and
	// letting that veto the hook-captured edits dropped the trailer from a
	// user's mid-turn commit made from a terminal (the no-TTY fast path never
	// reaches this function).
	//
	// Scoped to LateTranscriptWriter, because that reasoning is: only such an
	// agent has an empty transcript mid-turn. For a streaming-transcript agent
	// the growth check is meaningful evidence and stays a precondition, as it
	// was before Antigravity — an agent added to the registry must not change
	// the commit path of the agents already in it.
	ag, _ := agent.GetByAgentType(state.AgentType) //nolint:errcheck // ag may be nil for unknown agent types; AsLateTranscriptWriter handles nil
	_, lateWriter := agent.AsLateTranscriptWriter(ag)
	if (!lateWriter || len(state.FilesTouched) == 0) && !s.hasNewTranscriptWork(ctx, state) {
		return false, nil
	}

	// Prefer hook-populated files. If empty, extract from transcript directly —
	// hasNewTranscriptWork already called PrepareTranscript, so we bypass
	// resolveFilesTouched (which would prepare again) and extract directly.
	modifiedFiles := state.FilesTouched
	if len(modifiedFiles) == 0 {
		modifiedFiles = s.extractModifiedFilesFromLiveTranscript(ctx, state, uncheckpointedTranscriptStart(state))
	}
	if len(modifiedFiles) == 0 {
		return false, nil
	}

	logging.Debug(logCtx, "live transcript check: found file modifications",
		slog.String("session_id", state.SessionID),
		slog.Int("modified_files", len(modifiedFiles)),
	)

	logging.Debug(logCtx, "live transcript check: comparing commit vs modified",
		slog.String("session_id", state.SessionID),
		slog.Int("commit_files", len(commitFiles)),
		slog.Int("modified_files", len(modifiedFiles)),
	)

	if !overlapsFiles(modifiedFiles, commitFiles) {
		logging.Debug(logCtx, "live transcript check: no overlap between commit and modified files",
			slog.String("session_id", state.SessionID),
		)
		return false, nil // No overlap - staged files are unrelated to agent's work
	}

	return true, nil
}

// uncheckpointedTranscriptStart is where the transcript's edits not yet in
// any checkpoint begin, for deciding whether a commit holds the session's new
// work. Carry-forward moves CheckpointTranscriptStart back to 0 so the next
// checkpoint shows the whole conversation (as when commits in two worktrees
// split a session's work), but edits before TokenStart are already in a
// checkpoint and must not claim a later commit of the same paths.
func uncheckpointedTranscriptStart(state *SessionState) int {
	return max(state.CheckpointTranscriptStart, state.TokenStart())
}

// resolveFilesTouched returns the file list for a session.
// Prefers hook-populated state.FilesTouched, falls back to transcript extraction.
// All call sites that need "what files did the agent touch?" should use this.
//
// Handles PrepareTranscript internally before falling back to extraction,
// so callers don't need to prepare the transcript first.
func (s *ManualCommitStrategy) resolveFilesTouched(ctx context.Context, state *SessionState) []string {
	if len(state.FilesTouched) > 0 {
		result := make([]string, len(state.FilesTouched))
		copy(result, state.FilesTouched)
		return result
	}

	// Prepare transcript before extraction (e.g., OpenCode `opencode export`).
	prepareTranscriptForState(ctx, state)

	return s.extractModifiedFilesFromLiveTranscript(ctx, state, state.CheckpointTranscriptStart)
}

// filesTouchedWithLiveTranscript returns FilesTouched together with the files
// the live transcript modified since its last checkpointed content
// (uncheckpointedTranscriptStart: carry-forward resets
// CheckpointTranscriptStart, and earlier edits are already in a checkpoint). FilesTouched holds
// only what earlier turn ends recorded for an agent without file-edit hooks,
// so for a mid-turn session it misses the current turn's edits. Used for a
// foreign ACTIVE session, whose link rests on overlap alone, and for an IDLE
// session whose new work no turn end recorded (liveTranscriptCheckApplies),
// which PrepareCommitMsg linked on the transcript's edits; the other paths
// keep resolveFilesTouched's FilesTouched-first answer.
func (s *ManualCommitStrategy) filesTouchedWithLiveTranscript(ctx context.Context, state *SessionState) []string {
	prepareTranscriptForState(ctx, state)
	files := slices.Clone(state.FilesTouched)
	for _, f := range s.extractModifiedFilesFromLiveTranscript(ctx, state, uncheckpointedTranscriptStart(state)) {
		if !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return files
}

// hasNewTranscriptWork checks if the agent has done work since the last condensation.
// Uses agent-delegated GetTranscriptPosition() — does NOT do file extraction.
// All call sites that need "has the agent done new work?" should use this.
//
// Returns false if: no transcript path, unknown agent type, agent doesn't implement
// TranscriptAnalyzer, or GetTranscriptPosition fails. This is intentional fail-safe
// behavior: callers treat false as "no new work detected", which conservatively
// skips condensation on errors.
func (s *ManualCommitStrategy) hasNewTranscriptWork(ctx context.Context, state *SessionState) bool {
	logCtx := logging.WithComponent(ctx, "checkpoint")

	if state.TranscriptPath == "" || state.AgentType == "" {
		return false
	}

	// Re-resolve transcript path — handles agents that relocate transcripts mid-session.
	if _, resolveErr := resolveTranscriptPath(state); resolveErr != nil {
		logging.Debug(logCtx, "hasNewTranscriptWork: transcript path resolution failed",
			slog.String("session_id", state.SessionID),
			slog.Any("error", resolveErr),
		)
		return false
	}

	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		return false
	}

	// Ensure transcript file is up-to-date (OpenCode creates/refreshes it via `opencode export`).
	// Only wait for flush when the session is active — for idle/ended sessions the
	// transcript is already fully flushed (the Stop hook completed the flush).
	if state.Phase.IsActive() {
		if preparer, ok := agent.AsTranscriptPreparer(ag); ok {
			if prepErr := preparer.PrepareTranscript(ctx, state.TranscriptPath); prepErr != nil {
				logging.Debug(logCtx, "prepare transcript failed",
					slog.String("session_id", state.SessionID),
					slog.String("agent_type", string(state.AgentType)),
					slog.String("transcript_path", state.TranscriptPath),
					slog.Any("error", prepErr),
				)
			}
		}
	}
	analyzer, ok := agent.AsTranscriptAnalyzer(ag)
	if !ok {
		return false
	}

	currentPos, err := analyzer.GetTranscriptPosition(state.TranscriptPath)
	if err != nil {
		logging.Debug(logCtx, "hasNewTranscriptWork: GetTranscriptPosition failed",
			slog.String("session_id", state.SessionID),
			slog.String("transcript_path", state.TranscriptPath),
			slog.Any("error", err),
		)
		return false
	}

	if currentPos <= state.CheckpointTranscriptStart {
		logging.Debug(logCtx, "hasNewTranscriptWork: no new content",
			slog.String("session_id", state.SessionID),
			slog.Int("current_pos", currentPos),
			slog.Int("start_offset", state.CheckpointTranscriptStart),
		)
		return false
	}

	return true
}

// extractModifiedFilesFromLiveTranscript extracts modified files from the live transcript
// (including subagent transcripts) starting from the given offset, and normalizes them
// to repo-relative paths. Returns the normalized file list.
//
// Callers must ensure the transcript is prepared (e.g., via prepareTranscriptForState
// or hasNewTranscriptWork) before calling this function.
func (s *ManualCommitStrategy) extractModifiedFilesFromLiveTranscript(ctx context.Context, state *SessionState, offset int) []string {
	logCtx := logging.WithComponent(ctx, "checkpoint")

	if state.TranscriptPath == "" || state.AgentType == "" {
		return nil
	}

	// Re-resolve transcript path — handles agents that relocate transcripts mid-session.
	if _, resolveErr := resolveTranscriptPath(state); resolveErr != nil {
		logging.Debug(logCtx, "extractModifiedFilesFromLiveTranscript: transcript path resolution failed",
			slog.String("session_id", state.SessionID),
			slog.Any("error", resolveErr),
		)
		return nil
	}

	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		return nil
	}

	analyzer, ok := agent.AsTranscriptAnalyzer(ag)
	if !ok {
		return nil
	}

	var modifiedFiles []string

	// For Claude Code, use ExtractAllModifiedFiles which parses the main transcript
	// AND subagent transcripts in a single pass, avoiding redundant parsing.
	if state.AgentType == agent.AgentTypeClaudeCode {
		subagentsDir := paths.SubagentsDir(filepath.Dir(state.TranscriptPath), state.SessionID)
		transcriptData, readErr := agent.ReadTranscriptFile(state.TranscriptPath)
		if readErr != nil {
			logging.Debug(logCtx, "extractModifiedFilesFromLiveTranscript: failed to read transcript",
				slog.String("session_id", state.SessionID),
				slog.String("error", readErr.Error()),
			)
		} else {
			// TODO: fix when we refactor this area.
			// rather than instantiating claude specifically, we should iterate agents.
			c := &claudecode.ClaudeCodeAgent{}
			allFiles, extractErr := c.ExtractAllModifiedFiles(transcriptData, offset, subagentsDir)
			if extractErr != nil {
				logging.Debug(logCtx, "extractModifiedFilesFromLiveTranscript: extraction failed",
					slog.String("session_id", state.SessionID),
					slog.String("error", extractErr.Error()),
				)
			} else {
				modifiedFiles = allFiles
			}
		}
	} else {
		files, _, err := analyzer.ExtractModifiedFilesFromOffset(logCtx, state.TranscriptPath, offset)
		if err != nil {
			logging.Debug(logCtx, "extractModifiedFilesFromLiveTranscript: main transcript extraction failed",
				slog.String("transcript_path", state.TranscriptPath),
				slog.Any("error", err),
			)
		} else {
			modifiedFiles = files
		}
	}

	if len(modifiedFiles) == 0 {
		return nil
	}

	// Transcript output reaches FilesTouched through mid-turn carry-forward
	// and condensation, so it gets the same filter as every capture route.
	normalized := normalizeTranscriptFilePaths(ctx, state, modifiedFiles)
	repoRoot := state.WorktreePath
	if repoRoot == "" {
		if root, rootErr := paths.WorktreeRoot(ctx); rootErr == nil {
			repoRoot = root
		}
	}
	if repoRoot == "" {
		return normalized
	}
	return filterTrackableFiles(ctx, repoRoot, normalized)
}

// normalizeTranscriptFilePaths converts transcript file paths to repo-relative
// form. Transcript tool_use entries contain absolute paths (e.g.,
// /Users/alex/project/src/main.go) but getStagedFiles/committedFiles use
// repo-relative paths (e.g., src/main.go).
func normalizeTranscriptFilePaths(ctx context.Context, state *SessionState, modifiedFiles []string) []string {
	basePath := state.WorktreePath
	if basePath == "" {
		if wp, wpErr := paths.WorktreeRoot(ctx); wpErr == nil {
			basePath = wp
		}
	}
	if basePath != "" {
		normalized := make([]string, 0, len(modifiedFiles))
		for _, f := range modifiedFiles {
			if rel := paths.ToRelativePath(f, basePath); rel != "" {
				normalized = append(normalized, filepath.ToSlash(rel))
			} else if len(f) > 0 && !filepath.IsAbs(f) && f[0] != '/' && !state.InWorktreeView {
				// Already relative — keep as-is. Not in another worktree's
				// view: a relative path is relative to where the agent runs,
				// not to the worktree being committed.
				normalized = append(normalized, filepath.ToSlash(f))
			}
			// else: absolute path outside repo — skip. These can't match
			// committed file paths (which are repo-relative) and would
			// create phantom carry-forward branches.
		}
		modifiedFiles = normalized
	}

	return modifiedFiles
}

// tryAgentCommitFastPath skips content detection for mid-turn agent commits.
// Returns true if the fast path was taken (trailer added or attempt made),
// false if the caller should continue with normal content detection.
//
// The fast path activates when an eligible session exists and either:
//   - No TTY is available (agent subprocess, CI), or
//   - commit_linking="always" (user opted into auto-linking — needed because
//     some agents' subagents commit mid-turn from processes that
//     have /dev/tty but can't respond to prompts, and content detection fails
//     since no turn-end step has been recorded yet).
//
// A session is eligible when it is ACTIVE, or IDLE with a fresh task record
// (a background subagent committing between the parent's turns; the widened
// no-TTY trust window is an accepted trade-off — see PR #2034).
func (s *ManualCommitStrategy) tryAgentCommitFastPath(ctx context.Context, commitMsgFile string, sessions []*SessionState, source string, inherited []id.CheckpointID) bool {
	noTTY := !interactive.CanPromptInteractively()
	skipContentDetection := noTTY
	if !skipContentDetection {
		if stngs, err := settings.Load(ctx); err == nil {
			skipContentDetection = stngs.GetCommitLinking() == settings.CommitLinkingAlways
		}
	}
	if !skipContentDetection {
		return false
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	eligibleSessions := 0
	emptyEligibleSessions := 0
	now := time.Now()
	var staged map[string]struct{}
	for _, state := range sessions {
		// ACTIVE, or IDLE with a fresh in-flight task record whose content the
		// commit's own condensation materializes (see idleWithLiveTaskRecord).
		eligible := state.Phase.IsActive() || idleWithLiveTaskRecord(state, now)
		if !eligible {
			continue
		}
		if state.LinkedByWorktreeEntry {
			// Linked only by its record of this worktree: a commit from
			// another process (a script, a GUI client) must hold those files.
			if staged == nil {
				staged = stagedFileSet(ctx)
			}
			if !overlapsFiles(state.FilesTouched, staged) {
				continue
			}
		}
		eligibleSessions++
		if sessionLacksCondensableContent(state) {
			emptyEligibleSessions++
			logging.Debug(logCtx, "prepare-commit-msg: fast path skipping empty session",
				slog.String("session_id", state.SessionID),
				slog.String("agent_type", string(state.AgentType)),
			)
			continue
		}
		stampCtx := withTrustedSessions(logCtx, trustedSessionIDs([]*SessionState{state}, now))
		_ = s.addTrailerForAgentCommit(stampCtx, commitMsgFile, state, source, inherited) //nolint:errcheck // always returns nil; kept for signature stability
		return true
	}
	// Log why fast path didn't fire — task_records spans ALL sessions so
	// "records present but ineligible" is distinguishable from "no records".
	phases := make([]string, 0, len(sessions))
	totalTaskRecords := 0
	for _, state := range sessions {
		phases = append(phases, string(state.Phase))
		totalTaskRecords += len(state.TaskRecords)
	}
	message := "prepare-commit-msg: fast path found no ACTIVE or idle-with-task-record sessions"
	if eligibleSessions > 0 && emptyEligibleSessions == eligibleSessions {
		message = "prepare-commit-msg: fast path skipped all eligible sessions as empty"
	}
	logging.Debug(logCtx, message,
		slog.Bool("no_tty", noTTY),
		slog.Int("sessions", len(sessions)),
		slog.Int("eligible_sessions", eligibleSessions),
		slog.Int("empty_eligible_sessions", emptyEligibleSessions),
		slog.Int("task_records", totalTaskRecords),
		slog.Any("session_phases", phases),
	)
	return false
}

// sessionLacksCondensableContent reports whether an ACTIVE session has nothing
// CondenseSession could turn into a checkpoint: no pending work
// (State.HasPendingWork: tracked files, turn-end steps, task records) and no
// transcript content. Stamping a trailer
// for such a session would leave the commit permanently referencing a
// checkpoint the condensation skip gate never writes (dangling trailer).
//
// For most agents a non-empty TranscriptPath implies content — their
// transcripts stream during the turn. A LateTranscriptWriter (e.g. agy)
// writes its transcript file only AFTER the Stop hook, so mid-turn the
// recorded path routinely points at a missing or still-empty file; only an
// on-disk stat tells the truth. Other agents keep the cheap path-only check:
// a transcript that turns out empty or unreadable at condensation does not
// leave the trailer dangling, because the session the fast path stamped for
// condenses without one (agentStampedFor).
//
// NOTE: conservative approximation of the skip gate in CondenseSession (which
// checks extracted data, not raw state). Keep aligned.
func sessionLacksCondensableContent(state *SessionState) bool {
	if state.HasPendingWork() {
		return false
	}
	if state.TranscriptPath == "" {
		return true
	}
	if ag, err := agent.GetByAgentType(state.AgentType); err == nil {
		if _, lateOK := agent.AsLateTranscriptWriter(ag); lateOK {
			// IsRegular, not merely "not a symlink": a directory or any other
			// non-file at the path has a Size() too (a directory's is its
			// entry-table size), and the readers downstream cannot condense
			// it, so anything that is not a regular file counts as no content.
			info, statErr := lstatLateTranscript(ag, state)
			if statErr != nil {
				// An absent file, or a path the store refuses (a symlink at
				// any component, a non-regular leaf), is "no content": the
				// full path would refuse it too. Any other stat failure
				// (EACCES, ENOTDIR, an I/O error) says nothing about the
				// transcript, and classing it as empty would drop the session
				// from this commit's trailer with no visible error; the full
				// path reads the file and reports what is wrong with it.
				return errors.Is(statErr, fs.ErrNotExist) ||
					errors.Is(statErr, osroot.ErrSymlinkedPath) ||
					errors.Is(statErr, osroot.ErrNotRegularFile)
			}
			return !info.Mode().IsRegular() || info.Size() == 0
		}
	}
	return false
}

// lstatLateTranscript stats a late-transcript agent's transcript path the way
// its own reads are contained: as a name inside the agent's SessionStore when
// the path lies in the agent's session directory (a symlink at any component
// is refused there, not followed), and otherwise with a plain Lstat — never a
// Stat — so a linked leaf is still reported as a link and counts as no content
// (filesystem-safety.md). The path is one the hook recorded into session state,
// and the fallback is the documented read-side gap, not a parent-derived root.
func lstatLateTranscript(ag agent.Agent, state *SessionState) (os.FileInfo, error) {
	if store, err := agent.OpenSessionStore(ag, state.WorktreePath); err == nil {
		if name, nameErr := store.Name(state.TranscriptPath); nameErr == nil {
			return store.Lstat(name) //nolint:wrapcheck // preserved for the caller's "no content" classification
		}
	}
	return os.Lstat(state.TranscriptPath) //nolint:wrapcheck // same classification; see doc comment
}

// addTrailerForAgentCommit handles the fast path for an eligible agent session.
// The caller has already gated on no TTY or commit_linking="always" and selected
// an ACTIVE session or an IDLE session with a fresh task record.
//
// Resolve the checkpoint ID from only that selected session, deliberately not
// from every session in the worktree as PrepareCommitMsg's slow path does. A
// stale reservation held by some other, already-ended session must not become
// this commit's checkpoint ID and merge unrelated transcript ranges. The ended
// session loses nothing: without touched files PostCommit does not condense it,
// and `entire doctor` remains its retry path.
func (s *ManualCommitStrategy) addTrailerForAgentCommit(logCtx context.Context, commitMsgFile string, state *SessionState, source string, inherited []id.CheckpointID) error { //nolint:unparam // kept for signature stability
	cpID, err := checkpointIDForSessions(logCtx, []*SessionState{state})
	if err != nil {
		return nil //nolint:nilerr // Hook must be silent on failure
	}

	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		return nil //nolint:nilerr // Hook must be silent on failure
	}

	message := string(content)
	rules := messageCommentRules(logCtx, message)

	// Don't add if prepare already stamped one; any other trailer is a link
	if _, found := stampedTrailer(logCtx, message, rules, inherited); found {
		return nil
	}

	message = addCheckpointTrailerAboveComments(message, cpID, rules)
	if !recordStampedTrailer(logCtx, cpID) {
		return nil
	}
	recordAgentStamp(logCtx, cpID, state.SessionID)

	logging.Info(logCtx, "prepare-commit-msg: agent commit trailer added",
		slog.String("strategy", "manual-commit"),
		slog.String("source", source),
		slog.String("checkpoint_id", cpID.String()),
		slog.String("session_id", state.SessionID),
	)

	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from git hook arg
		return nil //nolint:nilerr // Hook must be silent on failure
	}
	return nil
}

// checkpointIDForSessions returns the checkpoint ID for a commit linking
// states: the first reserved ID among them that this commit may take
// (freeReservation), or a fresh one. A reserved ID goes to one commit.
// Another commit prepared before that commit's post-commit has condensed the
// session gets an ID of its own, and the session joins it once that
// post-commit has condensed the reservation.
func checkpointIDForSessions(ctx context.Context, states []*SessionState) (id.CheckpointID, error) {
	for _, state := range states {
		if checkpointID := freeReservation(ctx, state); !checkpointID.IsEmpty() {
			return checkpointID, nil
		}
	}
	checkpointID, err := GenerateCheckpointID(ctx)
	if err != nil {
		return id.EmptyCheckpointID, fmt.Errorf("generate checkpoint ID: %w", err)
	}
	return checkpointID, nil
}

// addCheckpointTrailer adds the Entire-Checkpoint trailer to a commit message.
// Delegates to trailers.AppendCheckpointTrailer for trailer-aware formatting.
func addCheckpointTrailer(message string, checkpointID id.CheckpointID) string {
	return trailers.AppendCheckpointTrailer(message, checkpointID.String())
}

// commitSourceMessage is prepare-commit-msg's source for `-m`/`-F` messages.
const commitSourceMessage = "message"

// blockEndsCommit reports whether lines of git's comment block would stay in
// the recorded commit below a trailer placed above the block, where the
// trailer grammar does not skip them: a cleanup mode that keeps comment lines,
// core.commentChar=auto picking a prefix other than the grammar's, and a block
// that starts above any scissors line.
func blockEndsCommit(lines []string, rules commentRules) bool {
	if rules.stripped || rules.prefix == rules.trailerPrefix {
		return false
	}
	start := trailers.EditorCommentBlockStart(lines, rules.prefix)
	return start >= 0 && start != trailers.ScissorsLineIndex(lines, rules.prefix)
}

// trailerLine returns the line of message a trailer goes above, or -1 when it
// is appended: git's comment block (see trailers.EditorCommentBlockStart), so
// `commit -v` cannot cut the trailer off with the diff, unless the block would
// then end the recorded commit (blockEndsCommit), when the trailer goes below
// it, above any scissors line. A message git does not open in the editor has
// no block and keeps its comment lines as written; git's trailer grammar skips
// comment lines that end a message.
func trailerLine(lines []string, rules commentRules) int {
	switch {
	case !rules.edited:
		return -1
	case blockEndsCommit(lines, rules):
		return trailers.ScissorsLineIndex(lines, rules.prefix)
	}
	return trailers.EditorCommentBlockStart(lines, rules.prefix)
}

// addCheckpointTrailerAboveComments adds a trailer where trailerLine places it.
func addCheckpointTrailerAboveComments(message string, checkpointID id.CheckpointID, rules commentRules) string {
	lines := strings.Split(message, "\n")
	if i := trailerLine(lines, rules); i >= 0 {
		head := strings.TrimRight(addCheckpointTrailer(strings.Join(lines[:i], "\n"), checkpointID), "\n")
		return head + "\n\n" + strings.Join(lines[i:], "\n")
	}
	return addCheckpointTrailer(message, checkpointID)
}

// trailerExplanation starts the comment prepare-commit-msg writes below an
// editor message's trailer; commit-msg reads it as the message being an
// editor one even when no git comment block follows (commit.status=false).
const trailerExplanation = " Remove the Entire-Checkpoint trailer above if you don't want to link this commit to "

// addCheckpointTrailerWithComment adds the Entire-Checkpoint trailer with an explanatory comment.
// The trailer is placed above git's comment block (trailers.EditorCommentBlockStart) but below
// the user's message area, with a comment explaining that the user can remove it if they don't
// want to link the commit to the agent session. The comment is written with commentPrefix, the
// prefix git strips (see messageCommentRules), and only into a message whose comment lines git's
// cleanup drops. It never quotes the prompt: the hooks cannot see `git commit --cleanup=<mode>`,
// so a mode given there can still record it.
// A trailer block that ends the user's lines, such as a squash's inherited trailers, gets the
// trailer joined to it: a paragraph of its own would leave that block out of the final trailer
// block, which alone links.
func addCheckpointTrailerWithComment(message string, checkpointID id.CheckpointID, agentName, commentPrefix string) string {
	comment := commentPrefix + trailerExplanation + agentName + " session context.\n" +
		commentPrefix + " The trailer will be added to your next commit based on this branch."

	lines := strings.Split(message, "\n")
	commentStart := trailers.EditorCommentBlockStart(lines, commentPrefix)
	if commentStart == -1 {
		// No git comments, append trailer at the end
		return addCheckpointTrailer(message, checkpointID) + comment + "\n"
	}

	// Split into user content and git comments
	userContent := strings.Join(lines[:commentStart], "\n")
	gitComments := strings.Join(lines[commentStart:], "\n")

	// Build result: user content, blank line, trailer, comment, blank line, git comments
	userContent = strings.TrimRight(userContent, "\n")
	if userContent == "" {
		// No user content yet - leave space for them to type, then trailer
		// Two newlines: first for user's message line, second for blank separator
		return "\n\n" + trailers.CheckpointTrailerKey + ": " + checkpointID.String() + "\n" + comment + "\n\n" + gitComments
	}
	return addCheckpointTrailer(userContent, checkpointID) + comment + "\n\n" + gitComments
}

// resolveSessionAgentType picks the most reliable identifier for which agent
// owns a session, given the agent whose hook is firing right now (callerAgentType),
// an optional transcript path, and the SessionStart hint stored under the
// session ID.
//
// Priority (strongest signal wins):
//  1. Transcript path — when transcriptPath is inside a registered agent's
//     GetSessionDir(repoRoot), the file's location is direct evidence.
//  2. SessionStart hint — first agent to fire SessionStart for this session.
//     Useful when transcriptPath is empty (e.g., Claude Code's first TurnStart
//     in a forwarded-hook scenario).
//  3. callerAgentType — the agent whose hook called us. Used when no stronger
//     signal exists.
func resolveSessionAgentType(ctx context.Context, sessionID string, callerAgentType types.AgentType, transcriptPath string) types.AgentType {
	if repoRoot, err := paths.WorktreeRoot(ctx); err == nil && transcriptPath != "" {
		if owner, ok := agent.AgentForTranscriptPath(transcriptPath, repoRoot); ok {
			return owner.Type()
		}
	}
	if hint := LoadAgentTypeHint(ctx, sessionID); hint != "" && hint != agent.AgentTypeUnknown {
		return hint
	}
	return callerAgentType
}

// correctSessionAgentType returns the agent type that owns transcriptPath when
// it disagrees with currentType. Returns (currentType, false) if there's no
// disagreement or no transcript signal — callers should treat that as a no-op.
//
// Used to repair sessions whose AgentType was set incorrectly on an earlier
// turn (e.g., a wrapper agent's hook fired first before the real agent's
// transcript path was available). Only the transcript path is considered;
// the SessionStart hint is intentionally ignored here because it can also be
// the wrong-first-writer that we're trying to correct.
func correctSessionAgentType(ctx context.Context, currentType types.AgentType, transcriptPath string) (types.AgentType, bool) {
	if transcriptPath == "" {
		return currentType, false
	}
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return currentType, false
	}
	owner, ok := agent.AgentForTranscriptPath(transcriptPath, repoRoot)
	if !ok {
		return currentType, false
	}
	if owner.Type() == currentType {
		return currentType, false
	}
	return owner.Type(), true
}

// transitionSessionToCodex initializes Codex child-accounting state when a
// transcript path proves that an existing session is Codex-owned. The
// transition deliberately happens in the same session-state mutation as the
// AgentType correction so readers can never observe a Codex session with
// legacy, ambiguous child-coverage markers.
func transitionSessionToCodex(state *SessionState) {
	dirty := hasPriorSubagentEvidence(state)
	complete := !dirty

	// Task records predate the durable Codex inventory. Preserve their child
	// identities without calling RegisterSubagent: this is a migration of known
	// evidence, not a new observation, so it must not advance the ledger again.
	for _, record := range state.TaskRecords {
		if record.AgentID == "" || state.FindSubagentInventory(record.AgentID) != nil {
			continue
		}
		state.SubagentInventory = append(state.SubagentInventory, session.SubagentInventoryEntry{
			AgentID:                record.AgentID,
			DeclaredTranscriptPath: record.DeclaredTranscriptPath,
		})
	}

	state.TokenUsage = types.WithClearedSubagentTokens(state.TokenUsage, complete)
	state.CheckpointTokenUsage = types.WithClearedSubagentTokens(state.CheckpointTokenUsage, complete)
	state.SubagentTokensBaseline = nil
	state.SubagentInventoryComplete = &complete
	state.SubagentTokensBaselineComplete = &complete
}

func hasPriorSubagentEvidence(state *SessionState) bool {
	if len(state.SubagentInventory) > 0 || len(state.TaskRecords) > 0 || state.SubagentLedgerVersion != 0 || state.SubagentTokensBaseline != nil {
		return true
	}
	if state.TokenUsage != nil && (state.TokenUsage.SubagentTokens != nil || explicitlyIncomplete(state.TokenUsage.SubagentTokensComplete)) {
		return true
	}
	if state.CheckpointTokenUsage != nil && (state.CheckpointTokenUsage.SubagentTokens != nil || explicitlyIncomplete(state.CheckpointTokenUsage.SubagentTokensComplete)) {
		return true
	}
	return explicitlyIncomplete(state.SubagentInventoryComplete) || explicitlyIncomplete(state.SubagentTokensBaselineComplete)
}

func explicitlyIncomplete(complete *bool) bool {
	return complete != nil && !*complete
}

// StartedTurn is what InitializeSessionForPrompt recorded for the turn that is
// starting. A zero TurnID means this call recorded no turn: the state could not
// be written (InitializeSessionForPrompt also returns the error), the session
// was adopted away from this source, the prompt repeated one already handled
// (ErrDuplicateTurnStart), or its state vanished between creation and the
// turn-start update (ErrStateNotFound, which is swallowed and returned with a
// nil error).
type StartedTurn struct {
	// TurnID is the ID generated for this turn and saved as SessionState.TurnID.
	TurnID string
	// AgentType is the session's owner after this turn start's corrections;
	// empty when no owner is known.
	AgentType types.AgentType
}

// ErrDuplicateTurnStart is InitializeSessionForPrompt finding that this
// session already handled the same prompt in the turn still running: a
// second Entire install fired for it. The caller skips the rest of the
// prompt's handling.
var ErrDuplicateTurnStart = errors.New("turn start already handled for this prompt")

// turnStartDedupeWindow bounds how long a handled prompt counts as a repeat.
// Two installs fire for one prompt within moments of each other.
const turnStartDedupeWindow = time.Minute

// InitializeSessionForPrompt creates session state for a new session or
// updates an existing one at UserPromptSubmit, so git hooks can detect active
// sessions. If the session already exists and HEAD has moved, it updates
// BaseCommit to the new HEAD. agentType is the human-readable agent name,
// transcriptPath the live transcript (for mid-session commit detection),
// userPrompt the prompt (stored truncated as LastPrompt) and model the LLM
// model identifier (empty if unknown).
//
// It records the prompt and, when mayRepeat, skips a repeat of the prompt it
// handled last: the same session, prompt text and agent turn ID (agentTurnID,
// when the agent sends one), within turnStartDedupeWindow, while that turn is
// still active. mayRepeat is the caller's word that a second Entire install
// can fire for this prompt; without it the same short prompt sent again after
// a missed Stop would be dropped. The check and the record happen under the
// session lock, before a turn ID is generated. Returns ErrDuplicateTurnStart
// for a repeat.
//
// The returned StartedTurn is read from the state as saved, never from an
// earlier turn: a caller that tags the turn (the context-injection anchor)
// must not carry the previous turn's ID when this one failed to save.
func (s *ManualCommitStrategy) InitializeSessionForPrompt(ctx context.Context, sessionID string, agentType types.AgentType, transcriptPath, userPrompt, model, agentTurnID string, mayRepeat bool) (StartedTurn, error) {
	return s.initializeTurn(ctx, sessionID, agentType, transcriptPath, userPrompt, model,
		turnDedupe{key: turnStartKey(sessionID, userPrompt, agentTurnID), mayRepeat: mayRepeat})
}

// turnDedupe is a turn start's repeat key (empty: none) and whether it may
// be skipped as a repeat.
type turnDedupe struct {
	key       string
	mayRepeat bool
}

// turnStartKey is the dedupe key of a prompt, or "" when there is nothing to
// tell two prompts apart by (no prompt text and no agent turn ID).
func turnStartKey(sessionID, userPrompt, agentTurnID string) string {
	if userPrompt == "" && agentTurnID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionID + "\x00" + userPrompt + "\x00" + agentTurnID))
	return hex.EncodeToString(sum[:])
}

// isRepeatedTurnStart reports whether a turn start that may repeat one
// repeats the prompt state handled last, in a turn that is still running.
func isRepeatedTurnStart(state *SessionState, dedupe turnDedupe, now time.Time) bool {
	return dedupe.mayRepeat && dedupe.key != "" && state.LastTurnStartKey == dedupe.key &&
		state.LastTurnStartAt != nil && now.Sub(*state.LastTurnStartAt) < turnStartDedupeWindow &&
		state.Phase.IsActive()
}

// claimTurnStart refuses a repeat with ErrDuplicateTurnStart, else remembers
// this prompt as the one the session handled last.
func claimTurnStart(state *SessionState, dedupe turnDedupe) error {
	now := time.Now()
	if isRepeatedTurnStart(state, dedupe, now) {
		return ErrDuplicateTurnStart
	}
	if dedupe.key != "" {
		state.LastTurnStartKey = dedupe.key
		state.LastTurnStartAt = &now
	}
	return nil
}

func (s *ManualCommitStrategy) initializeTurn(ctx context.Context, sessionID string, agentType types.AgentType, transcriptPath, userPrompt, model string, dedupe turnDedupe) (StartedTurn, error) {
	// Concurrent calls for the same session_id are accepted; convergence on
	// AgentType is via correctSessionAgentType on the next turn.
	repo, err := OpenRepository(ctx)
	if err != nil {
		return StartedTurn{}, fmt.Errorf("failed to open git repository: %w", err)
	}
	defer repo.Close()

	// Resolve which agent actually owns this session. The hook firing isn't
	// authoritative when multiple agents' hooks fire for the same session ID
	// (e.g., Cursor IDE forwarding to both .cursor/hooks.json and
	// .claude/settings.json). Stronger signals: transcript path (file lives in
	// a specific agent's session dir) and the SessionStart hint (first agent
	// to claim the session ID).
	resolvedAgentType := resolveSessionAgentType(ctx, sessionID, agentType, transcriptPath)

	// Try the existing-session path first. If MutateSessionState reports
	// the state is missing (or the loaded state has an empty BaseCommit, a
	// partial-state remnant from a concurrent warning), fall through to
	// the initialize-new-session branch.
	var remember string
	var homeAgentType types.AgentType
	var started StartedTurn
	turnStartErr := MutateSessionStateOnSaved(ctx, sessionID, func(state *SessionState) error {
		out, err := startTurnOnExistingState(ctx, repo, state, turnStartInput{
			sessionID: sessionID, transcriptPath: transcriptPath, userPrompt: userPrompt,
			model: model, dedupe: dedupe, resolvedAgentType: resolvedAgentType,
		})
		remember, homeAgentType = out.remember, out.homeAgentType
		started = out.started
		return err
	}, func() { rememberAgentHome(ctx, homeAgentType, remember) })
	if turnStartErr == nil {
		return started, nil
	}
	if errors.Is(turnStartErr, ErrDuplicateTurnStart) {
		return StartedTurn{}, turnStartErr
	}
	if !errors.Is(turnStartErr, ErrStateNotFound) && !errors.Is(turnStartErr, errPartialState) {
		return StartedTurn{}, fmt.Errorf("failed to update session state: %w", turnStartErr)
	}

	// Initialize new session (or repair a partial state). The MutateSessionState
	// call below reloads the freshly-persisted state under lock and runs the
	// turn-start mutations on top of it. A concurrent install for the same
	// first prompt reaches here too, so the repeat check runs under the lock.
	if err := s.initializeSession(ctx, repo, sessionID, resolvedAgentType, transcriptPath, userPrompt, model); err != nil {
		return StartedTurn{}, fmt.Errorf("failed to initialize session: %w", err)
	}

	// initializeSession generated this turn's ID, unless a concurrent turn
	// start won the race and saved its own; either way the saved one is the
	// turn's ID.
	mutErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
		if err := claimTurnStart(state, dedupe); err != nil {
			return err
		}
		if transErr := TransitionAndLog(ctx, state, session.EventTurnStart, session.TransitionContext{}, session.NoOpActionHandler{}); transErr != nil {
			logging.Warn(logging.WithComponent(ctx, "hooks"), "turn start transition failed",
				slog.String("session_id", sessionID),
				slog.String("error", transErr.Error()))
		}
		captureSessionBranch(repo, state)
		captureSessionOwner(state)
		started = StartedTurn{TurnID: state.TurnID, AgentType: state.AgentType}
		return nil
	})
	if errors.Is(mutErr, ErrDuplicateTurnStart) {
		return StartedTurn{}, mutErr
	}
	if mutErr != nil && !errors.Is(mutErr, ErrStateNotFound) {
		return StartedTurn{}, fmt.Errorf("failed to save session state: %w", mutErr)
	}

	logging.Info(logging.WithComponent(ctx, "hooks"), "initialized session",
		slog.String("session_id", sessionID))
	return started, nil
}

// turnStartInput is what startTurnOnExistingState needs from the hook.
type turnStartInput struct {
	sessionID, transcriptPath, userPrompt, model string
	dedupe                                       turnDedupe
	resolvedAgentType                            types.AgentType
}

// turnStartOutput carries the agent home to remember once the state is saved,
// and the turn it started.
type turnStartOutput struct {
	remember      string
	homeAgentType types.AgentType
	started       StartedTurn
}

// startTurnOnExistingState applies a turn start to an existing session's
// state, under its lock. It returns errPartialState for a state without a
// base commit, ErrMutationSkip for an adopted-away session, and
// ErrDuplicateTurnStart for a repeat of the prompt the running turn started
// from.
func startTurnOnExistingState(ctx context.Context, repo *git.Repository, state *SessionState, in turnStartInput) (turnStartOutput, error) {
	var out turnStartOutput
	sessionID, transcriptPath, userPrompt, model, resolvedAgentType :=
		in.sessionID, in.transcriptPath, in.userPrompt, in.model, in.resolvedAgentType
	if state.BaseCommit == "" {
		return out, errPartialState
	}
	if state.AdoptedIntoWorktreePath != "" {
		logging.Info(logging.WithComponent(ctx, "hooks"), "skipping adopted-away source session",
			slog.String("session_id", sessionID),
			slog.String("adopted_into_worktree", state.AdoptedIntoWorktreePath))
		return out, ErrMutationSkip
	}
	if err := claimTurnStart(state, in.dedupe); err != nil {
		return out, err
	}
	if transErr := TransitionAndLog(ctx, state, session.EventTurnStart, session.TransitionContext{}, session.NoOpActionHandler{}); transErr != nil {
		logging.Warn(logging.WithComponent(ctx, "hooks"), "turn start transition failed",
			slog.String("session_id", sessionID),
			slog.String("error", transErr.Error()))
	}

	turnID, err := id.Generate()
	if err != nil {
		return out, fmt.Errorf("failed to generate turn ID: %w", err)
	}
	state.TurnID = turnID.String()

	// A transcript path is stronger evidence than both a stored owner and
	// the current hook. Apply transcript-proven corrections first, including
	// the empty-owner case, so a Codex correction can initialize all of its
	// child-accounting markers atomically.
	if corrected, changed := correctSessionAgentType(ctx, state.AgentType, transcriptPath); changed {
		logging.Info(logging.WithComponent(ctx, "hooks"), "corrected session agent type from transcript path",
			slog.String("session_id", sessionID),
			slog.String("from", string(state.AgentType)),
			slog.String("to", string(corrected)),
			slog.String("transcript_path", transcriptPath))
		if corrected == agent.AgentTypeCodex && state.AgentType != agent.AgentTypeCodex {
			transitionSessionToCodex(state)
		}
		state.AgentType = corrected
		// The recorded home belonged to the previous agent's layout.
		state.AgentHome = ""
	} else if state.AgentType == "" && resolvedAgentType != "" {
		state.AgentType = resolvedAgentType
	}
	if model != "" {
		state.ModelName = model
	}
	if userPrompt != "" {
		state.LastPrompt = truncatePromptForStorage(userPrompt)
	}
	if transcriptPath != "" && state.TranscriptPath != transcriptPath {
		state.TranscriptPath = transcriptPath
	}
	// Read before the turn's calls: a transcript rewritten since the last
	// reading (a resume restoring an older copy) still reads lower than
	// the session's total, which is how the ledger tells it apart.
	ObserveTokenLedger(ctx, state)
	remember := updateSessionAgentHome(ctx, state)
	out.remember, out.homeAgentType = remember, state.AgentType
	captureSessionOwner(state)
	reconcileWorktreePathForResumedTurn(ctx, state)

	// A turn resumed in another worktree leaves the session's branch and
	// base where its home has them (see HookInSessionHome).
	// An unresolvable worktree counts as home, as before this check.
	if worktreeRoot, wtErr := paths.WorktreeRoot(ctx); wtErr != nil || HookInSessionHome(worktreeRoot, state) {
		captureSessionBranch(repo, state)
		if err := syncBaseCommitToHead(ctx, repo, state); err != nil {
			return out, err
		}
	}

	state.LastCheckpointID = ""
	state.TurnCheckpointIDs = nil
	out.started = StartedTurn{TurnID: state.TurnID, AgentType: state.AgentType}
	return out, nil
}

// captureSessionBranch records the branch HEAD currently points at into the
// session state so `entire resume` can map a stopped session back to its branch.
// It is a no-op when HEAD is detached or cannot be read — the branch field is
// best-effort and resume derives it from commit trailers when absent.
func captureSessionBranch(repo *git.Repository, state *SessionState) {
	headRef, err := repo.Head()
	if err != nil {
		return
	}
	if headRef.Name().IsBranch() {
		state.Branch = headRef.Name().Short()
	} else {
		// Detached HEAD: clear any branch recorded on a previous turn so resume
		// falls back to deriving the branch from checkpoint trailers instead of
		// using a stale, now-incorrect value.
		state.Branch = ""
	}
}

// captureSessionOwner records the owning agent process (PID + start-time
// fingerprint) into the session state so liveness checks can later detect an
// ACTIVE session whose agent exited without firing a SessionStop hook. The hook
// runs as a short-lived child of the agent, so proclive.ResolveOwner walks up
// past our own binary and any shells to the long-lived agent process.
//
// It is best-effort and re-run on every turn start: if the owner can't be
// resolved (unsupported platform, transient-only ancestry) the field is cleared
// and liveness degrades to the inactivity timeout; re-resolving each turn keeps
// the fingerprint current across agent restarts.
func captureSessionOwner(state *SessionState) {
	// Clear first: a failed resolve must never leave a stale owner from an
	// earlier turn. Otherwise a now-live session (agent restarted with a new
	// PID) could still carry a dead PID and be wrongly finalized as exited.
	state.Owner = nil
	if owner, ok := proclive.ResolveOwner(); ok {
		state.Owner = &owner
	}
}

// getStagedFiles returns a list of files staged for commit using native git CLI.
// This is much faster than go-git's worktree.Status() which scans the entire
// working tree. `git diff --cached --raw` uses native git's optimized index
// and filesystem monitors.
//
// Submodule gitlinks (mode 160000 on the staged side, or on the HEAD side of a
// staged removal) are skipped: a submodule pointer is not a file of the
// session's work, and treating one as a staged new file would stamp a trailer
// no condensation can claim. A rename or copy reports its new path, as
// `--name-only` did.
//
// Returns (non-nil empty slice, nil) when no files are staged — callers can
// distinguish "no staged files" from "error resolving staged files" (nil, err).
func getStagedFiles(ctx context.Context) ([]string, error) {
	changes, err := getStagedChanges(ctx)
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(changes))
	for _, c := range changes {
		files = append(files, c.path)
	}
	return files, nil
}

// stagedChange is a path staged against HEAD and what the index stages for it.
type stagedChange struct {
	stagedEntry

	path string
}

// getStagedChanges reads staged paths and their blobs in one query, with
// diffArgs added to it. It keeps the hook's GIT_INDEX_FILE: `git commit -a` and
// path-limited commits prepare the commit in a temporary index, which the
// ordinary index does not match.
func getStagedChanges(ctx context.Context, diffArgs ...string) ([]stagedChange, error) {
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve worktree root: %w", err)
	}

	args := append([]string{"diff", "--cached", "--raw", "-z", "--no-abbrev"}, diffArgs...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoRoot
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff --cached: %w", err)
	}
	return parseStagedRaw(output), nil
}

// gitlinkMode is the tree-entry mode git uses for a submodule commit pointer.
const gitlinkMode = "160000"

// parseStagedRaw parses `git diff --raw -z` output into the staged changes,
// skipping submodule gitlinks. Each record is
// ":<src mode> <dst mode> <src sha> <dst sha> <status>\0<path>\0", with a
// second path for renames and copies (status R or C).
func parseStagedRaw(output []byte) []stagedChange {
	staged := []stagedChange{}
	fields := bytes.Split(output, []byte{0})
	for i := 0; i < len(fields); i++ {
		header := string(fields[i])
		if !strings.HasPrefix(header, ":") {
			continue
		}
		meta := strings.Fields(strings.TrimPrefix(header, ":"))
		if len(meta) < 5 || i+1 >= len(fields) {
			break
		}
		status := meta[4]
		path := string(fields[i+1])
		i++
		if (status[0] == 'R' || status[0] == 'C') && i+1 < len(fields) {
			path = string(fields[i+1])
			i++
		}
		srcMode, dstMode := meta[0], meta[1]
		if dstMode == gitlinkMode || (status == "D" && srcMode == gitlinkMode) {
			continue
		}
		if path == "" {
			continue
		}
		change := stagedChange{path: filepath.ToSlash(path)}
		if status == "D" {
			change.deleted = true
		} else {
			change.blob = plumbing.NewHash(meta[3])
			// An unparsable mode stays zero, which matches no tree entry.
			change.mode, _ = filemode.New(dstMode) //nolint:errcheck // zero mode is the safe fallback
		}
		staged = append(staged, change)
	}
	return staged
}

// getLastPrompt retrieves the most recent user prompt of a session from its
// staged .entire/metadata/<session>/prompt.txt in the session's home worktree
// (storedSessionRoot), falling back to the truncated
// LastPrompt in session state. Returns empty string if neither is available.
func (s *ManualCommitStrategy) getLastPrompt(ctx context.Context, state *SessionState) string {
	if root := storedSessionRootOrNil(ctx, state); root != nil {
		if data, readErr := entiredir.ReadFile(root, sessionMetadataFileName(state.SessionID, paths.PromptFileName)); readErr == nil {
			if prompt := extractLastPrompt(string(data)); prompt != "" {
				return prompt
			}
		}
	}
	return state.LastPrompt
}

// extractLastPrompt returns the last non-empty prompt from prompt.txt content.
// Prompts are separated by "\n\n---\n\n".
func extractLastPrompt(content string) string {
	if content == "" {
		return ""
	}

	prompts := strings.Split(content, "\n\n---\n\n")
	// Iterate backwards to find the last non-empty prompt
	for i := len(prompts) - 1; i >= 0; i-- {
		cleaned := strings.TrimSpace(prompts[i])
		if cleaned != "" && !isOnlySeparators(cleaned) {
			return cleaned
		}
	}
	return ""
}

// errPartialState signals InitializeSession's mutation callback that the
// loaded state has an empty BaseCommit (left over from a concurrent warning
// that wrote partial state). The caller falls through to initializeSession
// to repair it.
var errPartialState = errors.New("partial session state")

// HandleTurnEnd dispatches strategy-specific actions emitted when an agent turn ends.
// The primary job is to finalize all checkpoints from this turn with the full transcript.
//
// During a turn, PostCommit writes provisional transcript data (whatever was available
// at commit time). HandleTurnEnd replaces that with the complete session transcript
// (from prompt to stop event), ensuring every checkpoint has the full context.
//
// finalizeDeadline bounds that rewrite's network phase so the hook finishes
// before its host kills it; the zero time means no deadline.
func (s *ManualCommitStrategy) HandleTurnEnd(ctx context.Context, state *SessionState, finalizeDeadline time.Time) error {
	// A turn can switch branches after TurnStart. Only the recorded home's
	// hook may refresh this attribution; foreign or unavailable homes retain
	// the last known branch for later sweep/doctor salvage.
	if root, err := paths.WorktreeRoot(ctx); err == nil && isSessionHomeWorktree(root, state) {
		if repo, err := OpenRepository(ctx); err == nil {
			defer repo.Close()
			captureSessionBranch(repo, state)
		}
	}

	hadMidTurnCommits := len(state.TurnCheckpointIDs) > 0

	// Finalize all checkpoints from this turn with the full transcript.
	//
	// IMPORTANT: This is best-effort - errors are logged but don't fail the hook.
	// Failing here would prevent session cleanup and could leave state inconsistent.
	// The provisional transcript from PostCommit is already persisted, so the
	// checkpoint isn't lost - it just won't have the complete transcript.
	errCount := s.finalizeAllTurnCheckpoints(ctx, state, finalizeDeadline)
	if errCount > 0 {
		logCtx := logging.WithComponent(ctx, "checkpoint")
		logging.Warn(logCtx, "HandleTurnEnd completed with errors (best-effort)",
			slog.String("session_id", state.SessionID),
			slog.Int("error_count", errCount),
		)
	}

	// Advance CheckpointTranscriptStart to the actual transcript end after
	// mid-turn commits. When an agent commits mid-turn (e.g., Codex "commit/push"),
	// condensation records TotalTranscriptLines at commit time, but the agent
	// continues writing to the transcript (tool results, token counts, task_complete).
	// Without this fix, the next checkpoint's scoped transcript starts mid-turn,
	// including a tail of already-condensed content.
	//
	// Skip this when carry-forward is active. carryForwardRemainingFiles
	// intentionally resets CheckpointTranscriptStart to 0 so the next checkpoint
	// remains self-contained with the full transcript.
	if hadMidTurnCommits && state.TranscriptPath != "" && !state.HasPendingFiles() {
		advanceCheckpointTranscriptStartToTurnEnd(ctx, state)
	}

	s.retryPendingTaskAttachments(ctx, state)

	return nil
}

// advanceCheckpointTranscriptStartToTurnEnd moves CheckpointTranscriptStart to
// the current transcript end after a fully-condensed turn (see HandleTurnEnd's
// call-site comment). When the advance cannot run for a late-transcript agent
// — agy flushes its transcript only after Stop, so this read routinely races
// the flush and sees the pre-turn state — the failure is recorded in
// TranscriptOffsetPending so the next mid-turn condensation can retry against
// the by-then-flushed file (resolvePendingTranscriptOffset). Without the
// retry, a lost race leaves the offset inside the previous turn, so the next
// checkpoint's prompt extraction picks up the previous turn's prompt and its
// scoped transcript includes an already-condensed tail. Streaming-transcript
// agents never set the flag: for them a non-growing transcript legitimately
// means "no new content".
func advanceCheckpointTranscriptStartToTurnEnd(ctx context.Context, state *SessionState) {
	logCtx := logging.WithComponent(ctx, "hooks")
	ag, agErr := agent.GetByAgentType(state.AgentType)
	if agErr != nil {
		return
	}
	_, isLate := agent.AsLateTranscriptWriter(ag)

	advanced := false
	if pos, ok := currentTranscriptPosition(state); ok && pos > state.CheckpointTranscriptStart {
		logging.Debug(logCtx,
			"advancing CheckpointTranscriptStart to turn end after mid-turn commit",
			slog.String("session_id", state.SessionID),
			slog.Int("old_offset", state.CheckpointTranscriptStart),
			slog.Int("new_offset", pos),
		)
		state.AdvanceDisplayWindow(pos)
		advanced = true
	}

	if !isLate {
		return
	}
	if advanced {
		state.TranscriptOffsetPending = false
		return
	}
	state.TranscriptOffsetPending = true
	logging.Debug(logCtx,
		"turn-end offset advance lost the transcript flush race, deferring to next condensation",
		slog.String("session_id", state.SessionID),
		slog.Int("offset", state.CheckpointTranscriptStart),
	)
}

// precomputeTranscriptBlobsForFinalize chunks + zlib-compresses the redacted
// transcript once for reuse across every checkpoint in the turn. Returns nil
// (without error) when the transcript is empty — downstream stores skip
// transcript updates in that case, so precompute would only write a wasted
// empty-chunk blob to the object store. On failure, logs a warning and
// returns nil so the loop falls back to per-checkpoint chunking.
func precomputeTranscriptBlobsForFinalize(ctx context.Context, repo *git.Repository, transcript redact.RedactedBytes, state *SessionState) *checkpoint.PrecomputedTranscriptBlobs {
	if transcript.Len() == 0 {
		return nil
	}
	_, span := perf.Start(ctx, "precompute_transcript_blobs")
	defer span.End()
	precomputed, err := checkpoint.PrecomputeTranscriptBlobs(ctx, repo, transcript, state.AgentType)
	if err != nil {
		logging.Warn(ctx, "finalize: precompute transcript blobs failed, falling back to per-checkpoint work",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()),
		)
		return nil
	}
	return precomputed
}

// prepareFinalizeImages applies the image step of the stored-copy pipeline to
// the sanitized full-session transcript at finalize: drop when
// redaction.drop_images is on, else externalize when that is on. It returns
// the transcript to redact, the assets to store with it, and whether assets a
// previous write stored must be kept when this pass produced none.
func prepareFinalizeImages(
	ctx, logCtx context.Context,
	ag agent.Agent,
	state *SessionState,
	transcript []byte,
) (out []byte, finalizeAssets []checkpoint.TranscriptAsset, preserveAssets bool) {
	if settings.IsImageDropEnabled(ctx) {
		// Nothing to preserve: assets an earlier write stored must go when the
		// transcript is rewritten.
		return imageextract.DropImages(transcript), nil, false
	}

	// Externalize inline images BEFORE redaction, mirroring CondenseSession, so the
	// finalized (authoritative, full-session) transcript keeps its placeholders and
	// matching assets instead of re-inlining what condensation lifted out. Opt-in;
	// a no-codec agent or a transcript with no images is a no-op.
	// Whether externalization actually RAN at finalize. When it did not (flag
	// off here even though it may have been on at condensation — e.g. an
	// ENTIRE_EXTERNALIZE_IMAGES env override not inherited by the hook
	// process, or settings toggled mid-session), an empty finalizeAssets means
	// "extraction didn't run", NOT "the transcript has no images" — clearing
	// the previously-stored assets would permanently lose them (the re-inlined
	// base64 is destroyed by redaction below).
	externalizationRan := false
	if settings.IsImageExternalizationEnabled(ctx) {
		rewritten, assets, exErr := extractSessionImages(state.AgentType, transcript)
		if exErr != nil {
			logging.Warn(logCtx, "finalize: image externalization failed; leaving transcript inline",
				slog.String("session_id", state.SessionID),
				slog.String("error", exErr.Error()),
			)
		} else {
			transcript = rewritten
			finalizeAssets = assets
			externalizationRan = true
		}
	}
	// Re-capture sidecar images (e.g. Cursor's SQLite store) so a finalize that
	// rewrites the transcript re-writes them too. When the full transcript differs
	// from the stored (mid-turn) one, writeAssets clears the whole assets/ folder
	// and re-writes only these assets — omitting the sidecar images here would drop
	// what CondenseSession captured. Content-hash names make this idempotent with
	// condensation's write; when the transcript is unchanged, writeAssets is not
	// called and condensation's assets are left intact.
	finalizeAssets = append(finalizeAssets, sidecarSessionImages(ctx, logCtx, ag, state)...)
	// Sidecar capture is best-effort: a transient miss here (sqlite3 locked/timed
	// out) yields no assets. For a sidecar-capable agent, preserve the assets a
	// prior condensation stored rather than letting an empty set clear them.
	_, sidecarCapable := agent.AsSidecarImageProvider(ag)
	return transcript, finalizeAssets, sidecarCapable || !externalizationRan
}

// redactFinalizedTranscript redacts the finalized full-session transcript,
// delegating to redactSessionTranscript so finalize and post-commit condensation
// share one pipeline. That sharing is load-bearing, not tidiness: both store the
// same sanitized, image-externalized bytes for the same session under the same
// prefix-cache key, so a divergence between them would splice a prefix produced
// by one pipeline onto a suffix produced by the other. Going through the same
// function -- including its injectable redactSessionJSONLBytes seam -- makes that
// impossible rather than merely unlikely.
//
// ok=false means abandon this finalize pass, and is returned only for a degraded
// scanner -- the caller keeps TurnCheckpointIDs so a repeated Stop process can
// retry, since the degradation flag is per-process. Any other redaction failure
// drops the transcript and returns ok=true, preserving the rest of the checkpoint
// metadata: hooks have no retry path, and partial metadata beats none.
func redactFinalizedTranscript(
	logCtx context.Context,
	repo *git.Repository,
	sessionID string,
	fullTranscript []byte,
) (transcript redact.RedactedBytes, ok bool) {
	redacted, _, err := redactSessionTranscript(logCtx, repo, sessionID, fullTranscript)
	if err == nil {
		return redacted, true
	}

	if errors.Is(err, redact.ErrScannerDegraded) {
		logging.Warn(logCtx, "finalize: transcript redaction degraded, skipping",
			slog.String("session_id", sessionID),
			slog.String("error", err.Error()),
		)
		return redact.RedactedBytes{}, false
	}

	logging.Warn(logCtx, "finalize: transcript redaction failed, dropping transcript",
		slog.String("session_id", sessionID),
		slog.String("error", err.Error()),
	)
	return redact.RedactedBytes{}, true
}

// errTurnEndDeadline is the cause recorded when the turn-end budget, rather
// than the host cancelling the hook, ends finalize.
var errTurnEndDeadline = errors.New("turn-end finalize deadline exceeded")

// finalizeAllTurnCheckpoints replaces the provisional transcript in each checkpoint
// created during this turn with the full session transcript.
//
// This is called at turn end (stop hook). During the turn, PostCommit wrote whatever
// transcript was available at commit time. Now we have the complete transcript and
// replace it so every checkpoint has the full prompt-to-stop context.
//
// deadline bounds the store open and the checkpoint writes, the steps that
// can wait on a slow remote, and finalize does not start once it has passed;
// the zero time means no deadline.
//
// Returns the number of errors encountered (best-effort: continues processing on error).
// Checkpoints the deadline or a cancellation cut off are not counted: the
// interruption is logged and recorded as capture degradation instead.
//
// Any exit before the writes leaves every checkpoint with its provisional
// transcript, and a failed write leaves its own checkpoint so. Both record
// capture degradation and keep the affected TurnCheckpointIDs: a repeated
// Stop in the same turn retries them, and turn start clears them.
func (s *ManualCommitStrategy) finalizeAllTurnCheckpoints(ctx context.Context, state *SessionState, deadline time.Time) int {
	if len(state.TurnCheckpointIDs) == 0 {
		return 0 // No mid-turn commits to finalize
	}

	logCtx := logging.WithComponent(ctx, "checkpoint")

	logging.Info(logCtx, "finalizing turn checkpoints with full transcript",
		slog.String("session_id", state.SessionID),
		slog.Int("checkpoint_count", len(state.TurnCheckpointIDs)),
	)

	// budgetCtx ends at the deadline or with ctx. Only the entry check and the
	// network phase observe it: local preparation is never cut part-way, but
	// once the budget is spent, nothing it prepares could be written, and its
	// time is the headroom the hook needs to save state before the host kills it.
	budgetCtx := ctx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		budgetCtx, cancel = context.WithDeadlineCause(ctx, deadline, errTurnEndDeadline)
		defer cancel()
	}
	if abandonIfInterrupted(budgetCtx, logCtx, state) {
		return 0
	}

	// Read full transcript from live transcript file, re-resolving the path if the
	// agent relocated it mid-session (e.g., Cursor CLI flat → nested layout change).
	if state.TranscriptPath == "" {
		logging.Warn(logCtx, "finalize: no transcript path, skipping",
			slog.String("session_id", state.SessionID),
		)
		markFinalizeIncomplete(state)
		return 1
	}

	transcriptPath, resolveErr := resolveTranscriptPath(state)
	if resolveErr != nil {
		logging.Warn(logCtx, "finalize: transcript path resolution failed, skipping",
			slog.String("session_id", state.SessionID),
			slog.Any("error", resolveErr),
		)
		markFinalizeIncomplete(state)
		return 1
	}

	ag, _ := agent.GetByAgentType(state.AgentType) //nolint:errcheck // ag may be nil for unknown agent types; ExtractSkillEvents handles nil

	fullTranscript, err := agent.ReadTranscriptFile(transcriptPath)
	if err != nil || len(fullTranscript) == 0 {
		// A late-transcript agent (agy) writes its transcript AFTER the Stop
		// hook, so an empty file here is the placeholder PrepareTranscript
		// materialised when the flush lost the race, not a read failure.
		// Keeping TurnCheckpointIDs lets another Stop in this turn finalize
		// them, but agy usually sends only one, so the checkpoints normally
		// keep their provisional transcripts and the turn reports degraded
		// capture.
		if _, late := agent.AsLateTranscriptWriter(ag); late && err == nil {
			logging.Info(logCtx, "finalize: late-transcript agent has not flushed yet, deferring",
				slog.String("session_id", state.SessionID),
				slog.String("transcript_path", state.TranscriptPath),
				slog.Int("checkpoint_count", len(state.TurnCheckpointIDs)),
			)
			markFinalizeIncomplete(state)
			return 1
		}
		msg := "finalize: empty transcript, skipping"
		if err != nil {
			msg = "finalize: failed to read transcript, skipping"
		}
		logging.Warn(logCtx, msg,
			slog.String("session_id", state.SessionID),
			slog.String("transcript_path", state.TranscriptPath),
			slog.Any("error", err),
		)
		markFinalizeIncomplete(state)
		return 1
	}

	// Open repository (needed for the checkpoint store)
	repo, err := OpenRepository(ctx)
	if err != nil {
		if abandonIfInterrupted(ctx, logCtx, state) {
			return 0
		}
		logging.Warn(logCtx, "finalize: failed to open repository",
			slog.String("error", err.Error()),
		)
		markFinalizeIncomplete(state)
		return 1
	}
	defer repo.Close()

	prompts := readPromptsFromFilesystem(ctx, state)

	// Persist newly extracted events into state (the caller's MutateSessionState
	// saves them); telemetry for them is emitted by the lifecycle turn-end
	// handler, which snapshots state.SkillEvents growth around HandleTurnEnd.
	_, skillEvents := persistNewSkillEvents(state, agent.ExtractSkillEvents(ctx, ag, fullTranscript, 0))

	// Sanitize before externalizing and redacting, matching CondenseSession's
	// sanitize -> externalize -> redact order. Skill events above are extracted from
	// the pre-sanitization bytes because they are session telemetry rather than
	// stored transcript content.
	fullTranscript = agent.SanitizeTranscriptForStorage(ag, fullTranscript)

	// Redact secrets before writing. Checkpoint store methods require
	// pre-redacted in-memory transcript content from callers. The live
	// transcript on disk is still treated as raw/untrusted input, so redact it
	// here before anything is persisted to the metadata branch.
	//
	// On failure: drop the transcript but continue writing checkpoint metadata
	// (files touched, prompts). Hooks run without user interaction
	// so there is no retry path — preserving partial metadata is better than
	// losing everything. Persisting an unredacted transcript would be worse.
	// Run the regex-only pipeline over the transcript — OPF runs later in
	// the pre-push rewrite path, which re-redacts these regex-only blobs
	// and produces OPF-applied (9-layer) commits before the push goes out.
	fullTranscript, finalizeAssets, preserveAssets := prepareFinalizeImages(ctx, logCtx, ag, state, fullTranscript)

	redactedTranscript, redactOK := redactFinalizedTranscript(logCtx, repo, state.SessionID, fullTranscript)
	if !redactOK {
		markFinalizeIncomplete(state)
		return 1
	}

	// Post-commit emits regex-only blobs; the writer joins + redacts
	// via checkpoint.redactedJoinedPrompts. OPF runs later, once per
	// push, in the pre-push rewrite path.
	// The hook store envelope (see hookCheckpointStoreOptions): the transcript
	// finalize targets existing checkpoints whose refs — and, on a partial
	// clone, whose blobs — may live only on the remote (resumed/adopted
	// multi-machine sessions). This loops over every checkpoint of the turn
	// against one store, so both fetch paths need their own memo or a dead
	// network costs the budget N times: gitRefsStore.fetchFailure covers refs,
	// and hookBlobFetcher memoizes an exhausted blob fetch. Neither memo detects
	// a slow remote whose fetches succeed just under budget, so the turn-end
	// deadline (budgetCtx) bounds this network phase as a whole. The preparation
	// above ran under ctx: it is local work, and the deadline exists to stop
	// slow fetches.
	if abandonIfInterrupted(budgetCtx, logCtx, state) {
		return 0
	}
	stores, err := checkpoint.Open(budgetCtx, repo, s.hookCheckpointStoreOptions(budgetCtx))
	if err != nil {
		if abandonIfInterrupted(budgetCtx, logCtx, state) {
			return 0
		}
		logging.Warn(logCtx, "finalize: failed to open checkpoint store",
			slog.String("error", err.Error()),
		)
		markFinalizeIncomplete(state)
		return 1
	}
	// The deadline can pass while Open runs; precompute would then hash the
	// whole transcript for writes that never start.
	if abandonIfInterrupted(budgetCtx, logCtx, state) {
		return 0
	}
	store := stores.Persistent

	precomputed := precomputeTranscriptBlobsForFinalize(logCtx, repo, redactedTranscript, state)

	updateOpts := checkpoint.UpdateOptions{
		SessionID:               state.SessionID,
		Transcript:              redactedTranscript,
		Assets:                  finalizeAssets,
		PreserveAssetsWhenEmpty: preserveAssets,
		Prompts:                 prompts,
		Agent:                   state.AgentType,
		SkillEvents:             skillEvents,
		PrecomputedBlobs:        precomputed,
	}
	errCount, failed, unfinalized := finalizeTurnCheckpointWrites(budgetCtx, logCtx, store, state, updateOpts)
	if unfinalized > 0 {
		state.TurnCheckpointIDs = append(failed, state.TurnCheckpointIDs[len(state.TurnCheckpointIDs)-unfinalized:]...)
		recordFinalizeInterruption(budgetCtx, logCtx, state)
		return errCount
	}
	if errCount > 0 {
		state.TurnCheckpointIDs = failed
		markFinalizeIncomplete(state)
		return errCount
	}

	// Clear turn checkpoint IDs. Do NOT update CheckpointTranscriptStart here — it was
	// already set correctly by PostCommit: condenseAndUpdateState sets it to the total
	// transcript lines when condensing, and carryForwardRemainingFiles resets it to 0
	// when carry-forward is active. Overwriting here would break carry-forward by making
	// sessionHasNewContent think the transcript is fully consumed (no growth).
	state.TurnCheckpointIDs = nil

	return errCount
}

// finalizeTurnCheckpointWrites writes the finalized transcript to each
// checkpoint in state.TurnCheckpointIDs, in order. errCount counts checkpoints
// that failed for reasons other than ctx ending; processing continues past
// them. failed lists those whose write failed, which a retry may still write;
// an invalid ID is counted but not listed. If ctx ends, the loop stops and
// unfinalized is the length of the unprocessed suffix of
// state.TurnCheckpointIDs; it is zero whenever ctx did not end. The caller
// keeps failed and that suffix for a retry.
func finalizeTurnCheckpointWrites(
	ctx context.Context,
	logCtx context.Context,
	store checkpoint.PersistentStore,
	state *SessionState,
	updateOpts checkpoint.UpdateOptions,
) (errCount int, failed []string, unfinalized int) {
	for checkpointIndex, cpIDStr := range state.TurnCheckpointIDs {
		if ctx.Err() != nil {
			return errCount, failed, len(state.TurnCheckpointIDs) - checkpointIndex
		}

		cpID, err := id.NewCheckpointID(cpIDStr)
		if err != nil {
			logging.Warn(logCtx, "finalize: invalid checkpoint ID, skipping",
				slog.String("checkpoint_id", cpIDStr),
				slog.String("error", err.Error()),
			)
			errCount++
			continue
		}

		updateOpts.CheckpointID = cpID
		if err := store.Write(ctx, checkpoint.SessionTranscript(updateOpts)); err != nil {
			if ctx.Err() != nil {
				// Counted as an interruption, but the write may have failed for
				// another reason as the deadline passed; keep that error visible.
				logging.Warn(logCtx, "finalize: checkpoint write failed as the context ended",
					slog.String("checkpoint_id", cpIDStr),
					slog.String("error", err.Error()),
				)
				return errCount, failed, len(state.TurnCheckpointIDs) - checkpointIndex
			}
			logging.Warn(logCtx, "finalize: failed to update checkpoint",
				slog.String("checkpoint_id", cpIDStr),
				slog.String("error", err.Error()),
			)
			errCount++
			failed = append(failed, cpIDStr)
			continue
		}

		logging.Info(logCtx, "finalize: checkpoint updated with full transcript",
			slog.String("checkpoint_id", cpIDStr),
			slog.String("session_id", state.SessionID),
		)
	}
	return errCount, failed, 0
}

// abandonIfInterrupted reports whether ctx has ended, from the turn-end
// deadline or the host cancelling the hook (SIGTERM ends the root context),
// and if so records the interruption with recordFinalizeInterruption.
func abandonIfInterrupted(ctx, logCtx context.Context, state *SessionState) bool {
	if ctx.Err() == nil {
		return false
	}
	recordFinalizeInterruption(ctx, logCtx, state)
	return true
}

// recordFinalizeInterruption marks the turn's capture as degraded and logs why
// ctx ended. The caller keeps the unfinalized TurnCheckpointIDs, so a repeated
// Stop in the same turn can retry them; turn start clears them otherwise,
// leaving their provisional transcripts for good.
func recordFinalizeInterruption(ctx, logCtx context.Context, state *SessionState) {
	markFinalizeIncomplete(state)
	logging.Warn(logCtx, "finalize: interrupted; checkpoints left with provisional transcripts",
		slog.String("session_id", state.SessionID),
		slog.Int("unfinalized_count", len(state.TurnCheckpointIDs)),
		slog.Any("cause", context.Cause(ctx)),
	)
}

// markFinalizeIncomplete records that this turn's checkpoints kept their
// provisional transcripts, so `entire status` reports degraded capture until
// a later Stop finalizes them.
func markFinalizeIncomplete(state *SessionState) {
	now := time.Now().UTC()
	state.CaptureDegradedAt = &now
}

// commitAndParentTrees returns commit's tree and its first parent's, each nil
// when it cannot be read (or, for the parent, when there is none).
func commitAndParentTrees(commit *object.Commit) (headTree, parentTree *object.Tree) {
	if t, err := commit.Tree(); err == nil {
		headTree = t
	}
	if commit.NumParents() > 0 {
		if parent, err := commit.Parent(0); err == nil {
			if t, err := parent.Tree(); err == nil {
				parentTree = t
			}
		}
	}
	return headTree, parentTree
}

// filesChangedInCommit returns the set of files changed in a commit using git diff-tree.
// Uses the git CLI for faster performance vs go-git tree walks (lower constant factors).
// Falls back to go-git tree walk if git diff-tree fails, since an empty result would
// break downstream condensation and carry-forward logic.
func filesChangedInCommit(ctx context.Context, repoDir string, commit *object.Commit, headTree, parentTree *object.Tree) map[string]struct{} {
	var parentHash string
	if commit.NumParents() > 0 {
		parentHash = commit.ParentHashes[0].String()
	}
	result, err := gitops.DiffTreeFiles(ctx, repoDir, parentHash, commit.Hash.String())
	if err != nil {
		logging.Warn(ctx, "post-commit: git diff-tree failed, falling back to tree walk",
			slog.String("commit", commit.Hash.String()),
			slog.String("error", err.Error()),
		)
		return filesChangedInCommitFallback(ctx, headTree, parentTree)
	}
	return result
}

// filesChangedInCommitFallback uses go-git tree walks to compute changed files.
// Slower than git diff-tree but doesn't depend on an external process.
func filesChangedInCommitFallback(ctx context.Context, headTree, parentTree *object.Tree) map[string]struct{} {
	files, err := getAllChangedFilesBetweenTreesSlow(ctx, parentTree, headTree)
	if err != nil {
		logging.Warn(ctx, "post-commit: tree walk fallback also failed; condensation and carry-forward may be affected",
			slog.String("error", err.Error()),
		)
		return make(map[string]struct{})
	}
	result := make(map[string]struct{}, len(files))
	for _, f := range files {
		result[f] = struct{}{}
	}
	return result
}

// carryForwardRemainingFiles starts a fresh checkpoint window for files a
// partial commit left uncommitted (already in state.FilesTouched), so the next
// commit gets its own checkpoint. Nothing is written to git: the files stay in
// the worktree and their recorded hashes in state.TouchedFileHashes.
//
// CheckpointTranscriptStart = 0 is intentional: each checkpoint is self-contained with
// the full transcript. This trades storage efficiency for simplicity:
//   - Pro: Each checkpoint is independently readable without needing to stitch together
//     multiple checkpoints to understand the session history
//   - Con: For long sessions with multiple partial commits, each checkpoint includes
//     the full transcript, which could be large
//
// An alternative would be incremental checkpoints (only new content since last condensation),
// but this would complicate checkpoint retrieval and require careful tracking of dependencies.
//
// StepCount = 1 keeps the session pending (State.HasPendingWork) and routes
// sessionHasNewContent through the stored-transcript check.
func carryForwardRemainingFiles(logCtx context.Context, state *SessionState) {
	state.StepCount = 1
	// Only the displayed window restarts; the token offset stays where the
	// last condensation left it so this checkpoint counts only new tokens.
	state.AdvanceDisplayWindow(0)
	state.CheckpointTranscriptSize = 0
	// Carry-forward deliberately restarts the offset at 0; a pending turn-end
	// advance from before the carry-forward must not re-apply on top of it.
	state.TranscriptOffsetPending = false
	state.LastCheckpointID = ""
	// NOTE: TurnCheckpointIDs is intentionally NOT cleared here. Those checkpoint
	// IDs from earlier in the turn still need finalization with the full transcript
	// when HandleTurnEnd runs at stop time.

	logging.Info(logCtx, "post-commit: carried forward remaining files",
		slog.String("session_id", state.SessionID),
		slog.Int("remaining_files", len(state.FilesTouched)),
	)
}

// getAllChangedFilesBetweenTreesSlow returns a list of all files that differ between two trees.
// This is the slow go-git tree-walk fallback for filesChangedInCommit when
// `git diff-tree` fails.
func getAllChangedFilesBetweenTreesSlow(ctx context.Context, tree1, tree2 *object.Tree) ([]string, error) {
	if tree1 == nil && tree2 == nil {
		return nil, nil
	}

	tree1Hashes := make(map[string]string)
	tree2Hashes := make(map[string]string)

	if tree1 != nil {
		if err := tree1.Files().ForEach(func(f *object.File) error {
			if err := ctx.Err(); err != nil {
				return err //nolint:wrapcheck // Propagating context cancellation
			}
			tree1Hashes[f.Name] = f.Hash.String()
			return nil
		}); err != nil {
			return nil, err //nolint:wrapcheck // Propagating context/iteration error
		}
	}

	if tree2 != nil {
		if err := tree2.Files().ForEach(func(f *object.File) error {
			if err := ctx.Err(); err != nil {
				return err //nolint:wrapcheck // Propagating context cancellation
			}
			tree2Hashes[f.Name] = f.Hash.String()
			return nil
		}); err != nil {
			return nil, err //nolint:wrapcheck // Propagating context/iteration error
		}
	}

	var changed []string

	for path, hash1 := range tree1Hashes {
		if hash2, exists := tree2Hashes[path]; !exists || hash1 != hash2 {
			changed = append(changed, path)
		}
	}

	for path := range tree2Hashes {
		if _, exists := tree1Hashes[path]; !exists {
			changed = append(changed, path)
		}
	}

	return changed, nil
}

// stagedFileSet is the set of staged paths, empty when they can't be listed.
func stagedFileSet(ctx context.Context) map[string]struct{} {
	staged, err := getStagedFiles(ctx)
	if err != nil {
		return map[string]struct{}{}
	}
	return fileSet(staged)
}

// fileSet makes a set of repo-relative paths.
func fileSet(files []string) map[string]struct{} {
	set := make(map[string]struct{}, len(files))
	for _, f := range files {
		set[filepath.ToSlash(f)] = struct{}{}
	}
	return set
}
