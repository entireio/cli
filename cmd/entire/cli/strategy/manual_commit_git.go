package strategy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/perf"

	"github.com/go-git/go-git/v6"
)

// SaveStep records a turn-end step in session state: it merges the step's
// files into FilesTouched, records their content hashes (TouchedFileHashes),
// and accumulates token usage. Nothing is written to git — the transcript and
// files are read from disk again when a commit condenses the session.
func (s *ManualCommitStrategy) SaveStep(ctx context.Context, step StepContext) error {
	_, err := s.SaveTurnStep(ctx, step)
	return err
}

// StepResult is what SaveTurnStep recorded of a turn-end step.
type StepResult struct {
	// FilesRecorded: the step's files were recorded, and the step counted
	// (StepCount) unless it was SameTurn.
	FilesRecorded bool
	// TokensRecorded: the step's tokens were recorded, or are the token
	// ledger's to record at the turn-end transition.
	TokensRecorded bool
}

// SaveTurnStep is SaveStep, reporting what it recorded. A step in a worktree
// that gets no record (recordUnhomedStepTokens) records only its tokens, and
// one with no work records nothing, so a turn spanning worktrees counts its
// step at the first worktree that records files and passes its tokens to the
// first that takes them.
func (s *ManualCommitStrategy) SaveTurnStep(ctx context.Context, step StepContext) (StepResult, error) {
	var result StepResult
	_, openRepoSpan := perf.Start(ctx, "open_repository")
	repo, err := OpenRepository(ctx)
	if err != nil {
		openRepoSpan.RecordError(err)
		openRepoSpan.End()
		return result, fmt.Errorf("failed to open git repository: %w", err)
	}
	defer repo.Close()
	openRepoSpan.End()

	sessionID := filepath.Base(step.MetadataDir)

	// Initialize the session if no state exists yet. Done outside
	// MutateSessionState because the helper bails with ErrStateNotFound on
	// missing state — initialization establishes the file the helper will
	// then mutate under lock.
	if err := s.ensureSessionInitialized(ctx, repo, sessionID, step.AgentType); err != nil {
		return result, err
	}

	// Hash the step's files before taking the session lock: it is a git
	// subprocess, and the lock serializes every hook of this session.
	worktreeRoot := step.WorktreeRoot
	if worktreeRoot == "" {
		if worktreeRoot, err = paths.WorktreeRoot(ctx); err != nil {
			return result, fmt.Errorf("failed to get worktree root: %w", err)
		}
	} else {
		// The base comes from that worktree's HEAD, not the hook's.
		stepRepo, openErr := gitrepo.OpenPath(worktreeRoot)
		if openErr != nil {
			return result, fmt.Errorf("failed to open the step's worktree: %w", openErr)
		}
		defer stepRepo.Close()
		repo = stepRepo
	}
	changedFiles := make([]string, 0, len(step.ModifiedFiles)+len(step.NewFiles))
	changedFiles = append(changedFiles, step.ModifiedFiles...)
	changedFiles = append(changedFiles, step.NewFiles...)
	_, hashSpan := perf.Start(ctx, "hash_touched_files")
	stepFileHashes := hashTouchedFiles(ctx, worktreeRoot, changedFiles)
	hashSpan.End()
	// Untracked files the agent created in an earlier turn and has since
	// removed: git status reports no deletion for them (see
	// untrackedDeletionCandidates). Resolved outside the lock like hashing.
	untrackedGone := s.untrackedDeletionCandidates(ctx, worktreeRoot, sessionID, changedFiles, step.DeletedFiles)
	// A staged-then-removed file (git status "AD") arrives as a deletion, but
	// the next commit adds its staged blob; see stagedOnlyDeletions.
	recordedDeletions := withoutPaths(step.DeletedFiles, stagedOnlyDeletions(ctx, worktreeRoot, step.DeletedFiles))

	mutErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
		result = StepResult{}
		// A step in a worktree other than the session's home records into
		// that worktree's entry (see enterWorktreeView), never the home's.
		leave, inView := enterStepWorktree(ctx, state, worktreeRoot)
		switch {
		case inView:
			defer leave()
			if state.BaseCommit == "" {
				if head, headErr := repo.Head(); headErr == nil {
					state.BaseCommit = head.Hash().String()
				}
			}
		case !homedAt(state, worktreeRoot) && !homeMovedTo(ctx, state, worktreeRoot):
			result.TokensRecorded = step.TokenUsage != nil
			return recordUnhomedStepTokens(ctx, state, step, worktreeRoot)
		}
		invalidateStaleSubagentSnapshot(&step, state)
		if err := syncBaseCommitToHead(ctx, repo, state); err != nil {
			return err
		}

		// A step whose every changed path is a phantom (named by the transcript
		// but absent from the worktree) and that deletes nothing records no
		// work. Counting it would leave StepCount > 0 with nothing a commit can
		// match, so the session would stay pending (HasPendingWork) until doctor
		// or the stale sweep. Skip it like an empty step, before anything is
		// counted.
		if !stepHasWork(worktreeRoot, changedFiles, step.DeletedFiles) {
			logging.Info(logging.WithComponent(ctx, "checkpoint"), "checkpoint skipped (no changes)",
				slog.String("strategy", "manual-commit"),
				slog.String("checkpoint_type", "session"),
				slog.Int("checkpoint_count", state.StepCount),
				slog.Int("phantom_files", len(changedFiles)),
			)
			return ErrMutationSkip
		}

		// LastCheckpointID is intentionally NOT cleared here. It is set during
		// condensation and used by handleAmendCommitMsg to restore checkpoint
		// trailers on amend operations.
		result = StepResult{FilesRecorded: true, TokensRecorded: true}
		if !step.SameTurn {
			state.StepCount++
		}
		state.FilesTouched = mergeFilesTouched(state.FilesTouched, step.ModifiedFiles, step.NewFiles, step.DeletedFiles)
		applyTouchedFileHashes(state, changedFiles, stepFileHashes, recordedDeletions)
		recordUntrackedDeletions(worktreeRoot, state, untrackedGone)
		dropPhantomFilesTouched(worktreeRoot, state, changedFiles)
		if state.StepCount == 1 {
			state.TranscriptIdentifierAtStart = step.StepTranscriptIdentifier
		}
		if !state.TokenLedger.IsActive() {
			// A ledger session's tokens are read at the turn-end transition.
			applyTurnTokenUsage(state, step.TokenUsage)
		}

		logCtx := logging.WithComponent(ctx, "checkpoint")
		logging.Info(logCtx, "checkpoint saved",
			slog.String("strategy", "manual-commit"),
			slog.String("checkpoint_type", "session"),
			slog.Int("checkpoint_count", state.StepCount),
			slog.Int("modified_files", len(step.ModifiedFiles)),
			slog.Int("new_files", len(step.NewFiles)),
			slog.Int("deleted_files", len(step.DeletedFiles)),
			slog.Int("files_touched", len(state.FilesTouched)),
		)
		return nil
	})
	if errors.Is(mutErr, ErrStateNotFound) {
		return StepResult{}, nil
	}
	if mutErr != nil {
		return StepResult{}, mutErr
	}
	return result, nil
}

