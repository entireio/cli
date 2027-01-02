package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

const (
	// SessionStateDirName is the directory name for session state files within git common dir.
	SessionStateDirName = "entire-sessions"

	// StaleSessionThreshold is the duration after which an ended session is considered stale
	// and will be automatically deleted during load/list operations.
	StaleSessionThreshold = 7 * 24 * time.Hour

	// StuckActiveThreshold is the duration after which an ACTIVE session with no
	// interaction is considered stuck (used by "entire doctor" and "entire status").
	StuckActiveThreshold = 1 * time.Hour
)

// Kind identifies the purpose of a session. Empty means "normal" (legacy
// sessions + every session that isn't a review). Callers must not rely on
// Kind being set unless they specifically want to branch on it.
//
// Kind is a discriminator — it distinguishes review variants at a per-session
// granularity. The checkpoint-level HasReview flag remains an umbrella that
// any review-kind session should set (so future review kinds like manual
// review can be added without changing summary-shape).
type Kind string

const (
	// KindAgentReview tags a session created by `entire review` (agent-driven
	// review). Future review kinds (e.g., manual review) should be defined as
	// distinct Kind values AND added to Kind.IsReview so the checkpoint's
	// HasReview umbrella flag keeps covering them.
	KindAgentReview Kind = "agent_review"

	// KindAgentInvestigate tags a session created by `entire investigate`
	// (agent-driven investigation). A session is review OR investigate, not
	// both — Kind is single-valued. Future investigate kinds should be added
	// to Kind.IsInvestigate so the checkpoint's HasInvestigation umbrella
	// flag keeps covering them.
	KindAgentInvestigate Kind = "agent_investigate"

	// KindImported tags a checkpoint created by `entire import` from a
	// pre-existing agent transcript. Imported checkpoints are read-only and
	// commit-less; they live on the v1 metadata branch and push like any other
	// checkpoint.
	KindImported Kind = "imported"
)

// IsReview reports whether this Kind counts as "a review happened" for the
// purpose of CheckpointSummary.HasReview. Extend this when adding new
// review-kind Kind values (e.g. KindManualReview) so the umbrella flag stays
// accurate without string-literal coupling across packages.
func (k Kind) IsReview() bool {
	// Note: a switch is the natural shape here, but golangci's
	// singleCaseSwitch flags a one-case switch — so we keep it as a list of
	// equality checks. Add new review-kind values to the disjunction below.
	return k == KindAgentReview
}

// IsInvestigate reports whether this Kind counts as "an investigation
// happened" for the purpose of CheckpointSummary.HasInvestigation. Extend
// this when adding new investigate-kind Kind values so the umbrella flag
// stays accurate without string-literal coupling across packages.
func (k Kind) IsInvestigate() bool {
	// See IsReview for why this is an equality check rather than a switch.
	return k == KindAgentInvestigate
}

// IsImported reports whether this Kind is a read-only session reconstructed by
// `entire import` from a pre-existing transcript. Imported sessions are exempt
// from lifecycle management (staleness, orphan cleanup) and are not
// resumable. Centralized here so those call sites don't couple to
// the string literal across packages.
func (k Kind) IsImported() bool {
	// See IsReview for why this is an equality check rather than a switch.
	return k == KindImported
}

// CondensationAttempt records the durable intent for an in-progress
// condensation. RecoveryPending is set only when doctor must first look for a
// checkpoint written before attempt IDs existed.
type CondensationAttempt struct {
	CheckpointID    id.CheckpointID `json:"checkpoint_id"`
	RecoveryPending bool            `json:"recovery_pending,omitempty"`
}

// LateTranscript names the checkpoints a finished turn committed and the size
// its transcript had when the turn's last hook ran.
type LateTranscript struct {
	CheckpointIDs []string `json:"checkpoint_ids"`
	Size          int64    `json:"size"`
}

