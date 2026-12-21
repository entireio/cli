// Package agentimport imports a coding agent's pre-existing local transcripts
// into Entire as read-only, commit-less checkpoints on the v1 metadata branch.
//
// The orchestration (discovery loop, idempotent per-turn IDs, redaction, and
// the checkpoint write) is agent-agnostic and lives here. Each agent plugs in
// an Importer that knows where its transcripts live and how to split one into
// per-user-prompt turns. Claude Code is the only implementation today
// (see claude.go); others register themselves the same way.
package agentimport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/go-git/go-git/v6"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cp "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/redact"
)

// LookbackDays bounds how far back import reaches. Fixed this pass (no flag).
const LookbackDays = 30

// SessionFile is one discovered agent transcript for a repo.
type SessionFile struct {
	Path      string // absolute path to the transcript file
	SessionID string // agent session id (used in checkpoint metadata)
}

// Turn is one user-prompt turn extracted from a session transcript. Line
// offsets are in raw-line space (newline-counted), matching transcript slicing
// and the agent token-usage helpers.
type Turn struct {
	LineStart, LineEnd int
	UUID               string
	Prompt, Model      string
	CreatedAt          time.Time
	// CreatedAtFromModTime reports that CreatedAt is the transcript file's
	// modtime because the transcript records no per-turn time (Cursor,
	// Factory). It changes whenever the file grows, so it must not feed the
	// turn's checkpoint ID.
	CreatedAtFromModTime bool
	// Tokens is this turn's token usage. Every field is a per-turn delta:
	// main-agent fields are scoped to the turn's [LineStart, LineEnd) slice by
	// the token helpers, and SubagentTokens is rescoped from the cumulative
	// snapshot those helpers return to a per-turn increment by
	// rescopeSubagentTokensToDeltas (see linesplit.go). That invariant lets
	// callers sum turns freely: writeSessionState sums them for the session
	// total and each imported checkpoint stores its own turn's delta, so a
	// subagent's tokens are counted exactly once rather than re-added on every
	// turn after it is discovered.
	Tokens *types.TokenUsage
	// CommitSHAs are the commit SHAs (possibly abbreviated) this turn's
	// transcript records creating, in transcript order. Extraction is
	// per-importer (see commitSHAsInRange for Claude Code). Callers must
	// resolve them against the repo before use. Nil when the transcript
	// records no commits (including agents that don't extract them); the
	// anchor then falls back to Options.LinkCommitSHA.
	CommitSHAs []string
}

// Importer is the per-agent seam: it locates an agent's transcripts for a repo
// and splits one into per-turn units. Everything else (idempotency, redaction,
// writing) is handled generically by Run.
type Importer interface {
	// Name is the registry key and the provenance source (e.g. "claude-code").
	Name() string
	// AgentType is the display name stored in checkpoint metadata (e.g. "Claude Code").
	AgentType() types.AgentType
	// Discover returns the agent's transcript files for the repo within the
	// lookback window. overridePath replaces the default transcript dir;
	// sessionFilter, when non-empty, keeps only matching session IDs.
	// Imported turns are pushed with repoRoot's checkpoints, so Discover must
	// return only sessions it can attribute to repoRoot; an agent's per-repo
	// directory is not proof on its own when its path encoding is lossy.
	Discover(repoRoot, overridePath string, now time.Time, sessionFilter []string) ([]SessionFile, error)
	// SplitTurns splits one session's raw transcript bytes into per-turn units.
	SplitTurns(sf SessionFile, full []byte) ([]Turn, error)
}

// importers is the static set of supported agents. Adding an agent is a new
// Importer implementation appended here — no init() / runtime registration.
var importers = []Importer{
	claudeImporter{},
	cursorImporter{},
	piImporter{},
	factoryImporter{},
	codexImporter{},
	copilotImporter{},
}