// recordUnhomedStepTokens handles a turn-end step in a worktree other than
// the session's home that has no entry of its own there: the worktree could
// not be marked, it shares the home's ID, or it is an unregistered checkout
// sharing the repository through commondir (git never lists one, so only the
// main worktree gets the empty ID's entry). Recording its files as the home's
// would claim another tree's files and move the home's base to that tree's
// HEAD, so they are not recorded. The turn's tokens are the session's wherever
// it ran, so they are kept as for a turn that changed no files.
func recordUnhomedStepTokens(ctx context.Context, state *SessionState, step StepContext, worktreeRoot string) error {
	logging.Warn(logging.WithComponent(ctx, "checkpoint"), "turn-end step in another worktree has no record of its own; files not recorded",
		slog.String("session_id", state.SessionID),
		slog.String("worktree", worktreeRoot),
		slog.String("home", state.WorktreePath))
	invalidateStaleSubagentSnapshot(&step, state)
	if step.TokenUsage == nil || state.TokenLedger.IsActive() {
		return ErrMutationSkip
	}
	applyTurnTokenUsage(state, step.TokenUsage)
	return nil
}

func invalidateStaleSubagentSnapshot(step *StepContext, state *SessionState) {
	step.TokenUsage = withoutStaleSubagentSnapshot(step.TokenUsage, step.SubagentLedgerVersion, state)
}