// State represents the state of an active session.
// This is stored in .git/entire-sessions/<session-id>.json
type State struct {
	// SessionID is the unique session identifier
	SessionID string `json:"session_id"`

	// CLIVersion is the version of the CLI that created this session
	CLIVersion string `json:"cli_version,omitempty"`

	// BaseCommit is the commit the session's pending work sits on top of.
	// Initially set to HEAD when the session starts, then moved to HEAD when it
	// moves (commit, pull, rebase, reset) and after condensation.
	BaseCommit string `json:"base_commit"`

	// WorktreePath is the absolute path to the worktree root
	WorktreePath string `json:"worktree_path,omitempty"`

	// WorktreeID is the internal git worktree identifier (empty for main worktree)
	// Derived from .git/worktrees/<name>/, stable across git worktree move
	WorktreeID string `json:"worktree_id,omitempty"`

	// WorktreeIncarnation is the marker (strategy's worktreeIncarnation) of
	// the linked worktree the session is homed in: "" for the main worktree,
	// and for a session homed before markers were kept until its next turn
	// starts at home. Git keeps the marker through `git worktree move` and
	// reuses a removed worktree's ID and path, so the worktree holding it is
	// the home wherever it now is, and one at the home's path without it is
	// not.
	WorktreeIncarnation string `json:"worktree_incarnation,omitempty"`

	// RehomedAt is when a turn started in a worktree git had added at the
	// session's home path after removing the home, making it the new home.
	// Background task records launched before then ran in the removed one.
	RehomedAt *time.Time `json:"rehomed_at,omitempty"`

	// AdoptedIntoWorktreePath marks a source-side tombstone left behind after
	// `entire session adopt` moves this session into another repository/worktree.
	// Hook TurnStart must not reactivate tombstoned source records, otherwise the
	// same session ID can diverge in two session stores.
	AdoptedIntoWorktreePath string `json:"adopted_into_worktree_path,omitempty"`

	// AdoptedIntoWorktreeID is the target worktree ID paired with
	// AdoptedIntoWorktreePath when available.
	AdoptedIntoWorktreeID string `json:"adopted_into_worktree_id,omitempty"`

	// Branch is the git branch HEAD pointed at the last time this session took a
	// turn. Captured on each turn start so it tracks branches created or renamed
	// after the session began. Empty when HEAD was detached or for sessions
	// recorded before this field existed (callers derive it from commit trailers
	// as a fallback). Lets `entire resume` map a stopped session back to its
	// branch without the user remembering it.
	Branch string `json:"branch,omitempty"`

	// StartedAt is when the session was started
	StartedAt time.Time `json:"started_at"`

	// EndedAt is when the session was explicitly closed by the user.
	// nil means the session is still active or was not cleanly closed.
	EndedAt *time.Time `json:"ended_at,omitempty"`

	// Phase is the lifecycle stage of this session (see phase.go).
	// Empty means idle (backward compat with pre-state-machine files).
	Phase Phase `json:"phase,omitempty"`

	// Kind tags the session's purpose. Empty for normal agent sessions;
	// set to KindAgentReview when the session was started by `entire review`.
	Kind Kind `json:"kind,omitempty"`

	// ReviewSkills is the snapshot of configured review skills at session start.
	// Preserved so checkpoint metadata records which skills were run. May be
	// empty when a review was attached post-hoc and skills were not declared;
	// ReviewPrompt is the ground truth in that case.
	ReviewSkills []string `json:"review_skills,omitempty"`

	// ReviewPrompt is the actual text of the review request — the composed
	// prompt sent to the agent (spawn path) or the session's first user
	// prompt (attach path). Always populated when Kind is a review kind.
	ReviewPrompt string `json:"review_prompt,omitempty"`

	// InvestigateRunID is the 12-hex-char ID of the parent investigation
	// run when Kind is an investigate kind. Multiple sessions across rounds
	// share this ID so the loop driver can correlate them. Empty for
	// non-investigate sessions.
	InvestigateRunID string `json:"investigate_run_id,omitempty"`

	// InvestigateTopic is the human-readable topic the investigation was
	// asked to investigate. Snapshot at session start so checkpoint
	// metadata records what the agent was investigating. Only meaningful
	// when Kind is an investigate kind.
	InvestigateTopic string `json:"investigate_topic,omitempty"`

	// TurnID is a unique identifier for the current agent turn.
	// Lifecycle:
	//   - Generated fresh in InitializeSession at each turn start
	//   - Shared across all checkpoints within the same turn
	//   - Used to correlate related checkpoints when a turn's work spans multiple commits
	//   - Persists until the next InitializeSession call generates a new one
	//   - Injected into the agent's context at turn start as the turn anchor
	//     (agent.FormatTurnAnchor), which ties this turn's place in the
	//     agent's session log to checkpoints recording the same turn_id
	TurnID string `json:"turn_id,omitempty"`

	// TurnCheckpointIDs tracks all checkpoint IDs condensed during the current turn.
	// Lifecycle:
	//   - Set in PostCommit when a checkpoint is condensed for an ACTIVE session
	//   - Consumed in HandleTurnEnd to finalize all checkpoints with the full transcript
	//   - Cleared in HandleTurnEnd after finalization completes
	//   - Cleared in InitializeSession when a new prompt starts
	//   - Cleared when session is reset (ResetSession deletes the state file entirely)
	TurnCheckpointIDs []string `json:"turn_checkpoint_ids,omitempty"`

	// LateUsageCheckpointID is the last checkpoint the previous turn committed,
	// for an agent.LateUsageWriter: that turn's tokens are added to it once the
	// agent has written them. Cleared then, and at the next turn start.
	LateUsageCheckpointID string `json:"late_usage_checkpoint_id,omitempty"`

	// LateTranscript is set at turn end for an agent.LateTranscriptEnder: the
	// turn's checkpoints get the end of its transcript once the agent has
	// written it. Cleared then, and at the next turn start.
	LateTranscript *LateTranscript `json:"late_transcript,omitempty"`

	// CheckpointIDs is every checkpoint this session contributed to, oldest
	// first: the session's own checkpoint history. Unlike TurnCheckpointIDs
	// and LastCheckpointID it is never cleared.
	// Lifecycle:
	//   - Appended (RecordCheckpointID) when a condensation writes this
	//     session into a checkpoint: post-commit (every contributing session of
	//     a multi-session checkpoint), condense-by-ID, session-end eager
	//     condense, snapshots, `session attach` and agent import
	//   - An ID already listed keeps its position: an amend restoring the
	//     trailer, a rewrite of the same checkpoint, or a retry after a crash
	//     (CondensationAttempt) does not move or repeat it
	//   - Removed by `checkpoint delete`, so the next checkpoint does not
	//     name a deleted one as its previous
	//   - A non-empty list keeps an ended state from orphan cleanup and from
	//     condense-by-ID's clear when nothing is pending; stale expiry
	//     (StaleSessionThreshold) still deletes it
	//   - Kept by turn start, turn end, carry-forward, amend, adopt within one
	//     repository (the same agent session moving to another worktree) and
	//     re-homing
	//   - Not carried by an adopt from another repository: the source's
	//     checkpoints are stored there, so the adopted state keeps the list
	//     this repository already had for the session, or starts empty
	//   - A fork has another agent session ID, so it is another state and
	//     starts its own list
	//
	// Each checkpoint's metadata records the last entry before it was added
	// (PreviousCheckpointIDFor, checkpoint Metadata.PreviousCheckpointID).
	// An empty list means the session has no checkpoint yet. A state saved
	// by a CLI older than this field (which drops it on save) starts its list
	// at the next checkpoint, and that checkpoint records itself as the
	// session's first.
	// Session metadata stored with the session log will carry the list.
	// Growth is not capped: in the indented state file each ID takes 20 bytes
	// (12-hex) or 34 bytes (ULID), so 2,000 checkpoints add 40-68 KB and about
	// 0.4 ms to each load of the state (measured 2026-12-03).
	CheckpointIDs []id.CheckpointID `json:"checkpoint_ids,omitempty"`

	// LastInteractionTime is updated on agent-interaction events (TurnStart,
	// TurnEnd, SessionStop, Compaction) but NOT on git commit hooks.
	// Used for stale session detection in "entire doctor".
	LastInteractionTime *time.Time `json:"last_interaction_time,omitempty"`

	// CaptureDegradedAt records when the session's most recent turn degraded
	// capture: a status scan failed or exceeded its budget, or turn-end
	// finalize left checkpoints with their provisional transcripts. Set at turn
	// end, cleared by the next healthy turn, and surfaced by `entire status`.
	CaptureDegradedAt *time.Time `json:"capture_degraded_at,omitempty"`

	// StepCount is the number of checkpoints/steps created in this session.
	// JSON tag kept as "checkpoint_count" for backward compatibility with existing state files.
	StepCount int `json:"checkpoint_count"`

	// CheckpointTranscriptStart is the transcript line offset where the current
	// checkpoint cycle began. Set to 0 at session start, updated to current
	// transcript length after each condensation. Used to scope the transcript
	// for checkpoint condensation: "everything since last checkpoint".
	CheckpointTranscriptStart int `json:"checkpoint_transcript_start,omitempty"`

	// TokenTranscriptStart is the transcript position up to which this
	// session's tokens are already stored in a checkpoint. Carry-forward and
	// adopt move CheckpointTranscriptStart back to 0 so the next checkpoint
	// shows the whole conversation; they never reset this offset, so that
	// checkpoint still counts only new tokens. It moves back only when a
	// condensation or attach finds the transcript shorter (rewritten or
	// compacted) and records its new end. Nil in state written before the
	// field existed; NormalizeAfterLoad fills it. Read it through TokenStart.
	TokenTranscriptStart *int `json:"token_transcript_start,omitempty"`

	// CheckpointTranscriptSize is the byte size of the transcript at last condensation.
	// Used for fast "has new content?" checks in PostCommit: compare the git blob size
	// against this value without reading the full transcript content.
	CheckpointTranscriptSize int64 `json:"checkpoint_transcript_size,omitempty"`

	// TranscriptOffsetPending records that the turn-end advance of
	// CheckpointTranscriptStart could not run because a late-transcript agent
	// (agent.LateTranscriptWriter, e.g. Antigravity) had not flushed its
	// transcript by the Stop hook. Everything the flush will eventually write
	// is already condensed, so the next mid-turn condensation resolves the
	// pending advance against the by-then-flushed file — without this, prompts
	// and the scoped transcript for the next checkpoint would start inside the
	// previous (already-condensed) turn, attributing the wrong prompt to it.
	TranscriptOffsetPending bool `json:"transcript_offset_pending,omitempty"`

	// Deprecated: CondensedTranscriptLines is replaced by CheckpointTranscriptStart.
	// Kept for backward compatibility with existing state files.
	// Use NormalizeAfterLoad() to migrate.
	CondensedTranscriptLines int `json:"condensed_transcript_lines,omitempty"`

	// FilesTouched tracks files modified/created/deleted during this session
	FilesTouched []string `json:"files_touched,omitempty"`

	// TouchedFileHashes records the content a turn-end step left for each file
	// it changed: repo-relative path → git blob hash (hex) of the worktree file
	// at that turn end, with clean filters applied as `git add` would. A path
	// the step deleted maps to "" (a recorded deletion). A later step
	// overwrites an earlier one's entry. Entries exist only for paths in
	// FilesTouched; a FilesTouched path with no entry has no recorded content
	// (hashing failed, a symlink, or it arrived via a task record or per-tool
	// hook), and commit-time decisions fall back to its name.
	//
	// Commit hooks compare a committed or staged blob hash with this map to
	// tell "the human committed what the agent wrote" from "the human replaced
	// it". It replaced the shadow-branch snapshot those decisions used to
	// read, and records no content.
	TouchedFileHashes map[string]string `json:"touched_file_hashes,omitempty"`

	// OtherWorktrees records the session's edits in worktrees of the
	// repository other than its home (WorktreePath), keyed by WorktreeKey of
	// each worktree's git ID. FilesTouched and TouchedFileHashes above are the
	// home's; a commit in another worktree matches and clears only that
	// worktree's entry, so work in two worktrees never mixes. An agent
	// launched in one worktree that edits another by absolute path records
	// here. An older CLI that rewrites this state drops the map (those edits
	// then simply aren't linked).
	OtherWorktrees map[string]*WorktreeWork `json:"other_worktrees,omitempty"`

	// LinkedByWorktreeEntry is set in memory, never stored, on a session that
	// a commit's linking set holds only because it has an OtherWorktrees entry
	// for the committing worktree: it links only a commit containing that
	// entry's files.
	LinkedByWorktreeEntry bool `json:"-"`

	// InWorktreeView is set in memory, never stored, while the home fields
	// (FilesTouched, TouchedFileHashes, BaseCommit, WorktreePath, WorktreeID) hold another
	// worktree's entry instead of the home's, for a commit in that worktree.
	InWorktreeView bool `json:"-"`

	// ViewHomePath and ViewHomeID are the home's WorktreePath and WorktreeID
	// while InWorktreeView, in memory only: the stored transcript and prompt
	// copy stays in the home's .entire, which is found by the home's marker.
	ViewHomePath string `json:"-"`
	ViewHomeID   string `json:"-"`

	// HomeNotHere is set in memory, never stored, while a commit is processed
	// in a worktree at the session's recorded home path that its home marker
	// shows is not its home (git removed the home and added another there):
	// the commit is handled as a guest's, leaving the home's base and files.
	HomeNotHere bool `json:"-"`

	// LastCheckpointID is the checkpoint ID from the most recent condensation.
	// Used to restore the Entire-Checkpoint trailer on amend and to identify
	// sessions that have been condensed at least once. Cleared on new prompt.
	LastCheckpointID id.CheckpointID `json:"last_checkpoint_id,omitempty"`

	// CondensationAttempt is saved before a persistent checkpoint write so a
	// retry after process death keeps both the intended ID and recovery mode.
	CondensationAttempt *CondensationAttempt `json:"condensation_attempt,omitempty"`

	// last_checkpoint_commit_hash, written by older CLIs for a shadow-branch
	// reconcile path that no longer exists, is an unknown key now: encoding/json
	// ignores it on load and the next save drops it.

	// FullyCondensed indicates this session has been condensed and has no remaining
	// carry-forward files. PostCommit skips fully-condensed sessions entirely.
	// Set after successful condensation when no files remain for carry-forward
	// and the session phase is ENDED. Cleared on session reactivation (ENDED →
	// ACTIVE via TurnStart, or ENDED → IDLE via SessionStart) by ActionClearEndedAt.
	FullyCondensed bool `json:"fully_condensed,omitempty"`

	// AttachedManually indicates this session was imported via
	// `entire session attach` rather than being captured by hooks during
	// normal agent execution.
	AttachedManually bool `json:"attached_manually,omitempty"`

	// ContextInjectionDecided records that the trails part of the
	// once-per-session model-context injection has been decided for this
	// session (injected when trails are enabled, skipped when they are not), so
	// the dispatcher does not re-decide on later turns. An unknown trails cache
	// leaves it false so a later turn can decide. Review/investigate sessions
	// leave this false because they skip injection.
	ContextInjectionDecided bool `json:"context_injection_decided,omitempty"`

	// ContextInjectionBaseDone records that the base model-context injection
	// (the `entire agent-help` pointer and standing rules) has been sent. It
	// goes out on the first normal turn whether or not trails are decided yet.
	ContextInjectionBaseDone bool `json:"context_injection_base_done,omitempty"`

	// OverlapCheckDone records that the overlap check's one hand-over has been
	// decided for this session: the fetched list of other sessions was read
	// and its text, if any, went into the model context. A missing list leaves
	// it false so a later turn can hand it over once the fetch has finished.
	// Review/investigate sessions leave this false because they skip the check.
	OverlapCheckDone bool `json:"overlap_check_done,omitempty"`

	// AgentType identifies the agent that created this session (e.g., "Claude Code", "Codex", "Cursor")
	AgentType types.AgentType `json:"agent_type,omitempty"`

	// ModelName is the LLM model used in this session (e.g., "claude-sonnet-4-20250514", "gpt-4o").
	// Set from hook data when the agent provides it.
	ModelName string `json:"model_name,omitempty"`

	// Token usage tracking (accumulated across all checkpoints in this session).
	//
	// DECISION: SubagentTokens is "latest snapshot wins", not summed. Subagent
	// usage arrives as a cumulative-since-session-start total (each subagent
	// transcript is re-read from line 0 every call), so accumulateTokenUsage
	// replaces rather than adds it (see cmd/entire/cli/strategy). Tradeoff: if
	// the main transcript resets or rotates mid-session (compaction writing a
	// fresh file, or a resume that truncates), a subsequent snapshot can be
	// SMALLER than a previous one, so this session-wide total regresses
	// (undercounts) for the rest of the session. This is accepted: undercounting
	// after a transcript reset is preferable to the multiplicative overcount the
	// summing approach produced, and the alternative (a session-wide high-water
	// mark) would mask genuine subagent-transcript cleanup. Checkpoint deltas do
	// not share this exposure — CheckpointTokenUsage.SubagentTokens is derived as
	// (this total - SubagentTokensBaseline) and floored at 0 by clampSubtract, so
	// a shrunk snapshot yields 0, never a negative or stale delta.
	TokenUsage *agent.TokenUsage `json:"token_usage,omitempty"`

	// TokenLedger, when set, is the source of this session's token usage:
	// TokenUsage is its Total and a checkpoint stores its Pending. Only
	// sessions this CLI started at a turn start have one; the others keep the
	// per-turn accounting below until they end.
	TokenLedger *TokenLedger `json:"token_ledger,omitempty"`

	// CheckpointTokenUsage tracks hook-provided token usage since the last condensation.
	// This is checkpoint-scoped; TokenUsage remains the session-wide total.
	CheckpointTokenUsage *agent.TokenUsage `json:"checkpoint_token_usage,omitempty"`

	// SubagentTokensBaseline is a snapshot of TokenUsage.SubagentTokens captured
	// at the last condensation reset. Subagent token usage is always re-read
	// from the start of each subagent transcript (agent IDs are discovered from
	// the full main transcript so subagents spawned before the checkpoint
	// window are still found), so it arrives as a cumulative-since-session-start
	// total rather than a per-checkpoint delta. This baseline lets
	// CheckpointTokenUsage.SubagentTokens be rescoped to "since last
	// condensation" via SubtractTokenUsage instead of re-adding the same
	// cumulative total on every checkpoint.
	SubagentTokensBaseline *agent.TokenUsage `json:"subagent_tokens_baseline,omitempty"`

	// SubagentTokensBaselineComplete records whether the baseline is exact.
	SubagentTokensBaselineComplete *bool `json:"subagent_tokens_baseline_complete,omitempty"`

	// ChildSessionTokens is the usage of subagents that run as sessions of
	// their own (OpenCode child sessions, Factory AI Droid Workers), credited
	// once per completion. The parent's transcript never carries it, so unlike
	// TokenUsage.SubagentTokens it is summed rather than replaced by each
	// turn's snapshot. TotalTokenUsage folds it into the subagent total.
	ChildSessionTokens *agent.TokenUsage `json:"child_session_tokens,omitempty"`

	// ChildSessionTokensBaseline is ChildSessionTokens at the last checkpoint
	// window reset (RebaselineSubagentTokens); the difference is the share the
	// next checkpoint stores (PendingChildSessionTokens).
	ChildSessionTokensBaseline *agent.TokenUsage `json:"child_session_tokens_baseline,omitempty"`

	// CreditedChildCalls lists the child task calls whose usage is already in
	// ChildSessionTokens. It outlives the task records condensation removes,
	// so a stop repeated after condensation is not credited again. Bounded to
	// the most recent MaxCreditedChildCalls entries.
	CreditedChildCalls []CreditedChildCall `json:"credited_child_calls,omitempty"`

	// SkillEvents records explicit native skill signals observed during this session.
	// Stored as sidecar metadata so consumers can collapse skill-related transcript events
	// without mutating the raw agent transcript.
	//
	// This grows for the life of the session and is deliberately uncapped. It is
	// also the durable half of the exactly-once contract for skill telemetry:
	// extraction re-derives events from transcript offset 0 on every pass and
	// dedupes against this ledger (strategy.appendNewSkillEvents), so an event
	// whose entry never reached disk is announced twice. Trimming it therefore
	// re-enables double-reporting for exactly the long sessions a cap would
	// target.
	//
	// The cost is real but bounded, and it is paid on EVERY MutateSessionState —
	// i.e. every hook, including PostToolUse — because state is read and written
	// whole. Measured JSON round-trip: 0 events / 106 B / 1.6us; 10 / 6.0 KB /
	// 42us; 50 / 29.7 KB / 201us; 200 / 119 KB / 785us, i.e. ~594 B per event
	// and sub-millisecond at any realistic N. The steady-state dedupe rebuild is
	// cheap by comparison: 13us at 200 existing events.
	//
	// So a 100 KB session state is expected, not a leak. If the envelope ever
	// does need shrinking, the move is a narrower ledger — persist only the
	// dedupe keys (~40 B/event) and keep the full events transient — not a
	// truncation, which would break exactly-once.
	SkillEvents []agent.SkillEvent `json:"skill_events,omitempty"`

	// CommitCondensedSignalCheckpointID is the checkpoint ID of the last
	// cli_commit_condensed telemetry signal this session snapshotted, the
	// durable half of that signal's at-most-once contract. A `git commit
	// --amend` re-runs PostCommit with the SAME trailer checkpoint ID (an
	// ACTIVE session re-condenses unconditionally), so without this ledger one
	// logical commit is counted twice in both halves of the miss-rate ratio.
	// Persisted by the same state save that gates the emit, so a failed save
	// retries cleanly; a crash between save and emit loses the row, which is
	// the signal's accepted best-effort posture.
	CommitCondensedSignalCheckpointID string `json:"commit_condensed_signal_checkpoint_id,omitempty"`

	// Hook-provided session metrics (for agents like Cursor that report via hooks)
	SessionDurationMs int64 `json:"session_duration_ms,omitempty"`
	SessionTurnCount  int   `json:"session_turn_count,omitempty"`
	ContextTokens     int   `json:"context_tokens,omitempty"`
	ContextWindowSize int   `json:"context_window_size,omitempty"`

	// PromptWindowBase is the SessionTurnCount value at the start of the current
	// checkpoint window. The number of prompts attributed to the next checkpoint is
	// SessionTurnCount - PromptWindowBase (floored at 1 when written). It is only
	// advanced (deferred reset) the next time a turn is counted after a checkpoint
	// was written, so two checkpoints with no prompt between them report the same
	// count. Zero-value safe on old state files: base 0 ⇒ window = SessionTurnCount,
	// i.e. "all prompts so far" (correct first-checkpoint semantics).
	PromptWindowBase int `json:"prompt_window_base,omitempty"`

	// PromptWindowResetPending indicates a checkpoint was just written and the
	// window base must be re-anchored to the current SessionTurnCount the next time
	// a turn is counted. Deferred so back-to-back checkpoints share a count.
	PromptWindowResetPending bool `json:"prompt_window_reset_pending,omitempty"`

	// Deprecated: TranscriptLinesAtStart is replaced by CheckpointTranscriptStart.
	// Kept for backward compatibility with existing state files.
	TranscriptLinesAtStart int `json:"transcript_lines_at_start,omitempty"`

	// TranscriptIdentifierAtStart is the last transcript identifier when the session started.
	// Used for identifier-based transcript scoping (UUID for Claude, message ID for Gemini).
	TranscriptIdentifierAtStart string `json:"transcript_identifier_at_start,omitempty"`

	// TranscriptPath is the path to the live transcript file (for mid-session commit detection)
	TranscriptPath string `json:"transcript_path,omitempty"`

	// TranscriptRefused is set while the session file the agent names is not in
	// its transcript format (agent.Event.TranscriptRefused). TranscriptPath is
	// then empty, and the session's checkpoints are written without a
	// transcript rather than skipped as those of a session that did nothing.
	TranscriptRefused bool `json:"transcript_refused,omitempty"`

	// AgentHome is the agent's home directory (for example CLAUDE_CONFIG_DIR or
	// CODEX_HOME) whose session stores held TranscriptPath when it was last set
	// at session initialization or turn start, in whichever spelling (as the
	// environment sets it, or canonical) contains TranscriptPath. A home set by
	// an earlier turn is kept while its stores still hold TranscriptPath. It is
	// "" when the agent has no home layout or the transcript lies in none of
	// the home's stores. It grants no trust: readers pass it to
	// agent.ResolveTrustedHome before relying on it.
	AgentHome string `json:"agent_home,omitempty"`

	// LastPrompt is the most recent user prompt for this session (truncated for display).
	// Updated on every turn start (UserPromptSubmit). JSON tag kept as "first_prompt"
	// for backward compatibility with existing state files.
	LastPrompt string `json:"last_prompt,omitempty"`

	// LastTurnStartKey identifies the last UserPromptSubmit this session
	// handled (a hash of the session ID, the prompt and the agent's turn ID
	// when it sends one), and LastTurnStartAt when. A second Entire install
	// firing for the same prompt, such as a user-level hook beside a project
	// one, is skipped while the turn it repeats is still running. Only the
	// last key is kept.
	LastTurnStartKey string     `json:"last_turn_start_key,omitempty"`
	LastTurnStartAt  *time.Time `json:"last_turn_start_at,omitempty"`

	// SessionIntent tracks the session intent Entire publishes to entire-api.
	// nil until the agent first states one with session_intent on.
	SessionIntent *IntentState `json:"session_intent,omitempty"`

	// Line attribution was removed: state files written by older CLIs may
	// still carry attribution_base_commit, prompt_attributions,
	// pending_prompt_attribution, and divergence_notice_shown. encoding/json
	// ignores those unknown keys on load, and the next save drops them.

	// Owner fingerprints the process that owns this session's agent turn,
	// captured at each turn start via proclive.ResolveOwner. It lets liveness
	// checks detect an ACTIVE session whose agent has exited (clean /exit,
	// crash, kill, terminal close, reboot) without a SessionStop hook firing —
	// see OwnerExited. nil for legacy sessions or when the owner couldn't be
	// resolved, in which case liveness falls back to the StuckActiveThreshold
	// timeout. Only meaningful on Owner.Host.
	Owner *proclive.Identity `json:"owner,omitempty"`

	// TaskRecords tracks subagents dispatched by this session — the durable
	// pointer ledger for subagent work. See TaskRecord.
	TaskRecords []TaskRecord `json:"task_records,omitempty"`

	// PendingTaskAttachments are completed task records whose write into an
	// existing checkpoint failed at post-task (a foreground subagent that
	// committed its own work). Each turn end retries them. They are not pending
	// work: condensing one into another commit's checkpoint would misattribute
	// it, so it is never materialized anywhere but its own checkpoint.
	PendingTaskAttachments []TaskAttachment `json:"pending_task_attachments,omitempty"`

	// SubagentInventory retains Codex child identities independently of task
	// records so follow-up turns remain discoverable after materialization.
	SubagentInventory []SubagentInventoryEntry `json:"subagent_inventory,omitempty"`
	// SubagentLedgerVersion advances on a new child identity or non-empty turn.
	SubagentLedgerVersion uint64 `json:"subagent_ledger_version,omitempty"`
	// SubagentInventoryComplete distinguishes exact empty from legacy unknown.
	SubagentInventoryComplete *bool `json:"subagent_inventory_complete,omitempty"`
}