// All returns every supported importer, sorted by name.
func All() []Importer {
	out := append([]Importer(nil), importers...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Options configures an import run.
type Options struct {
	RepoRoot      string
	OverridePath  string
	SessionFilter []string
	Now           time.Time
	DryRun        bool

	// LinkCommitSHA is the required full hexadecimal fallback commit ID written
	// to imported checkpoint metadata as commit_sha — the commit the UI shows
	// imported sessions against. The caller resolves it (the default branch
	// head; see resolveImportLinkCommitSHA); Run validates the exact
	// commit object and canonicalizes its ID before any writes, even on dry-run
	// or fully skipped imports. A turn whose transcript records a resolvable
	// commit that is an ancestor of this fallback anchors to that real commit
	// instead (see turnAnchorResolver).
	LinkCommitSHA string

	// Progress, when non-nil, receives session/turn progress notifications
	// as Run executes. Nil (the default) reports nothing.
	Progress *Progress

	// ReadRemotes is the ordered checkpoint read-candidate chain (see
	// checkpoint.OpenOptions.ReadRemotes) used by the idempotency listing.
	// Without it the listing reads only origin's tracking refs: turns already
	// on the elected sync remote get re-imported, and turns present solely in
	// origin's stale tracking ref get skipped. Callers resolve it via
	// strategy.CheckpointReadRemotes.
	ReadRemotes []string

	// RemoteRefLister, when set, adds the checkpoint refs present only on the
	// remote (names only, no fetch) to the idempotency listing, so a re-import
	// from a fresh clone skips turns imported elsewhere instead of writing them
	// again (under a new ID format, if the primary has since changed). Callers
	// pass the CLI's ListCheckpointRefsOnRemote.
	RemoteRefLister cp.RemoteRefListFunc
}

// Result summarizes an import run.
type Result struct {
	SessionsScanned int
	TurnsImported   int
	TurnsSkipped    int
	// SessionsCaptured counts sessions left out because Entire captured them
	// live: their state in the repository is not an imported one (see
	// capturedLive). Their turns count as neither imported nor skipped.
	SessionsCaptured int
}

// Progress reports observable events as Run walks sessions and writes turns.
// It is UI-agnostic: Run never prints or logs on its behalf, so rendering
// (a progress bar, log lines, a TUI) is entirely up to the caller. Every
// field is optional, and a nil *Progress (the default) is a no-op — Run's
// behavior is byte-identical whether or not one is supplied.
//
// Invariant: for every turn Run processes, exactly one of TurnWritten or
// TurnSkipped fires — so summing both callbacks' calls across one session
// always equals that session's turnCount (as reported by SessionStart).
type Progress struct {
	// SessionStart fires once per session, after its transcript has been
	// split into turns and before any of them are written. sessionIndex is
	// 0-based against sessionTotal, the number of sessions Discover
	// returned; turnCount is the number of turns split from this session.
	SessionStart func(sessionIndex, sessionTotal int, agentName, sessionID string, turnCount int)
	// TurnWritten fires once per turn Run actually writes to the checkpoint
	// store — never for a turn skipped as already-imported, nor under
	// DryRun (see TurnSkipped for those). turnIndex is 0-based against
	// turnCount, matching the turnCount reported by this turn's
	// SessionStart call.
	TurnWritten func(sessionIndex, turnIndex, turnCount int)
	// TurnSkipped fires once per turn Run processes without writing: a turn
	// already imported (idempotent re-run) or, under DryRun, every turn
	// (dry runs never write). Index semantics match TurnWritten exactly.
	TurnSkipped func(sessionIndex, turnIndex, turnCount int)
}

func (p *Progress) sessionStart(sessionIndex, sessionTotal int, agentName, sessionID string, turnCount int) {
	if p == nil || p.SessionStart == nil {
		return
	}
	p.SessionStart(sessionIndex, sessionTotal, agentName, sessionID, turnCount)
}

func (p *Progress) turnWritten(sessionIndex, turnIndex, turnCount int) {
	if p == nil || p.TurnWritten == nil {
		return
	}
	p.TurnWritten(sessionIndex, turnIndex, turnCount)
}

func (p *Progress) turnSkipped(sessionIndex, turnIndex, turnCount int) {
	if p == nil || p.TurnSkipped == nil {
		return
	}
	p.TurnSkipped(sessionIndex, turnIndex, turnCount)
}

// DeriveCheckpointID produces a stable 12-hex checkpoint ID for an imported
// turn: the git-branch format. Re-importing the same (sessionID, turnUUID)
// yields the same ID, which is how import stays idempotent.
func DeriveCheckpointID(sessionID, turnUUID string) id.CheckpointID {
	sum := sha256.Sum256([]byte(sessionID + "/" + turnUUID))
	return id.MustCheckpointID(hex.EncodeToString(sum[:6])) // 6 bytes = 12 lowercase hex chars
}

// DeriveULIDCheckpointID produces a stable ULID checkpoint ID for an imported
// turn: the git-refs format, which a git-refs checkpoint must use (see
// checkpoint.GenerateCheckpointID). Its timestamp is the turn's createdAt, so
// imported IDs sort by when the turn happened; re-importing the same turn
// yields the same ID.
func DeriveULIDCheckpointID(sessionID, turnUUID string, createdAt time.Time) (id.CheckpointID, error) {
	cid, err := id.DeriveULID(createdAt, []byte(sessionID+"/"+turnUUID))
	if err != nil {
		return id.EmptyCheckpointID, fmt.Errorf("derive checkpoint ID for turn %s: %w", turnUUID, err)
	}
	return cid, nil
}

// turnCheckpointID returns the ID a turn is stored under, in the format of the
// store it is written to, and whether that checkpoint already exists. A turn
// already imported in either format keeps that ID, so a re-import after the
// primary changed (git-branch to git-refs or back) skips it rather than writing
// a duplicate in the other format.
func turnCheckpointID(sessionID string, turn Turn, ulids bool, existing map[string]bool) (id.CheckpointID, bool, error) {
	legacy := DeriveCheckpointID(sessionID, turn.UUID)
	if existing[legacy.String()] {
		return legacy, true, nil
	}
	idTime := turn.CreatedAt
	if turn.CreatedAtFromModTime {
		idTime = time.Time{} // epoch: a growing file must not re-derive older turns' IDs
	}
	cid, err := DeriveULIDCheckpointID(sessionID, turn.UUID, idTime)
	if err == nil && existing[cid.String()] {
		return cid, true, nil
	}
	if !ulids {
		return legacy, false, nil
	}
	if err != nil {
		return id.EmptyCheckpointID, false, err
	}
	return cid, false, nil
}

// Run imports the given agent's transcripts (within the lookback window) as
// read-only checkpoints (Kind "imported") in the configured checkpoint store,
// with IDs in that store's format. It is idempotent: turns whose deterministic
// ID already exists are skipped.
func Run(ctx context.Context, repo *git.Repository, imp Importer, opts Options) (Result, error) {
	var res Result
	validatedAnchor, err := ValidateAnchorCommit(repo, opts.LinkCommitSHA)
	if err != nil {
		return res, err
	}
	// opts is a value, so this cannot surprise a caller reusing its Options.
	opts.LinkCommitSHA = validatedAnchor
	files, err := imp.Discover(opts.RepoRoot, opts.OverridePath, opts.Now, opts.SessionFilter)
	if err != nil {
		return res, fmt.Errorf("discover %s sessions: %w", imp.Name(), err)
	}

	settleCheckpointBackend(ctx, opts.DryRun)
	stores, err := cp.Open(ctx, repo, cp.OpenOptions{ReadRemotes: opts.ReadRemotes, RemoteRefLister: opts.RemoteRefLister})
	if err != nil {
		return res, fmt.Errorf("open checkpoint store: %w", err)
	}
	existing := make(map[string]bool)
	if infos, listErr := stores.Persistent.List(cp.WithRemoteListDiscovery(ctx)); listErr == nil {
		for _, in := range infos {
			existing[in.CheckpointID.String()] = true
		}
	}

	// One resolver per Run: it lazily walks and memoizes opts.LinkCommitSHA's
	// ancestor set the first time a turn actually carries a candidate, so a
	// whole import run pays for at most one history walk, not one per turn.
	anchorResolver := newTurnAnchorResolver(repo, opts.LinkCommitSHA, opts.Now)

	// Resolve the importer's git identity once per run (not per turn):
	// checkpoint commits otherwise carry an empty author, which the
	// GitHub->mirror ingestion path falls back to when it has no pusher
	// identity for imported sessions, leaving them unattributed.
	authorName, authorEmail := cp.GetGitAuthorFromRepo(repo)

	si := &sessionImporter{
		stores:      stores,
		imp:         imp,
		opts:        opts,
		existing:    existing,
		anchors:     anchorResolver,
		authorName:  authorName,
		authorEmail: authorEmail,
		res:         &res,
		sessions:    len(files),
	}
	for sessionIndex, sf := range files {
		// Stop before reading and splitting the next transcript.
		if err := ctx.Err(); err != nil {
			return res, err //nolint:wrapcheck // propagate context cancellation
		}
		res.SessionsScanned++
		if err := si.importSession(ctx, sessionIndex, sf); err != nil {
			return res, err
		}
	}
	return res, nil
}

// sessionImporter holds what every session of one Run shares, and the Result
// it adds each session's turns to.
type sessionImporter struct {
	stores      *cp.Stores
	imp         Importer
	opts        Options
	existing    map[string]bool
	anchors     *turnAnchorResolver
	authorName  string
	authorEmail string
	res         *Result
	sessions    int
}

// importSession imports the turns of the session in sf, the sessionIndex-th of
// the run.
func (si *sessionImporter) importSession(ctx context.Context, sessionIndex int, sf SessionFile) error {
	// Checked again under the session's lock (importLocked); this one saves
	// reading and redacting the transcript, and covers dry runs.
	if capturedLive(existingSessionState(ctx, si.opts.RepoRoot, sf.SessionID)) {
		si.res.SessionsCaptured++
		return nil
	}
	full, readErr := os.ReadFile(sf.Path)
	if readErr != nil {
		return fmt.Errorf("read %s: %w", sf.Path, readErr)
	}
	turns, splitErr := si.imp.SplitTurns(sf, full)
	if splitErr != nil {
		return fmt.Errorf("split %s session %s: %w", si.imp.Name(), sf.SessionID, splitErr)
	}
	si.opts.Progress.sessionStart(sessionIndex, si.sessions, string(si.imp.AgentType()), sf.SessionID, len(turns))

	if si.opts.DryRun {
		// Writes nothing, so it neither redacts, nor reads the session's
		// checkpoint list, nor takes its lock.
		_, err := si.importTurns(ctx, sessionIndex, sf, turns, redact.RedactedBytes{}, &session.State{})
		return err
	}

	// Redact the session transcript once and reuse it for every turn's
	// checkpoint (each turn stores the full session transcript with its own
	// CheckpointTranscriptStart). Redacting per turn would be O(turns).
	// Only when a turn will be written, so a fully-skipped file pays nothing,
	// and before the session's state lock is taken, so the lock is held for
	// the checkpoint writes alone.
	var red redact.RedactedBytes
	if anyTurnToWrite(sf.SessionID, turns, si.stores.PrimaryIsRefs(), si.existing) {
		// Sanitize before redacting, like every other path that stores a
		// transcript. Import reads raw third-party rollouts, so for Codex
		// sessions this is where the encrypted payloads would otherwise be
		// handed to the redaction layers — which then scan megabytes of
		// base64 ciphertext only for the store to discard it.
		r, rerr := redact.JSONLBytes(cp.DropImagesIfEnabled(ctx, cp.SanitizeTranscriptForAgentType(si.imp.AgentType(), full)))
		if rerr != nil {
			return fmt.Errorf("redact %s transcript: %w", sf.SessionID, rerr)
		}
		red = r
	}
	return si.importLocked(ctx, sessionIndex, sf, turns, red)
}

// importLocked writes the session's turns and records them in its state.
//
// Under the session's state lock, so a checkpoint another process records
// meanwhile (attach, a commit's condensation) cannot fall between a turn's
// predecessor and its place in the list, or be dropped when the merged list
// is saved, and a session a hook starts capturing meanwhile is left out. A
// lock that cannot be taken fails the import; running it again skips the
// turns already written.
func (si *sessionImporter) importLocked(ctx context.Context, sessionIndex int, sf SessionFile, turns []Turn, red redact.RedactedBytes) error {
	importAndRecord := func() error {
		existing := existingSessionState(ctx, si.opts.RepoRoot, sf.SessionID)
		if capturedLive(existing) {
			si.res.SessionsCaptured++
			for turnIndex := range turns {
				si.opts.Progress.turnSkipped(sessionIndex, turnIndex, len(turns))
			}
			return nil
		}
		var history session.State
		if existing != nil {
			history.CheckpointIDs = existing.CheckpointIDs
		}
		processed, importErr := si.importTurns(ctx, sessionIndex, sf, turns, red, &history)
		// Track A: surface this session in `entire session list`, also when
		// a turn failed: the turns written before it are the session's
		// checkpoints, and its list must name them. Best-effort — the
		// read-only checkpoints are the primary artifact, so a state-write
		// failure must not abort the import. Not canceled with ctx: a
		// Ctrl-C stops the turns, not the record of those written.
		if serr := writeSessionState(context.WithoutCancel(ctx), si.imp, sf, turns[:processed], processed == len(turns), history.CheckpointIDs, si.opts.RepoRoot); serr != nil {
			// Warn, not Debug: the user-visible symptom is an imported
			// session missing from `entire sessions list` after a
			// successful-looking import. Not aborting is correct (the
			// checkpoints are the primary artifact); not telling is not.
			logging.Warn(ctx, "import: failed to write imported session state; session will not appear in 'entire sessions list'",
				"sessionID", sf.SessionID, "error", serr.Error())
		}
		return importErr
	}
	locked := false
	err := withSessionStateLock(ctx, si.opts.RepoRoot, sf.SessionID, func() error {
		locked = true
		return importAndRecord()
	})
	if err != nil && !locked {
		return fmt.Errorf("lock session %s for import: %w", sf.SessionID, err)
	}
	return err
}

// importTurns writes the session's turns and builds its checkpoint list in
// history: what history already lists (an earlier import, and checkpoints
// added since, by attach for example), then every turn's checkpoint in order,
// skipped ones included. A turn already listed keeps its place; a new one
// follows the list's last entry. It returns how many turns it finished, so a
// failed turn and those after it stay out of the session's state.
func (si *sessionImporter) importTurns(ctx context.Context, sessionIndex int, sf SessionFile, turns []Turn, red redact.RedactedBytes, history *session.State) (int, error) {
	for turnIndex, turn := range turns {
		// Ctrl-C must stop the import, and per turn rather than per session:
		// one session can carry hundreds of turns, each a checkpoint write.
		// The store guards its create path too, but only this stops the
		// per-turn work leading up to it, and it is the only brake at all
		// under DryRun, which never writes.
		if err := ctx.Err(); err != nil {
			return turnIndex, err //nolint:wrapcheck // propagate context cancellation
		}
		cid, exists, cidErr := turnCheckpointID(sf.SessionID, turn, si.stores.PrimaryIsRefs(), si.existing)
		if cidErr != nil {
			return turnIndex, cidErr
		}
		previous := history.PreviousCheckpointIDFor(cid)
		switch {
		case exists:
			si.res.TurnsSkipped++
			si.opts.Progress.turnSkipped(sessionIndex, turnIndex, len(turns))
		case si.opts.DryRun:
			si.res.TurnsImported++ // counts what would import
			si.opts.Progress.turnSkipped(sessionIndex, turnIndex, len(turns))
		default:
			anchor, fromCandidate := si.anchors.resolve(ctx, turn.CommitSHAs)
			if len(turn.CommitSHAs) > 0 && !fromCandidate {
				logging.Debug(ctx, "import: turn anchor fell back",
					"sessionID", sf.SessionID, "turnUUID", turn.UUID, "candidates", len(turn.CommitSHAs))
			}
			if err := writeTurn(ctx, si.stores, si.imp, cid, previous, sf, red, turn, anchor, si.authorName, si.authorEmail); err != nil {
				return turnIndex, err
			}
			si.existing[cid.String()] = true
			si.res.TurnsImported++
			si.opts.Progress.turnWritten(sessionIndex, turnIndex, len(turns))
		}
		history.RecordCheckpointID(cid)
	}
	return len(turns), nil
}

// anyTurnToWrite reports whether import would write one of turns: one whose
// checkpoint does not exist yet. A turn whose ID cannot be derived counts, so
// the import loop reports the error.
func anyTurnToWrite(sessionID string, turns []Turn, ulids bool, existing map[string]bool) bool {
	for _, turn := range turns {
		if _, exists, err := turnCheckpointID(sessionID, turn, ulids, existing); err != nil || !exists {
			return true
		}
	}
	return false
}

// withSessionStateLock runs fn holding the session's state lock in the
// repository at repoRoot, the lock every session state mutation takes.
func withSessionStateLock(ctx context.Context, repoRoot, sessionID string, fn func() error) error {
	commonDir, err := gitdir.CommonDirForWorktree(ctx, repoRoot)
	if err != nil {
		return fmt.Errorf("resolve git common dir for %s: %w", repoRoot, err)
	}
	return strategy.WithSessionStateLocks(ctx, sessionID, []string{commonDir}, fn) //nolint:wrapcheck // fn's errors pass through unchanged
}

// existingSessionState is the session's state in this repository, or nil
// when it has none or it cannot be read.
func existingSessionState(ctx context.Context, repoRoot, sessionID string) *session.State {
	store, err := session.NewStateStoreForWorktree(ctx, repoRoot)
	if err != nil {
		return nil
	}
	state, err := store.Load(ctx, sessionID)
	if err != nil {
		return nil
	}
	return state
}

// capturedLive reports a session Entire captured itself into a checkpoint: its
// state is not an imported one (hooks or `session attach` made it) and lists a
// checkpoint or has moved its transcript offsets past one (a state saved by a
// CLI older than the list). A session's first checkpoint stores its transcript
// from the start, turns from before Entire saw it included, so import leaves
// such a session out rather than store those turns a second time and chain
// them after checkpoints of later turns. A live state with no checkpoint yet
// (a session that has not changed a file) is imported, and its list takes the
// imported turns, so its next checkpoint follows them. Once the state is gone
// (an ended session's state expires after session.StaleSessionThreshold)
// import cannot tell, and imports the session.
func capturedLive(state *session.State) bool {
	return state != nil && !state.Kind.IsImported() &&
		(len(state.CheckpointIDs) > 0 || state.TokenStart() > 0 || state.CheckpointTranscriptStart > 0)
}

// writeSessionState upserts a local session.State so an imported session shows
// up in `entire session list`. It is Kind-gated (KindImported), never sets
// BaseCommit (imports are commit-less and must not be pinned to HEAD), and uses
// the transcript's own timestamps — the forward-compat contract that keeps a
// later commit-SHA link purely additive. It never touches a state with a
// checkpoint of its own (capturedLive): import leaves those sessions out
// before it writes a turn, and this is the backstop. A live state with no
// checkpoint yet takes only the list, so its next checkpoint follows the
// imported turns. An incomplete pass (complete false: the import stopped
// before its last turn) treats an existing imported state the same way, since
// turns covers only a prefix of the session and would roll back the totals an
// earlier, complete import recorded. The store
// is scoped to repoRoot — the repo being imported into — never the process
// CWD. The caller holds the session's state lock.
func writeSessionState(ctx context.Context, imp Importer, sf SessionFile, turns []Turn, complete bool, checkpointIDs []id.CheckpointID, repoRoot string) error {
	if len(turns) == 0 || len(checkpointIDs) == 0 {
		return nil
	}
	store, err := session.NewStateStoreForWorktree(ctx, repoRoot)
	if err != nil {
		return fmt.Errorf("open session state store: %w", err)
	}
	existing, err := store.Load(ctx, sf.SessionID)
	if err != nil {
		return fmt.Errorf("load session state %s: %w", sf.SessionID, err)
	}
	if capturedLive(existing) {
		return nil
	}
	if existing != nil && (!existing.Kind.IsImported() || !complete) {
		// A live session with no checkpoint yet, or an imported one this
		// pass did not cover in full: keep everything but the list.
		if slices.Equal(existing.CheckpointIDs, checkpointIDs) {
			return nil
		}
		existing.CheckpointIDs = checkpointIDs
		if err := store.Save(ctx, existing); err != nil {
			return fmt.Errorf("save session state %s: %w", sf.SessionID, err)
		}
		return nil
	}

	var started, ended time.Time
	var tokens *types.TokenUsage
	model := ""
	for _, turn := range turns {
		if !turn.CreatedAt.IsZero() {
			if started.IsZero() || turn.CreatedAt.Before(started) {
				started = turn.CreatedAt
			}
			if turn.CreatedAt.After(ended) {
				ended = turn.CreatedAt
			}
		}
		if turn.Model != "" {
			model = turn.Model
		}
		// turn.Tokens holds per-turn deltas for every field, including
		// SubagentTokens (rescoped from a cumulative snapshot in
		// rescopeSubagentTokensToDeltas — see the Turn.Tokens doc). Summing
		// them therefore yields the correct session total: main-agent fields
		// add up, and the subagent deltas sum back to the final cumulative
		// subagent snapshot exactly once instead of being multiplied by the
		// number of turns after each subagent was first discovered.
		tokens = types.AddTokenUsage(tokens, turn.Tokens)
	}
	if started.IsZero() {
		// No usable per-turn timestamps (some Codex lines): fall back to the
		// transcript file mtime so the row still sorts sensibly. Never "now".
		if fi, statErr := os.Stat(sf.Path); statErr == nil {
			started = fi.ModTime()
			ended = started
		}
	}
	state := &session.State{
		SessionID:           sf.SessionID,
		Kind:                session.KindImported,
		AgentType:           imp.AgentType(),
		ModelName:           model,
		StartedAt:           started,
		EndedAt:             &ended,
		Phase:               session.PhaseEnded,
		LastInteractionTime: &ended,
		StepCount:           len(turns),
		TokenUsage:          tokens,
		LastPrompt:          session.TruncatePromptForStorage(turns[len(turns)-1].Prompt),
		LastCheckpointID:    checkpointIDs[len(checkpointIDs)-1],
		// The imported turns merged into the list the state already had.
		CheckpointIDs: checkpointIDs,
	}
	if err := store.Save(ctx, state); err != nil {
		return fmt.Errorf("save imported session state %s: %w", sf.SessionID, err)
	}
	return nil
}

func writeTurn(ctx context.Context, stores *cp.Stores, imp Importer, cid, previous id.CheckpointID, sf SessionFile, red redact.RedactedBytes, turn Turn, anchorCommitSHA, authorName, authorEmail string) error {
	if err := stores.Persistent.Write(ctx, cp.Session(cp.WriteOptions{
		CheckpointID:              cid,
		SessionID:                 sf.SessionID,
		CreatedAt:                 turn.CreatedAt,
		Strategy:                  "import",
		Kind:                      string(session.KindImported),
		Agent:                     imp.AgentType(),
		Model:                     turn.Model,
		Transcript:                red,
		Prompts:                   []string{turn.Prompt},
		CheckpointsCount:          1,
		CheckpointTranscriptStart: turn.LineStart,
		PreviousCheckpointID:      &previous,
		TokenUsage:                turn.Tokens,
		CommitSHA:                 anchorCommitSHA,
		AuthorName:                authorName,
		AuthorEmail:               authorEmail,
	})); err != nil {
		return fmt.Errorf("write imported checkpoint %s: %w", cid, err)
	}
	return nil
}

// settleCheckpointBackend settles (and records) the backend before the first
// write, as a turn's setup would: otherwise a fetch that brings in the v1
// branch before the first prompt could decide git-branch and strand these refs
// checkpoints. A dry run writes nothing, so it records nothing either.
func settleCheckpointBackend(ctx context.Context, dryRun bool) {
	if !dryRun {
		strategy.EnsureCheckpointBackendDecided(ctx)
	}
}