// withoutStaleSubagentSnapshot drops usage's child aggregate when it was
// computed against a subagent ledger version other than the one state holds.
func withoutStaleSubagentSnapshot(usage *agent.TokenUsage, ledgerVersion *uint64, state *SessionState) *agent.TokenUsage {
	if ledgerVersion == nil || usage == nil || state.SubagentLedgerVersion == *ledgerVersion {
		return usage
	}
	// Keep valid main-agent deltas but never persist a child aggregate
	// computed against an older authoritative inventory.
	return types.WithClearedSubagentTokens(usage, false)
}

// applyTurnTokenUsage records one turn's token usage on state: it adds the
// per-turn counters to both the session total (TokenUsage) and the pending
// checkpoint window (CheckpointTokenUsage), and rescopes the window's
// cumulative SubagentTokens against the baseline. SaveStep and
// ApplyTurnTokenUsage (turns that change no files) both go through
// here, so a turn is accounted the same way whichever path records it. A nil
// usage is a no-op.
func applyTurnTokenUsage(state *SessionState, usage *agent.TokenUsage) {
	if usage == nil {
		return
	}
	state.TokenUsage = accumulateTokenUsage(state.TokenUsage, usage)
	state.CheckpointTokenUsage = accumulateTokenUsage(state.CheckpointTokenUsage, usage)
	// usage.SubagentTokens is a cumulative-since-session-start
	// snapshot (agent IDs are discovered from the full transcript and each
	// subagent's own transcript is re-read from its start on every call —
	// see CalculateTotalTokenUsage in the claudecode/factoryaidroid
	// packages), not a per-step delta like the rest of TokenUsage.
	// accumulateTokenUsage already replaces (rather than adds) the
	// SubagentTokens field for that reason, so state.TokenUsage ends up
	// correctly holding the latest cumulative total. CheckpointTokenUsage
	// additionally needs rescoping to "since last condensation" by
	// subtracting the baseline captured at the last reset, otherwise the
	// full cumulative subagent total would be reported again at every
	// checkpoint instead of just this checkpoint's share.
	//
	// Derive the checkpoint delta FRESH each call from the session-wide
	// cumulative (state.TokenUsage.SubagentTokens) minus the baseline —
	// do NOT mutate CheckpointTokenUsage.SubagentTokens in place. A later
	// step in the same window can carry usage != nil but
	// SubagentTokens == nil (the subagent transcript was cleaned up, so
	// CalculateTotalTokenUsage returned APICallCount==0 and left it nil);
	// accumulateTokenUsage then leaves CheckpointTokenUsage.SubagentTokens
	// at its already-rescoped value, and re-subtracting the baseline from
	// that would double-subtract and (via clampSubtract) shrink or zero a
	// real subagent total. Recomputing from the session-wide cumulative
	// is idempotent regardless of whether this step carried a snapshot.
	if state.CheckpointTokenUsage != nil && state.TokenUsage != nil {
		complete := state.TokenUsage.SubagentTokensComplete
		switch {
		case complete != nil && !*complete:
			state.CheckpointTokenUsage = types.WithClearedSubagentTokens(state.CheckpointTokenUsage, false)
		case state.SubagentTokensBaselineComplete != nil && !*state.SubagentTokensBaselineComplete:
			// A known-incomplete baseline cannot yield an exact delta, even
			// when the current inventory has become complete again.
			state.CheckpointTokenUsage = types.WithClearedSubagentTokens(state.CheckpointTokenUsage, false)
		default:
			state.CheckpointTokenUsage.SubagentTokens = types.SubtractTokenUsage(
				state.TokenUsage.SubagentTokens, state.SubagentTokensBaseline)
			if complete != nil {
				value := *complete
				state.CheckpointTokenUsage.SubagentTokensComplete = &value
			}
		}
	}
}

// ensureSessionInitialized creates the session state file if it doesn't yet
// exist (or has empty BaseCommit). Idempotent: the existence check and the
// create both happen inside initializeSession's session gate so a concurrent
// turn-start hook can't slip a richer state in between, only to have it
// overwritten with blank fields.
func (s *ManualCommitStrategy) ensureSessionInitialized(ctx context.Context, repo *git.Repository, sessionID string, agentTypeHint types.AgentType) error {
	state, err := s.loadSessionState(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to load session state: %w", err)
	}
	agentType := resolveAgentType(agentTypeHint, state)
	if err := s.initializeSession(ctx, repo, sessionID, agentType, "", "", ""); err != nil {
		return fmt.Errorf("failed to initialize session: %w", err)
	}
	return nil
}