// TaskAttachment is a completed task record bound for an existing checkpoint.
type TaskAttachment struct {
	CheckpointID string     `json:"checkpoint_id"`
	Record       TaskRecord `json:"record"`
	// FailedRetries counts the turn ends whose write also failed.
	FailedRetries int `json:"failed_retries,omitempty"`
}

type SubagentInventoryEntry struct {
	AgentID                string   `json:"agent_id"`
	DeclaredTranscriptPath string   `json:"declared_transcript_path,omitempty"`
	ResolvedTranscriptPath string   `json:"resolved_transcript_path,omitempty"`
	ObservedTurnIDs        []string `json:"observed_turn_ids,omitempty"`
	FinalizedTurnIDs       []string `json:"finalized_turn_ids,omitempty"`
}

// TaskRecord is the durable pointer ledger entry for a subagent dispatched by
// this session: a small session-state record (correlation ID, agent type,
// description, declared transcript path, files touched, tokens). Condensation
// is what materializes a record's transcript
// (sanitize → externalize → redact) into the parent session's checkpoint —
// see docs/superpowers/plans/2026-08-19-subagent-durable-records.md.
//
// CompletedAt zero means the record is still in flight (background launch
// observed, no completion signal yet); non-zero means the record was
// completed — via CompleteTaskRecord — by a foreground/background post-task
// capture, SubagentStop, or the SessionEnd sweep. Unlike the prior
// remove-on-claim model, a completed record is NOT deleted: it must persist
// so a later condensation can materialize its transcript. Consumed by the
// Final captures — the SubagentStop handler (handleSubagentStopFinal) and the
// SessionEnd sweep (completeLiveTaskRecords). A Final capture completes the
// record LAST, after successful extraction (strategy.CompleteTaskRecord's
// exactly-once mutation), so a failed capture leaves the record live for the
// SessionEnd sweep to retry.
type TaskRecord struct {
	// ToolUseID is the Task tool invocation's tool_use_id — the same ID used
	// to key TaskMetadataDir. Dedup key for AddTaskRecord. For a Claude Code
	// Workflow agent it is the agent ID instead: those agents have no tool call
	// of their own (the Workflow's tool_use_id is shared by every agent in the
	// run), so the record is keyed by the subagent, and AgentID equals it.
	ToolUseID string `json:"tool_use_id"`

	// AgentID is the subagent identifier (tool_response.agentId at launch
	// time), used to resolve the subagent's own transcript file.
	AgentID string `json:"agent_id,omitempty"`

	// StartedAt is when the background launch was observed.
	StartedAt time.Time `json:"started_at"`

	// Background marks a record created at a background launch, which runs
	// until a later SubagentStop instead of completing at launch. Its stop
	// captures no worktree scan, so another background task overlapping its
	// run makes new untracked files ambiguous between the two.
	Background bool `json:"background,omitempty"`

	// SubagentType and TaskDescription are captured at launch time because
	// SubagentStop payloads carry no tool_input — a Final-path capture has no
	// way to derive them from the event itself (ParseSubagentTypeAndDescription
	// yields empty strings on a nil ToolInput). The Final handler reads these
	// from the record to label the task step, falling back to the event's own
	// fields only when the record is absent.
	SubagentType    string `json:"subagent_type,omitempty"`
	TaskDescription string `json:"task_description,omitempty"`

	// DeclaredTranscriptPath is the subagent transcript path an agent's stop
	// hook declared (e.g. Claude Code's agent_transcript_path, or the
	// equivalent Codex/Cursor field) — the path #2058 says must not be lost
	// between mid-turn capture and condensation-time materialization. Empty
	// when no declared path was available; the materializer falls back to
	// ResolveAgentTranscriptPath in that case.
	DeclaredTranscriptPath string `json:"declared_transcript_path,omitempty"`

	// TranscriptUnavailable is set when the agent stores child activity only in
	// the parent transcript. It prevents generic layout fallback from attaching
	// an unrelated file to this record during condensation.
	TranscriptUnavailable bool `json:"transcript_unavailable,omitempty"`

	// Files is the set of files touched by this subagent, merged into the
	// session's FilesTouched at completion time. Populated when the record
	// is completed; empty for a still in-flight record and for a completed
	// read-only subagent.
	Files []string `json:"files,omitempty"`

	// TokenUsage is this subagent's token usage, when the completing hook
	// payload provided one or the agent computed it from the subagent's
	// transcript. nil when unavailable.
	TokenUsage *agent.TokenUsage `json:"token_usage,omitempty"`

	// TokenUsageFromTranscript records that TokenUsage was computed from the
	// subagent's transcript at completion (or would have been, had that read
	// found usage) rather than reported by the agent. Condensation recomputes
	// such usage from the transcript it stores, which by then holds API calls
	// the agent had not yet written when it stopped.
	TokenUsageFromTranscript bool `json:"token_usage_from_transcript,omitempty"`

	// CompletedAt is when this record was completed (CompleteTaskRecord).
	// Zero means the record is still in flight. See the type doc comment.
	CompletedAt time.Time `json:"completed_at,omitempty"`
}