// mergeFilesTouched merges multiple file lists into existing touched files, deduplicating.
// All paths are normalized to forward slashes for platform-agnostic storage.
func mergeFilesTouched(existing []string, fileLists ...[]string) []string {
	seen := make(map[string]bool)
	for _, f := range existing {
		seen[filepath.ToSlash(f)] = true
	}

	for _, list := range fileLists {
		for _, f := range list {
			seen[filepath.ToSlash(f)] = true
		}
	}

	result := make([]string, 0, len(seen))
	for f := range seen {
		result = append(result, f)
	}

	// Sort for deterministic output
	sort.Strings(result)
	return result
}

// EnsureSessionExists creates sessionID's state when missing, for producers
// that record subagent task records before the parent session has a turn.
func (s *ManualCommitStrategy) EnsureSessionExists(ctx context.Context, sessionID string, agentType types.AgentType) error {
	repo, err := OpenRepository(ctx)
	if err != nil {
		return fmt.Errorf("failed to open git repository: %w", err)
	}
	defer repo.Close()
	return s.ensureSessionInitialized(ctx, repo, sessionID, agentType)
}

// launchStubTaskRecord returns the launch-shaped subset of rec — exactly the
// fields recordInFlightTaskLaunch would have stubbed — for producers that
// create the record at completion time (foreground tasks, Droid Workers).
func launchStubTaskRecord(rec session.TaskRecord) session.TaskRecord {
	return session.TaskRecord{
		ToolUseID:             rec.ToolUseID,
		AgentID:               rec.AgentID,
		StartedAt:             rec.StartedAt,
		Background:            rec.Background,
		SubagentType:          rec.SubagentType,
		TaskDescription:       rec.TaskDescription,
		TranscriptUnavailable: rec.TranscriptUnavailable,
	}
}

// applyTaskRecordCompletion attaches a completed task's results to its record
// and to the session: files merge into FilesTouched (invariant: carry-forward
// and PostCommit gating must see task files). They carry no recorded hash, so
// commit decisions match them by name. The record itself is what condensation triggers key on
// (State.HasTaskContent), so a zero-file read-only completion needs no
// separate counter.
// Callers must pre-merge rec.Files with any existing record's files — this
// overwrites live.Files rather than merging.
func applyTaskRecordCompletion(state *SessionState, rec session.TaskRecord) error {
	live := state.FindTaskRecord(rec.ToolUseID)
	if live == nil {
		return fmt.Errorf("no task record for tool use %s", rec.ToolUseID)
	}
	live.Files = mergeFilesTouched(nil, rec.Files)
	// A completion with no path (e.g. a later Worker turn whose transcript ref
	// is empty) must not erase an earlier turn's declared path.
	if rec.DeclaredTranscriptPath != "" {
		live.DeclaredTranscriptPath = rec.DeclaredTranscriptPath
	}
	if rec.TranscriptUnavailable {
		live.TranscriptUnavailable = true
	}
	if rec.TokenUsage != nil {
		live.TokenUsage = rec.TokenUsage
	}
	if rec.TokenUsageFromTranscript {
		live.TokenUsageFromTranscript = true
	}
	if rec.Background {
		live.Background = true
	}
	if live.AgentID == "" {
		live.AgentID = rec.AgentID
	}
	MergeUnhashedFilesTouched(state, rec.Files)
	return nil
}

// CompleteTaskRecord marks the record for rec.ToolUseID completed exactly once
// and attaches the capture's results (files, declared transcript path, tokens)
// in the same MutateSessionState closure, per session.State.CompleteTaskRecord's
// contract. When no launch stub exists the record is created first: foreground
// tasks have no launch hook, so completion is the only event that can produce
// their record. Returns false without error when a racing Final event already
// completed the record, or when no session state exists.
func CompleteTaskRecord(ctx context.Context, sessionID string, rec session.TaskRecord) (bool, error) {
	return completeTaskRecord(ctx, sessionID, rec, nil)
}

// CompleteChildSessionTaskRecord is CompleteTaskRecord for a subagent that
// runs as a session of its own, whose usage the parent's transcript never
// carries (OpenCode child sessions). The completion that claims the record
// also credits rec.TokenUsage to the session's ChildSessionTokens, unless an
// earlier stop for the same call already did (State.CreditedChildCalls): a
// stop repeated after condensation removed the record claims a fresh record,
// but its usage is not counted twice. callStartedAt is the call start the
// agent reported, zero when unknown.
// The credit lands in the checkpoint that stores the child's task record,
// except after an attach (see ConsumeAttachTokenWindow).
func CompleteChildSessionTaskRecord(ctx context.Context, sessionID string, rec session.TaskRecord, callStartedAt time.Time) (bool, error) {
	call := &session.CreditedChildCall{ToolUseID: rec.ToolUseID, AgentID: rec.AgentID}
	if !callStartedAt.IsZero() {
		call.StartedAtMs = callStartedAt.UnixMilli()
	}
	return completeTaskRecord(ctx, sessionID, rec, call)
}

// completeTaskRecord claims and completes rec's record. A non-nil credit
// also credits rec.TokenUsage as a child session's usage, once per call.
func completeTaskRecord(ctx context.Context, sessionID string, rec session.TaskRecord, credit *session.CreditedChildCall) (bool, error) {
	completed := false
	mutErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
		if state.FindTaskRecord(rec.ToolUseID) == nil {
			state.AddTaskRecord(launchStubTaskRecord(rec))
		}
		if !state.CompleteTaskRecord(rec.ToolUseID, time.Now()) {
			return ErrMutationSkip
		}
		if err := applyTaskRecordCompletion(state, rec); err != nil {
			return err
		}
		if credit != nil && state.ClaimChildCallCredit(*credit) {
			state.AddChildSessionTokens(rec.TokenUsage)
		}
		completed = true
		return nil
	})
	if errors.Is(mutErr, ErrStateNotFound) {
		return false, nil
	}
	return completed, mutErr
}

// UpsertCompletedTaskRecord writes a COMPLETED task record, merging files into
// any existing record for the same ToolUseID — the multi-turn producer shape
// (Factory Droid Workers reach turn-end once per Worker turn, all attributed
// to one parent tool use), unlike CompleteTaskRecord's exactly-once claim.
func UpsertCompletedTaskRecord(ctx context.Context, sessionID string, rec session.TaskRecord) error {
	return upsertCompletedTaskRecord(ctx, sessionID, rec, false)
}

// UpsertCompletedTaskRecordTurn is UpsertCompletedTaskRecord for a producer
// that reports usage per turn (Factory Droid Workers): rec.TokenUsage is this
// turn's delta and is added to the record's usage rather than replacing it,
// and to the session's ChildSessionTokens. The caller's turn-end transition
// claim makes each turn arrive here once.
// Condensation removes a completed record once stored, so a later turn starts
// a fresh record holding only usage no checkpoint has yet.
func UpsertCompletedTaskRecordTurn(ctx context.Context, sessionID string, rec session.TaskRecord) error {
	return upsertCompletedTaskRecord(ctx, sessionID, rec, true)
}

func upsertCompletedTaskRecord(ctx context.Context, sessionID string, rec session.TaskRecord, addUsage bool) error {
	turnUsage := rec.TokenUsage
	return MutateSessionState(ctx, sessionID, func(state *SessionState) error {
		if existing := state.FindTaskRecord(rec.ToolUseID); existing != nil {
			rec.Files = mergeFilesTouched(existing.Files, rec.Files)
			if addUsage && rec.TokenUsage != nil {
				rec.TokenUsage = types.AddTokenUsage(existing.TokenUsage, turnUsage)
			}
		} else {
			state.AddTaskRecord(launchStubTaskRecord(rec))
		}
		state.CompleteTaskRecord(rec.ToolUseID, time.Now())
		if err := applyTaskRecordCompletion(state, rec); err != nil {
			return err
		}
		if addUsage {
			state.AddChildSessionTokens(turnUsage)
		}
		return nil
	})
}