// AddTaskRecord records a subagent launch, replacing any existing entry with
// the same ToolUseID. Dedup by ToolUseID: a retried or duplicate launch event
// must not create two records for the same task, which would make
// RemoveTaskRecord leave a stale entry behind after the first is cleared.
func (s *State) AddTaskRecord(task TaskRecord) {
	for i, existing := range s.TaskRecords {
		if existing.ToolUseID == task.ToolUseID {
			s.TaskRecords[i] = task
			return
		}
	}
	s.TaskRecords = append(s.TaskRecords, task)
}

// EnsureTaskRecord adds a follow-up record only after an earlier completed
// record was materialized and removed. Existing unmaterialized content wins,
// but missing launch metadata is enriched for stop-before-start delivery.
func (s *State) EnsureTaskRecord(task TaskRecord) bool {
	if task.ToolUseID == "" {
		return false
	}
	if existing := s.FindTaskRecord(task.ToolUseID); existing != nil {
		if existing.AgentID == "" {
			existing.AgentID = task.AgentID
		}
		if existing.StartedAt.IsZero() {
			existing.StartedAt = task.StartedAt
		}
		if existing.SubagentType == "" {
			existing.SubagentType = task.SubagentType
		}
		if existing.TaskDescription == "" {
			existing.TaskDescription = task.TaskDescription
		}
		if existing.DeclaredTranscriptPath == "" {
			existing.DeclaredTranscriptPath = task.DeclaredTranscriptPath
		}
		return false
	}
	s.AddTaskRecord(task)
	return true
}

// FindSubagentInventory returns an entry that aliases state. Callers must use
// it only inside their current MutateSessionState closure.
func (s *State) FindSubagentInventory(agentID string) *SubagentInventoryEntry {
	for i := range s.SubagentInventory {
		if s.SubagentInventory[i].AgentID == agentID {
			return &s.SubagentInventory[i]
		}
	}
	return nil
}

// RegisterSubagent observes a stable child identity and optionally one child
// turn. Only a first child or first non-empty turn invalidates cached totals.
func (s *State) RegisterSubagent(agentID, turnID string) bool {
	if agentID == "" {
		return false
	}
	entry := s.FindSubagentInventory(agentID)
	newObservation := false
	if entry == nil {
		s.SubagentInventory = append(s.SubagentInventory, SubagentInventoryEntry{AgentID: agentID})
		entry = &s.SubagentInventory[len(s.SubagentInventory)-1]
		newObservation = true
	}
	if turnID != "" && !containsString(entry.ObservedTurnIDs, turnID) {
		entry.ObservedTurnIDs = append(entry.ObservedTurnIDs, turnID)
		newObservation = true
	}
	if newObservation {
		s.invalidateSubagentTokenUsage()
	}
	return newObservation
}

// RecordSubagentStop records a provisional stop. Stops can arrive before
// starts, so the same mutation also preserves a pending task record. A late
// start enriches that placeholder through EnsureTaskRecord.
func (s *State) RecordSubagentStop(agentID, turnID string) bool {
	newObservation := s.RegisterSubagent(agentID, turnID)
	if newObservation {
		s.EnsureTaskRecord(TaskRecord{ToolUseID: agentID, AgentID: agentID})
	}
	return newObservation
}

// UpdateSubagentTranscriptPaths enriches an already-observed child's path
// metadata. Resolution is not an inventory observation, so it deliberately
// does not advance SubagentLedgerVersion or invalidate token coverage.
func (s *State) UpdateSubagentTranscriptPaths(agentID, declaredPath, resolvedPath string) bool {
	entry := s.FindSubagentInventory(agentID)
	if entry == nil {
		return false
	}
	changed := false
	if declaredPath != "" && entry.DeclaredTranscriptPath != declaredPath {
		entry.DeclaredTranscriptPath = declaredPath
		changed = true
	}
	if resolvedPath != "" && entry.ResolvedTranscriptPath != resolvedPath {
		entry.ResolvedTranscriptPath = resolvedPath
		changed = true
	}
	return changed
}

// FinalizeSubagentTurn marks an observed turn finalized exactly once.
func (s *State) FinalizeSubagentTurn(agentID, turnID string) bool {
	if agentID == "" || turnID == "" {
		return false
	}
	entry := s.FindSubagentInventory(agentID)
	if entry == nil || !containsString(entry.ObservedTurnIDs, turnID) || containsString(entry.FinalizedTurnIDs, turnID) {
		return false
	}
	entry.FinalizedTurnIDs = append(entry.FinalizedTurnIDs, turnID)
	return true
}

func (s *State) invalidateSubagentTokenUsage() {
	s.SubagentLedgerVersion++
	s.TokenUsage = types.WithClearedSubagentTokens(s.TokenUsage, false)
	s.CheckpointTokenUsage = types.WithClearedSubagentTokens(s.CheckpointTokenUsage, false)
}

func containsString(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}

// RemoveTaskRecord clears the record for toolUseID, if present. No-op when no
// record matches. Retained for tests and any caller that genuinely wants to
// discard a record outright — ordinary completion should use
// CompleteTaskRecord instead, which keeps the record for the materializer.
func (s *State) RemoveTaskRecord(toolUseID string) {
	for i, existing := range s.TaskRecords {
		if existing.ToolUseID == toolUseID {
			s.TaskRecords = append(s.TaskRecords[:i], s.TaskRecords[i+1:]...)
			return
		}
	}
}

// FindTaskRecord returns a pointer to the record for toolUseID, or nil if
// none exists. The pointer aliases the slice element, so callers must not
// retain it across a mutation that could reallocate TaskRecords (e.g.
// AddTaskRecord, RemoveTaskRecord).
func (s *State) FindTaskRecord(toolUseID string) *TaskRecord {
	for i := range s.TaskRecords {
		if s.TaskRecords[i].ToolUseID == toolUseID {
			return &s.TaskRecords[i]
		}
	}
	return nil
}

// FindTaskRecordByAgentID returns the record whose AgentID is agentID, or nil.
// An empty agentID matches nothing. Used where the completing event names the
// subagent but not its tool_use_id (Claude Code's SubagentStop).
//
// A live (uncompleted) record wins over a completed one, should two records
// ever share an agent ID before condensation; a completed match is returned
// only when no live one exists, so a duplicate stop still reaches the
// exactly-once guard and is skipped. (Claude Code continues a subagent with
// SendMessage, which reuses the agent ID without a new Agent call, so it does
// not create a second record.)
func (s *State) FindTaskRecordByAgentID(agentID string) *TaskRecord {
	if agentID == "" {
		return nil
	}
	var completed *TaskRecord
	for i := range s.TaskRecords {
		rec := &s.TaskRecords[i]
		if rec.AgentID != agentID {
			continue
		}
		if rec.CompletedAt.IsZero() {
			return rec
		}
		if completed == nil {
			completed = rec
		}
	}
	return completed
}

// CompleteTaskRecord marks the record for toolUseID as consumed exactly
// once: it sets CompletedAt and returns true, or returns false — a no-op —
// when no record exists for toolUseID or it was already completed
// (CompletedAt already non-zero). This is the exactly-once completion guard
// equivalent to the old claim-and-remove semantics: whichever caller
// observes true proceeds with the capture, a racing duplicate sees false and
// skips.
//
// The data fields (DeclaredTranscriptPath, Files, TokenUsage) are NOT set
// here. They are populated separately by the producer after successful
// extraction, via direct field mutation on the claimed record within the
// same MutateSessionState closure that called CompleteTaskRecord — see
// strategy.CompleteTaskRecord, the producer-facing wrapper that pairs the
// claim with the attach inside one lock.
func (s *State) CompleteTaskRecord(toolUseID string, completedAt time.Time) bool {
	for i := range s.TaskRecords {
		if s.TaskRecords[i].ToolUseID != toolUseID {
			continue
		}
		if !s.TaskRecords[i].CompletedAt.IsZero() {
			return false
		}
		s.TaskRecords[i].CompletedAt = completedAt
		return true
	}
	return false
}

// HasTaskContent reports whether this session carries pending subagent task
// content: any task record — live (transcript-so-far still needs capturing)
// or completed-unmaterialized (awaiting condensation) — counts.
func (s *State) HasTaskContent() bool {
	return len(s.TaskRecords) > 0
}

// HasPendingWork reports whether this session holds work no checkpoint has
// captured yet: a turn-end step since the last condensation (StepCount), files
// still awaiting a commit (FilesTouched, including carry-forward), or subagent
// task records.
//
// It is the single answer to "is there anything here to condense or lose?" —
// lifecycle cleanup, doctor, the session sweeper, and condensation all ask it,
// and must not re-derive it from the parts. (Shadow-branch existence used to
// stand in for it; nothing writes git objects at turn end anymore.)
//
// It deliberately ignores FullyCondensed: a fully condensed session can still
// carry task records (a background subagent finishing after its session
// ended). Callers that must leave fully condensed sessions alone — doctor's
// ENDED classification, the zombie sweep, IsCondensableEndedSession — check
// FullyCondensed themselves, as they always have.
func (s *State) HasPendingWork() bool {
	return s.StepCount > 0 || s.HasPendingFiles() || s.HasTaskContent()
}

// HasPendingFiles reports whether files await a commit in any worktree: the
// home's FilesTouched or any OtherWorktrees entry's.
func (s *State) HasPendingFiles() bool {
	if len(s.FilesTouched) > 0 {
		return true
	}
	for _, work := range s.OtherWorktrees {
		if work != nil && len(work.FilesTouched) > 0 {
			return true
		}
	}
	return false
}

// PendingFileCount is the number of files awaiting a commit across every
// worktree: len(PendingFiles()).
func (s *State) PendingFileCount() int {
	return len(s.PendingFiles())
}