// accumulateTokenUsage adds new token usage to existing accumulated usage.
// If existing is nil, returns a copy of incoming. If incoming is nil, returns existing unchanged.
//
// SubagentTokens is handled differently from the other fields: main-agent
// usage (InputTokens, OutputTokens, ...) arrives per step as a delta scoped to
// that step's transcript slice, so it is correct to sum deltas across steps.
// Subagent usage arrives as a cumulative-since-session-start snapshot instead
// — CalculateTotalTokenUsage discovers agent IDs from the full transcript
// (so a subagent spawned before the current checkpoint window is still
// found) and re-reads each subagent transcript from its start on every call.
// Summing that snapshot across steps would re-add a subagent's full usage on
// every subsequent step after it was first discovered, so SubagentTokens is
// replaced with the latest snapshot rather than added.
func accumulateTokenUsage(existing, incoming *agent.TokenUsage) *agent.TokenUsage {
	if incoming == nil {
		return existing
	}
	if existing == nil {
		// Return a copy to avoid sharing the pointer
		result := &agent.TokenUsage{
			InputTokens:         incoming.InputTokens,
			CacheCreationTokens: incoming.CacheCreationTokens,
			CacheReadTokens:     incoming.CacheReadTokens,
			OutputTokens:        incoming.OutputTokens,
			APICallCount:        incoming.APICallCount,
			SubagentTokens:      incoming.SubagentTokens,
		}
		if incoming.SubagentTokensComplete != nil {
			complete := *incoming.SubagentTokensComplete
			result.SubagentTokensComplete = &complete
			if !complete {
				result.SubagentTokens = nil
			}
		}
		return result
	}

	// Accumulate values
	existing.InputTokens += incoming.InputTokens
	existing.CacheCreationTokens += incoming.CacheCreationTokens
	existing.CacheReadTokens += incoming.CacheReadTokens
	existing.OutputTokens += incoming.OutputTokens
	existing.APICallCount += incoming.APICallCount

	// Replace (not add) subagent tokens: incoming.SubagentTokens is already
	// the cumulative total as of this step, so the latest snapshot supersedes
	// whatever was recorded before rather than stacking on top of it.
	if incoming.SubagentTokensComplete != nil {
		complete := *incoming.SubagentTokensComplete
		existing.SubagentTokensComplete = &complete
		// An explicit inventory result is authoritative, including exact empty
		// (complete with nil) and unavailable (incomplete with nil).
		existing.SubagentTokens = incoming.SubagentTokens
	} else if incoming.SubagentTokens != nil {
		existing.SubagentTokens = incoming.SubagentTokens
	}

	return existing
}

// resetCheckpointWindow resets the per-checkpoint accumulation window after a
// condensation reset. It zeroes the step count, clears the checkpoint-scoped
// token usage, and snapshots the cumulative subagent total into
// SubagentTokensBaseline so the next window's CheckpointTokenUsage.SubagentTokens
// can be rescoped to "since this condensation" rather than re-reporting the full
// cumulative subagent total (see accumulateTokenUsage and the SaveStep rescoping
// in this file, plus SessionState.SubagentTokensBaseline). Shared by all three
// condensation reset sites (CondenseSessionByID, CondenseAndMarkFullyCondensed,
// condenseAndUpdateState) so the baseline capture cannot drift between them.
//
// It is also the single post-write mutation site for the task-record
// lifecycle (#2058): every one of the three callers only reaches here after a
// successful (non-skipped) CondenseSession write, so this is exactly the
// point at which materializeTaskRecords' payloads have just been durably
// stored — see removeCompletedTaskRecords. For the same reason it counts
// the condensation (SessionState.Condensations).
func resetCheckpointWindow(state *SessionState) {
	state.Condensations++
	state.StepCount = 0
	state.CheckpointTokenUsage = nil
	if state.TokenLedger.IsActive() {
		state.TokenLedger.MarkCheckpointed()
	}
	state.ClearCondensationAttempt()
	state.RebaselineSubagentTokens()
	removeCompletedTaskRecords(state)
}

// removeCompletedTaskRecords drops every completed task record (CompletedAt
// non-zero) from state after a successful condensation write: the record's
// payload — a transcript or, when unavailable, the reason it wasn't — is now
// durably stored under this checkpoint's tasks/<tool-use-id>/ subtree, so the
// pointer no longer needs to live in session state (RemoveTaskRecord's
// contract). In-flight records (CompletedAt zero) are left alone; the next
// condensation re-materializes their transcript-so-far.
//
// Collects the IDs to remove before calling RemoveTaskRecord: that method
// mutates state.TaskRecords in place (shifting the backing array), so
// removing while ranging over the live slice would skip elements.
func removeCompletedTaskRecords(state *SessionState) {
	var completedIDs []string
	for _, record := range state.TaskRecords {
		if !record.CompletedAt.IsZero() {
			completedIDs = append(completedIDs, record.ToolUseID)
		}
	}
	for _, toolUseID := range completedIDs {
		state.RemoveTaskRecord(toolUseID)
	}
}