// PendingFiles is the repository paths awaiting a commit across every
// worktree (see HasPendingFiles), sorted. A path pending in two worktrees is
// listed once: a checkpoint records the paths it touched, as a set of
// repository paths, not per worktree.
func (s *State) PendingFiles() []string {
	files := slices.Clone(s.FilesTouched)
	for _, work := range s.OtherWorktrees {
		if work != nil {
			files = append(files, work.FilesTouched...)
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// WorktreeWork is a session's record of edits in one worktree other than its
// home: the same pair the home keeps in FilesTouched and TouchedFileHashes,
// plus that worktree's HEAD when they were recorded, which stands in for the
// home's BaseCommit.
type WorktreeWork struct {
	// Path is the worktree's root as git reports it from inside the worktree
	// (rev-parse --show-toplevel), for logs and display; the map key is
	// authoritative because it survives `git worktree move`.
	Path              string            `json:"path,omitempty"`
	BaseCommit        string            `json:"base_commit,omitempty"`
	FilesTouched      []string          `json:"files_touched,omitempty"`
	TouchedFileHashes map[string]string `json:"touched_file_hashes,omitempty"`
	// Incarnation is the marker of the worktree the edits were made in
	// (strategy's worktreeIncarnation): git reuses a removed worktree's ID, and
	// a record whose marker no longer matches belongs to the removed one. Empty
	// for the main worktree.
	Incarnation string `json:"incarnation,omitempty"`
}

// WorktreeKey is the OtherWorktrees key for the worktree with git ID
// worktreeID (paths.GetWorktreeID): the ID itself for a linked worktree, and
// "/" — which no worktree ID can contain — for the main worktree, whose ID is
// empty.
func WorktreeKey(worktreeID string) string {
	if worktreeID == "" {
		return "/"
	}
	return worktreeID
}

// LiveTaskRecords returns the records not yet completed (CompletedAt zero) —
// i.e. still in flight. In-flight consumers (the SessionEnd sweep's "any
// in-flight work?" check) must use this rather than the raw TaskRecords
// slice: since CompleteTaskRecord no longer removes a record, TaskRecords
// mixes live records with already-completed ones awaiting materialization.
func (s *State) LiveTaskRecords() []TaskRecord {
	var live []TaskRecord
	for _, r := range s.TaskRecords {
		if r.CompletedAt.IsZero() {
			live = append(live, r)
		}
	}
	return live
}

// NormalizeAfterLoad applies backward-compatible migrations to state loaded from disk.
// Call this after deserializing a State from JSON.
func (s *State) NormalizeAfterLoad(ctx context.Context) {
	// Normalize legacy phase values. "active_committed" was removed with the
	// 1:1 checkpoint model in favor of the state machine handling commits
	// during ACTIVE phase with immediate condensation.
	if s.Phase == "active_committed" {
		logCtx := logging.WithComponent(ctx, "session")
		logging.Info(logCtx, "migrating legacy active_committed phase to active",
			slog.String("session_id", s.SessionID),
		)
		s.Phase = PhaseActive
	}
	// Also normalize via PhaseFromString to handle any other legacy/unknown values.
	s.Phase = PhaseFromString(string(s.Phase))

	// Migrate transcript fields: CheckpointTranscriptStart replaces both
	// CondensedTranscriptLines and TranscriptLinesAtStart from older state files.
	if s.CheckpointTranscriptStart == 0 {
		if s.CondensedTranscriptLines > 0 {
			s.CheckpointTranscriptStart = s.CondensedTranscriptLines
		} else if s.TranscriptLinesAtStart > 0 {
			s.CheckpointTranscriptStart = s.TranscriptLinesAtStart
		}
	}
	// State written before TokenTranscriptStart existed counted tokens from
	// CheckpointTranscriptStart, so start there. An older CLI saving a shared
	// state drops the field again; the next load lands here the same way.
	if s.TokenTranscriptStart == nil {
		s.SetTokenStart(s.CheckpointTranscriptStart)
	}
	// Clear deprecated fields so they aren't re-persisted.
	// Note: this is a one-way migration. If the state is re-saved, older CLI versions
	// will see 0 for these fields and fall back to scoping from the transcript start.
	// This is acceptable since CLI upgrades are monotonic and the worst case is
	// redundant transcript content in a condensation, not data loss.
	s.ClearLegacyTranscriptOffsets()

	// Codex states saved before the authoritative child ledger cannot claim an
	// exact child aggregate. Keep any exact task-record IDs as discovery hints,
	// but make their coverage conservative and invalidate old totals.
	if s.AgentType == agent.AgentTypeCodex {
		if s.SubagentInventoryComplete == nil {
			incomplete := false
			s.SubagentInventoryComplete = &incomplete
			for _, record := range s.TaskRecords {
				if record.AgentID != "" && s.FindSubagentInventory(record.AgentID) == nil {
					s.SubagentInventory = append(s.SubagentInventory, SubagentInventoryEntry{AgentID: record.AgentID})
				}
			}
			s.TokenUsage = types.WithClearedSubagentTokens(s.TokenUsage, false)
			s.CheckpointTokenUsage = types.WithClearedSubagentTokens(s.CheckpointTokenUsage, false)
		}
		if s.SubagentTokensBaselineComplete == nil {
			incomplete := false
			s.SubagentTokensBaselineComplete = &incomplete
		}
	}
}

// ClearLegacyTranscriptOffsets clears deprecated transcript offset fields so
// callers that intentionally reset CheckpointTranscriptStart do not re-persist
// stale legacy state.
func (s *State) ClearLegacyTranscriptOffsets() {
	s.CondensedTranscriptLines = 0
	s.TranscriptLinesAtStart = 0
}

// RecordCheckpointID appends cid to CheckpointIDs unless it is empty or
// already listed, in which case it keeps its original position.
func (s *State) RecordCheckpointID(cid id.CheckpointID) {
	if cid.IsEmpty() || slices.Contains(s.CheckpointIDs, cid) {
		return
	}
	s.CheckpointIDs = append(s.CheckpointIDs, cid)
}

// PreviousCheckpointIDFor returns the checkpoint before cid in this session's
// CheckpointIDs, for checkpoint Metadata.PreviousCheckpointID: the entry
// before cid when it is listed, otherwise the last entry, which is what cid
// follows once RecordCheckpointID appends it. It returns the empty ID for the
// session's first checkpoint.
func (s *State) PreviousCheckpointIDFor(cid id.CheckpointID) id.CheckpointID {
	before := s.CheckpointIDs
	if i := slices.Index(s.CheckpointIDs, cid); i >= 0 {
		before = s.CheckpointIDs[:i]
	}
	if len(before) == 0 {
		return id.EmptyCheckpointID
	}
	return before[len(before)-1]
}

// PendingCondensationID returns the checkpoint ID reserved for an in-progress
// condensation, or the empty ID when no attempt is pending.
func (s *State) PendingCondensationID() id.CheckpointID {
	if s.CondensationAttempt == nil {
		return id.EmptyCheckpointID
	}
	return s.CondensationAttempt.CheckpointID
}

// BeginCondensationAttempt records a checkpoint ID before its persistent write.
func (s *State) BeginCondensationAttempt(checkpointID id.CheckpointID) {
	s.CondensationAttempt = &CondensationAttempt{CheckpointID: checkpointID}
}

// RequireCondensationRecovery keeps legacy orphan reconciliation enabled for
// the current attempt. It has no effect when no attempt is pending.
func (s *State) RequireCondensationRecovery() {
	if s.CondensationAttempt != nil {
		s.CondensationAttempt.RecoveryPending = true
	}
}

// NeedsCondensationRecovery reports whether doctor must reconcile a checkpoint
// written before attempt IDs existed.
func (s *State) NeedsCondensationRecovery() bool {
	return s.CondensationAttempt != nil && s.CondensationAttempt.RecoveryPending
}

// ClearCondensationAttempt completes or abandons the pending condensation.
func (s *State) ClearCondensationAttempt() {
	s.CondensationAttempt = nil
}

// TokenStart returns the transcript position the next checkpoint counts tokens
// from. See TokenTranscriptStart.
func (s *State) TokenStart() int {
	if s.TokenTranscriptStart == nil {
		return s.CheckpointTranscriptStart
	}
	return *s.TokenTranscriptStart
}

// SetTokenStart records that tokens up to pos are stored in a checkpoint. It
// always assigns a fresh pointer so shallow copies of a state never share it.
func (s *State) SetTokenStart(pos int) {
	s.TokenTranscriptStart = &pos
}

// AdvanceCheckpointWindow moves both transcript offsets to pos after a
// condensation stored the transcript and its tokens up to pos. A condensation
// that could not read the transcript reports pos 0 and stored no transcript
// tokens, so the token offset stays put rather than moving back and letting
// the next checkpoint count everything again.
func (s *State) AdvanceCheckpointWindow(pos int) {
	tokenStart := pos
	if pos == 0 {
		tokenStart = s.TokenStart()
	}
	s.CheckpointTranscriptStart = pos
	s.SetTokenStart(tokenStart)
}

// AdvanceDisplayWindow moves only CheckpointTranscriptStart to pos, for paths
// that change what a checkpoint shows without storing tokens: the turn-end
// advances past already-condensed content, and carry-forward's restart at 0.
// The token offset is pinned first so an unset one cannot follow
// CheckpointTranscriptStart through TokenStart's fallback.
func (s *State) AdvanceDisplayWindow(pos int) {
	s.SetTokenStart(s.TokenStart())
	s.CheckpointTranscriptStart = pos
}

// RebaselineSubagentTokens snapshots the current cumulative subagent total
// (TokenUsage.SubagentTokens) into SubagentTokensBaseline so the next checkpoint
// window's CheckpointTokenUsage.SubagentTokens is rescoped to "since this
// re-baseline" rather than re-reporting the full cumulative subagent total.
//
// The invariant is: every site that starts a fresh checkpoint window by clearing
// CheckpointTokenUsage MUST also re-baseline. Callers: the condensation reset
// helper (resetCheckpointWindow) and attach. Session adoption deliberately does
// not: it continues the source's token window.
func (s *State) RebaselineSubagentTokens() {
	s.ChildSessionTokensBaseline = s.ChildSessionTokens
	// Legacy agents without a snapshot retain their existing window baseline.
	if s.TokenUsage == nil && s.AgentType != agent.AgentTypeCodex {
		return
	}
	if s.TokenUsage == nil || (s.TokenUsage.SubagentTokensComplete != nil && !*s.TokenUsage.SubagentTokensComplete) {
		incomplete := false
		s.SubagentTokensBaseline = nil
		s.SubagentTokensBaselineComplete = &incomplete
		return
	}
	// A nil marker retains the historic behaviour: the implicit initial
	// baseline is exact zero. An explicit complete marker can intentionally
	// snapshot a nil aggregate for an authoritative empty inventory.
	complete := true
	s.SubagentTokensBaseline = s.TokenUsage.SubagentTokens
	s.SubagentTokensBaselineComplete = &complete
}

// MaxCreditedChildCalls bounds State.CreditedChildCalls. A repeated stop
// arrives within moments of the first, so only recent calls need remembering.
const MaxCreditedChildCalls = 256

// CreditedChildCall identifies a child task call whose usage was credited to
// ChildSessionTokens. ToolUseID is the task record key: the call ID, or a key
// minted from it ("<callID>-...") when a provider reused the call ID.
// StartedAtMs is the call's start in Unix milliseconds, 0 when unknown.
type CreditedChildCall struct {
	ToolUseID   string `json:"tool_use_id"`
	AgentID     string `json:"agent_id,omitempty"`
	StartedAtMs int64  `json:"started_at_ms,omitempty"`
}

// matches reports whether a stop for call repeats this credited call. It
// mirrors the CLI's completion-record keying: the same child under the same
// call ID (or a key minted from it), with the same start. An unknown start on
// either side cannot tell a repeat from a new call on the child, so it
// matches, as completion-record keying skips it rather than double count.
func (c CreditedChildCall) matches(call CreditedChildCall) bool {
	if c.AgentID != call.AgentID || !sameCallKey(c.ToolUseID, call.ToolUseID) {
		return false
	}
	return c.StartedAtMs == 0 || call.StartedAtMs == 0 || c.StartedAtMs == call.StartedAtMs
}

func sameCallKey(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"-") || strings.HasPrefix(b, a+"-")
}

// ClaimChildCallCredit records call as credited and reports true, or reports
// false when an earlier stop already credited it. Callers check and credit in
// the same session-state mutation.
func (s *State) ClaimChildCallCredit(call CreditedChildCall) bool {
	for _, credited := range s.CreditedChildCalls {
		if credited.matches(call) {
			return false
		}
	}
	s.CreditedChildCalls = append(s.CreditedChildCalls, call)
	if excess := len(s.CreditedChildCalls) - MaxCreditedChildCalls; excess > 0 {
		s.CreditedChildCalls = slices.Clone(s.CreditedChildCalls[excess:])
	}
	return true
}

// AddChildSessionTokens adds a child session's usage to ChildSessionTokens.
func (s *State) AddChildSessionTokens(usage *agent.TokenUsage) {
	if !usageHasTokens(usage) {
		return
	}
	s.ChildSessionTokens = types.AddTokenUsage(s.ChildSessionTokens, usage)
}

// PendingChildSessionTokens is the child-session usage no checkpoint has
// stored yet: ChildSessionTokens since the last window reset. nil when none.
func (s *State) PendingChildSessionTokens() *agent.TokenUsage {
	pending := types.SubtractTokenUsage(s.ChildSessionTokens, s.ChildSessionTokensBaseline)
	if !usageHasTokens(pending) {
		return nil
	}
	return pending
}

// TotalTokenUsage is the session's token total for display: TokenUsage with
// ChildSessionTokens folded into its subagent total.
func (s *State) TotalTokenUsage() *agent.TokenUsage {
	return WithChildSessionTokens(s.TokenUsage, s.ChildSessionTokens)
}

// WithChildSessionTokens returns usage with child added to its subagent
// total, leaving usage itself untouched. usage is returned as is when child
// holds no tokens.
func WithChildSessionTokens(usage, child *agent.TokenUsage) *agent.TokenUsage {
	if !usageHasTokens(child) {
		return usage
	}
	var combined agent.TokenUsage
	if usage != nil {
		combined = *usage
	}
	combined.SubagentTokens = types.AddTokenUsage(combined.SubagentTokens, child)
	return &combined
}

func usageHasTokens(usage *agent.TokenUsage) bool {
	if usage == nil {
		return false
	}
	if usage.InputTokens > 0 || usage.CacheCreationTokens > 0 || usage.CacheReadTokens > 0 || usage.OutputTokens > 0 || usage.APICallCount > 0 {
		return true
	}
	return usageHasTokens(usage.SubagentTokens)
}

// IsStale returns true when a session hasn't seen interaction for longer than
// StaleSessionThreshold. Falls back to StartedAt when LastInteractionTime is
// nil (sessions created before interaction tracking was added).
// IsStuckActive returns true if the session is in ACTIVE phase but has not had
// any interaction for longer than StuckActiveThreshold. Falls back to StartedAt
// when LastInteractionTime is nil, so brand-new sessions are not falsely flagged.
func (s *State) IsStuckActive() bool {
	if !s.Phase.IsActive() {
		return false
	}
	ref := s.LastInteractionTime
	if ref == nil {
		ref = &s.StartedAt
	}
	return time.Since(*ref) > StuckActiveThreshold
}

// OwnerLiveness reports the liveness of this session's recorded owner process.
// It returns proclive.LivenessUnknown when no owner was recorded (legacy
// sessions, or sessions where the owner couldn't be resolved), so callers can
// fall back to the time-based IsStuckActive heuristic.
func (s *State) OwnerLiveness() proclive.Liveness {
	if s.Owner == nil {
		return proclive.LivenessUnknown
	}
	return proclive.Check(*s.Owner)
}

// OwnerExited reports true when this session's owning agent process is gone —
// exited cleanly, crashed, was killed, or the machine rebooted — without a
// SessionStop hook firing. Unlike IsStuckActive (a time-based heuristic), this
// is detected immediately, regardless of how recently the session interacted.
// It returns false when liveness is Unknown (no owner recorded, cross-host
// state, or an unsupported platform) so behavior degrades to the
// StuckActiveThreshold timeout.
//
// It deliberately covers IDLE as well as ACTIVE. An agent that finishes its
// last turn and then quits leaves the session IDLE, so gating on ACTIVE alone
// missed precisely the sessions left behind by agents with no session-end hook
// (Codex before 0.146) or killed before that hook could run: they lingered as
// "active" in `entire status` until StaleSessionThreshold deleted the state
// file outright, discarding pending checkpoint work instead of condensing it.
// Only already-finalized sessions are excluded — see IsEnded.
func (s *State) OwnerExited() bool {
	if s.IsEnded() {
		return false
	}
	return s.OwnerLiveness() == proclive.LivenessDead
}

// IsEnded reports whether this session has been finalized — the canonical
// "no longer a live session" predicate.
//
// Both halves matter and neither implies the other in practice: Phase is what
// the state machine sets, EndedAt is what the finalizing write stamps, and a
// state file can carry one without the other (a legacy record, or a partial
// write). Callers that filter for active sessions must agree on this rule, so
// it lives here rather than being re-spelled at each site.
func (s *State) IsEnded() bool {
	return s.Phase == PhaseEnded || s.EndedAt != nil
}

func (s *State) IsStale() bool {
	// Imported sessions are historical, read-only records reconstructed from
	// pre-existing transcripts; their timestamps are always old by nature.
	// Never auto-purge them or they'd vanish from `entire session list` on the
	// first read after import.
	if s.Kind.IsImported() {
		return false
	}
	var since time.Duration
	if s.LastInteractionTime != nil {
		since = time.Since(*s.LastInteractionTime)
	} else {
		since = time.Since(s.StartedAt)
	}
	return since > StaleSessionThreshold
}

// StateStore provides low-level operations for managing session state files.
//
// StateStore is a primitive for session state persistence. It is NOT the same as
// the Sessions interface - it only handles state files in .git/entire-sessions/,
// not the full session data which includes checkpoint content.
//
// Use StateStore directly in strategies for performance-critical state operations.
// Use the Sessions interface (when implemented) for high-level session management.
type StateStore struct {
	// stateDir is the absolute directory session state files live in. It is kept
	// for messages and for the go-test isolation guard; every read and write
	// goes through the root below instead.
	stateDir string

	// parent is the git common directory stateDir sits in, and dirName is
	// stateDir's name within it. All I/O is a name inside parent's shared
	// *os.Root, so a session ID that escaped validation still cannot escape
	// .git — see the gitdir package for why that is structural here rather than
	// a precondition each method re-checks.
	//
	// Under test, NewStateStoreWithDir supplies a temp directory as a stand-in
	// for the common dir; the shape is identical.
	parent  string
	dirName string
}

// newStateStoreAt builds a store for the state directory inside commonDir.
func newStateStoreAt(commonDir string) *StateStore {
	return &StateStore{
		stateDir: filepath.Join(commonDir, SessionStateDirName),
		parent:   commonDir,
		dirName:  SessionStateDirName,
	}
}

// dirRoot returns the shared root the state directory is a name inside. gitdir
// memoizes per directory, so this is a map lookup rather than an open.
func (s *StateStore) dirRoot() (*os.Root, error) {
	return gitdir.OpenAt(s.parent) //nolint:wrapcheck // gitdir names the directory and returns a missing one unwrapped for os.IsNotExist
}

// name renders a file in the state directory as a name relative to dirRoot.
func (s *StateStore) name(file string) string {
	return s.dirName + "/" + file
}

// NewStateStore creates a new state store.
// Uses the git common dir to store session state (shared across worktrees).
func NewStateStore(ctx context.Context) (*StateStore, error) {
	commonDir, err := gitdir.CommonDir(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get git common dir: %w", err)
	}
	if err := ensureTestIsolatedStateDir(commonDir); err != nil {
		return nil, err
	}
	return newStateStoreAt(commonDir), nil
}

// NewStateStoreForWorktree returns the state store for the repository at
// worktreeRoot, independent of the process's working directory. Callers that
// operate on a repo passed as an argument (e.g. agent import) must use this:
// the CWD-resolved NewStateStore writes session state into whatever repo the
// process happens to run in, which is how test fixtures once leaked into a
// developer's real .git/entire-sessions and hijacked commit linking.
func NewStateStoreForWorktree(ctx context.Context, worktreeRoot string) (*StateStore, error) {
	// An empty root would silently degrade to the process CWD (cmd.Dir = ""),
	// reproducing exactly the accidental-repo leak this constructor exists to
	// prevent.
	if worktreeRoot == "" {
		return nil, errors.New("worktree root required to scope the session state store")
	}
	commonDir, err := gitdir.CommonDirForWorktree(ctx, worktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve git common dir for %s: %w", worktreeRoot, err)
	}
	// Same go-test guard as NewStateStore: an explicit root computed from the
	// process CWD in a non-isolated test is just as accidental as the CWD
	// itself.
	if err := ensureTestIsolatedStateDir(commonDir); err != nil {
		return nil, err
	}
	return newStateStoreAt(commonDir), nil
}

// NewStateStoreForCommonDir creates a state store for the repository whose
// git common directory is commonDir, already resolved by the caller (for
// instance with gitdir.CommonDirForPath, which ignores a hook's inherited
// GIT_DIR where NewStateStoreForWorktree honors it).
func NewStateStoreForCommonDir(commonDir string) (*StateStore, error) {
	if !filepath.IsAbs(commonDir) {
		return nil, fmt.Errorf("git common dir %q is not absolute", commonDir)
	}
	if err := ensureTestIsolatedStateDir(commonDir); err != nil {
		return nil, err
	}
	return newStateStoreAt(commonDir), nil
}

// ensureTestIsolatedStateDir fails loud when `go test` code reaches a
// session state directory outside the temp root: the test is missing repo
// isolation (testutil.InitRepo + t.Chdir, or NewStateStoreForWorktree /
// NewStateStoreWithDir with a temp repo). Silence here is how fixture
// sessions once landed in a real repo's .git/entire-sessions and were then
// picked up by commit-to-session linking. Spawned binaries are unaffected:
// testing.Testing() is false in subprocesses, and integration/e2e harnesses
// isolate via environment instead.
func ensureTestIsolatedStateDir(commonDir string) error {
	if !testing.Testing() {
		return nil
	}
	// getGitCommonDir can return a cwd-relative ".git"; the temp-root
	// comparison needs the absolute location.
	if abs, err := filepath.Abs(commonDir); err == nil {
		commonDir = abs
	}
	if underTempRoot(commonDir) {
		return nil
	}
	return fmt.Errorf(
		"session state dir %q escapes test isolation; give the test an isolated repo (testutil.InitRepo + t.Chdir) or scope the store explicitly",
		filepath.Join(commonDir, SessionStateDirName))
}

// underTempRoot reports whether path is inside the OS temp root, comparing
// both the literal and symlink-resolved forms (macOS presents /var/folders
// and /private/var/folders for the same tree).
func underTempRoot(path string) bool {
	roots := []string{filepath.Clean(os.TempDir())}
	if resolved, err := filepath.EvalSymlinks(roots[0]); err == nil && resolved != roots[0] {
		roots = append(roots, resolved)
	}
	candidates := []string{filepath.Clean(path)}
	if resolved, err := filepath.EvalSymlinks(candidates[0]); err == nil && resolved != candidates[0] {
		candidates = append(candidates, resolved)
	}
	for _, root := range roots {
		for _, c := range candidates {
			if c == root || strings.HasPrefix(c, root+string(os.PathSeparator)) {
				return true
			}
		}
	}
	return false
}

// NewStateStoreWithDir creates a new state store with a custom directory.
// This is useful for testing.
func NewStateStoreWithDir(stateDir string) *StateStore {
	return &StateStore{
		stateDir: stateDir,
		parent:   filepath.Dir(stateDir),
		dirName:  filepath.Base(stateDir),
	}
}

// Load loads the session state for the given session ID.
// Returns (nil, nil) when session file doesn't exist or session is stale (not an error condition).
// Stale sessions (ended longer than StaleSessionThreshold ago) are automatically deleted.
func (s *StateStore) Load(ctx context.Context, sessionID string) (*State, error) {
	return s.load(ctx, sessionID, true)
}

// LoadReadOnly is Load for a caller that must not change what it reads: a
// store this process does not own (another repository's), or a passive
// lookup. A stale record is returned as-is, with IsStale true, never deleted.
func (s *StateStore) LoadReadOnly(ctx context.Context, sessionID string) (*State, error) {
	return s.load(ctx, sessionID, false)
}

// load reads one session. When deleteStale is false the record is returned
// as-is instead of being cleaned up, so a passive caller can report what
// exists without observation changing it.
func (s *StateStore) load(ctx context.Context, sessionID string, deleteStale bool) (*State, error) {
	// Validate session ID to prevent path traversal
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return nil, fmt.Errorf("invalid session ID: %w", err)
	}

	root, err := s.dirRoot()
	if os.IsNotExist(err) {
		// The directory the state dir would live in does not exist, so neither
		// does the session. Same contract as a missing state file.
		return nil, nil //nolint:nilnil // nil,nil indicates session not found (expected case)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open session state directory: %w", err)
	}

	data, err := osroot.ReadFileNoFollow(root, s.name(sessionID+".json"))
	if os.IsNotExist(err) {
		return nil, nil //nolint:nilnil // nil,nil indicates session not found (expected case)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read session state: %w", err)
	}

	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to unmarshal session state: %w", err)
	}
	state.NormalizeAfterLoad(ctx)

	if state.IsStale() {
		if !deleteStale {
			return &state, nil
		}
		logCtx := logging.WithComponent(ctx, "session")
		logging.Debug(logCtx, "deleting stale session state",
			slog.String("session_id", sessionID),
		)
		_ = s.Clear(ctx, sessionID) //nolint:errcheck // best-effort cleanup of stale session
		return nil, nil             //nolint:nilnil // stale session treated as not found
	}

	return &state, nil
}

// Save saves the session state atomically.
func (s *StateStore) Save(ctx context.Context, state *State) error {
	_ = ctx // Reserved for future use

	// Validate session ID to prevent path traversal
	if err := validation.ValidateSessionID(state.SessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}

	// Every path below is a name inside the git common dir's shared root, so the
	// session-ID-derived destination cannot escape .git even if validation were
	// ever bypassed (defense in depth; the ID is already validated above).
	root, err := s.dirRoot()
	if err != nil {
		return fmt.Errorf("failed to open session state directory: %w", err)
	}
	if err := osroot.MkdirAllNoSymlink(root, s.dirName, 0o750); err != nil {
		return fmt.Errorf("failed to create session state directory: %w", err)
	}

	data, err := jsonutil.MarshalIndentWithNewline(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal session state: %w", err)
	}

	fileName := s.name(state.SessionID + ".json")
	if err := jsonutil.WriteFileAtomicIn(root, fileName, data, 0o600); err != nil {
		return fmt.Errorf("failed to write session state file: %w", err)
	}
	return nil
}

// Clear removes the session state file for the given session ID.
func (s *StateStore) Clear(ctx context.Context, sessionID string) error {
	_ = ctx // Reserved for future use

	// Validate session ID to prevent path traversal
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}

	// Remove all files for this session (state .json, .model hint, any future
	// hint files). Match by literal prefix rather than filepath.Glob: the
	// session ID is user-controlled, and a glob pattern would let metacharacters
	// match and delete other sessions' files. os.Root ensures traversal-resistant
	// removal.
	root, err := s.dirRoot()
	if os.IsNotExist(err) {
		return nil // nothing to clear
	}
	if err != nil {
		return fmt.Errorf("failed to open session state directory for cleanup: %w", err)
	}
	for _, name := range s.matchSessionFiles(root, sessionID) {
		_ = osroot.RemoveNoSymlinks(root, s.name(name)) //nolint:errcheck // best-effort cleanup
	}

	return nil
}

// matchSessionFiles returns the names (not paths) of files in the state
// directory that belong to the given session ID — i.e. "<sessionID>.<ext>". It
// uses literal prefix matching, never glob patterns, so a session ID containing
// glob metacharacters cannot match unrelated files.
func (s *StateStore) matchSessionFiles(root *os.Root, sessionID string) []string {
	entries, err := osroot.ReadDirNoSymlinks(root, s.dirName)
	if err != nil {
		return nil // missing/unreadable dir => nothing to clear
	}
	prefix := sessionID + "."
	var matched []string
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, prefix) {
			matched = append(matched, name)
		}
	}
	return matched
}

// RemoveAll removes the entire session state directory.
// This is used during uninstall to completely remove all session state.
func (s *StateStore) RemoveAll() error {
	root, err := s.dirRoot()
	if err != nil {
		return fmt.Errorf("failed to open session state directory: %w", err)
	}
	if err := root.RemoveAll(s.dirName); err != nil {
		return fmt.Errorf("failed to remove session state directory: %w", err)
	}
	return nil
}

// List returns all session states, deleting any that have gone stale.
func (s *StateStore) List(ctx context.Context) ([]*State, error) {
	return s.list(ctx, true)
}

// ListReadOnly returns every persisted session without deleting or hiding
// stale records.
//
// `entire status` is the caller this exists for: asking what is happening must
// not change what is happening. Cleanup stays with the callers that own it —
// doctor and the session sweeper — which keep using List.
func (s *StateStore) ListReadOnly(ctx context.Context) ([]*State, error) {
	return s.list(ctx, false)
}

func (s *StateStore) list(ctx context.Context, deleteStale bool) ([]*State, error) {
	root, err := s.dirRoot()
	if err != nil {
		return nil, fmt.Errorf("failed to open session state directory: %w", err)
	}
	entries, err := osroot.ReadDirNoSymlinks(root, s.dirName)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read session state directory: %w", err)
	}

	var states []*State
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".tmp") {
			continue // Skip temp files
		}

		sessionID := strings.TrimSuffix(entry.Name(), ".json")
		state, err := s.load(ctx, sessionID, deleteStale)
		if err != nil {
			continue // Skip corrupted state files
		}
		if state == nil {
			continue // Not found or stale (Load handles cleanup)
		}

		states = append(states, state)
	}
	return states, nil
}

// ClearGitCommonDirCache clears the cached git common dir.
// Useful for testing when changing directories.
func ClearGitCommonDirCache() {
	gitdir.ClearCache()
}

// GetGitCommonDir returns the .git common directory for the current working
// directory, absolute. In a regular checkout this is .git/; in a worktree, it's
// the main repo's .git/ (not .git/worktrees/<name>/). Result is cached per
// working directory.
//
// The resolution lives in gitdir, which also owns the *os.Root over the same
// directory — this stays as the name 19 call sites already import. It used to be
// one of two hand-rolled copies of the same git subprocess, the other in
// strategy with no cache at all.
func GetGitCommonDir(ctx context.Context) (string, error) {
	return gitdir.CommonDir(ctx) //nolint:wrapcheck // gitdir already names the failure and the command it ran
}
