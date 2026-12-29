// Package agent provides interfaces and types for integrating with coding agents.
// It abstracts agent-specific behavior (hooks, log parsing, session storage) so that
// the same Strategy implementations can work with any coding agent.
package agent

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// Agent defines the interface for interacting with a coding agent.
// Each agent implementation (Claude Code, Cursor, Aider, etc.) converts its
// native format to the normalized types defined in this package.
//
// The interface is organized into three groups:
//   - Identity (5 methods): Name, Type, Description, DetectPresence, ProtectedDirs
//   - Transcript Storage (3 methods): ReadTranscript, ChunkTranscript, ReassembleTranscript
//   - Legacy (6 methods): Will be moved to optional interfaces or removed in a future phase
type Agent interface {
	// --- Identity ---

	// Name returns the agent registry key (e.g., "claude-code", "codex")
	Name() types.AgentName

	// Type returns the agent type identifier (e.g., "Claude Code", "Codex")
	// This is stored in metadata and trailers.
	Type() types.AgentType

	// Description returns a human-readable description for UI
	Description() string

	// DetectPresence checks if this agent is configured in the repository
	DetectPresence(ctx context.Context) (bool, error)

	// ProtectedDirs returns repo-root-relative directories that Entire must never
	// record as session changes or capture into a checkpoint.
	// Examples: [".claude"] for Claude, [".codex"] for Codex.
	ProtectedDirs() []string

	// --- Transcript Storage ---

	// ReadTranscript reads the raw transcript bytes for a session.
	ReadTranscript(sessionRef string) ([]byte, error)

	// ChunkTranscript splits a transcript into chunks if it exceeds maxSize.
	// Returns a slice of chunks. If the transcript fits in one chunk, returns single-element slice.
	// The chunking is format-aware: JSONL splits at line boundaries, JSON splits message arrays.
	ChunkTranscript(ctx context.Context, content []byte, maxSize int) ([][]byte, error)

	// ReassembleTranscript combines chunks back into a single transcript.
	// Handles format-specific reassembly (JSONL concatenation, JSON message merging).
	ReassembleTranscript(chunks [][]byte) ([]byte, error)

	// --- Legacy methods (will move to optional interfaces in Phase 4) ---

	// GetSessionID extracts session ID from hook input.
	GetSessionID(input *HookInput) string

	// GetSessionDir returns where agent stores session data for this repo.
	GetSessionDir(repoPath string) (string, error)

	// ResolveSessionFile returns the path to the session transcript file.
	//
	// SECURITY CONTRACT: agentSessionID is used to build a filesystem path and
	// some implementations use it as a directory component or (Codex/Pi) return
	// it verbatim when absolute. Callers that source agentSessionID from
	// untrusted data (e.g. checkpoint metadata on the shared
	// entire/checkpoints/v1 branch, hook input) MUST validate it with
	// validation.ValidateSessionID or resolve it through SessionStore.SessionFile,
	// which applies that validation centrally. Do not call this method directly
	// with unvalidated input.
	ResolveSessionFile(sessionDir, agentSessionID string) string

	// ReadSession reads session data from agent's storage.
	ReadSession(input *HookInput) (*AgentSession, error)

	// WriteSession writes session data for resumption.
	WriteSession(ctx context.Context, session *AgentSession) error

	// FormatResumeCommand returns command to resume a session.
	FormatResumeCommand(sessionID string) string
}

// HookSupport is implemented by agents with lifecycle hooks.
// This optional interface allows agents like Claude Code and Cursor to
// install and manage hooks that notify Entire of agent events.
//
// The interface is organized into two groups:
//   - Hook Mapping (2 methods): HookNames, ParseHookEvent
//   - Hook Management (3 methods): InstallHooks, UninstallHooks, AreHooksInstalled
type HookSupport interface {
	Agent

	// HookNames returns the hook verbs this agent supports.
	// These become subcommands under `entire hooks <agent>`.
	// e.g., ["stop", "user-prompt-submit", "session-start", "session-end"]
	HookNames() []string

	// ParseHookEvent translates an agent-native hook into a normalized lifecycle Event.
	// Returns nil if the hook has no lifecycle significance (e.g., pass-through hooks).
	// This is the core contribution surface for new agent implementations.
	ParseHookEvent(ctx context.Context, hookName string, stdin io.Reader) (*Event, error)

	// InstallHooks installs agent-specific hooks.
	// If force is true, removes existing Entire hooks before installing.
	// Returns the number of hooks installed.
	//
	// Installed hook commands must always name the "entire" binary, never a
	// path derived from repository content. Implementations recognize the
	// legacy local-dev command shapes (see LegacyLocalDevHookScript) only so
	// they can replace them.
	InstallHooks(ctx context.Context, force bool) (int, error)

	// UninstallHooks removes installed hooks
	UninstallHooks(ctx context.Context) error

	// AreHooksInstalled reports whether hooks are currently installed, and
	// returns an error when the agent could not find out.
	//
	// The two are different answers and callers may act on the difference: "no
	// hooks" means there is nothing to remove, while an error means the state is
	// unknown and hooks may well be installed. Built-in agents read a local
	// config file, where absent means absent, so they report no error. An
	// external agent answers over a subprocess that can crash, time out, or
	// print junk, and reports that as an error rather than as "no hooks".
	AreHooksInstalled(ctx context.Context) (bool, error)
}

// HookConfigState describes how an agent's installed Entire hook config
// compares to what InstallHooks would write today.
type HookConfigState int

const (
	// HooksAbsent means Entire hooks are not installed for this agent here.
	HooksAbsent HookConfigState = iota
	// HooksCurrent means the installed hooks match what would be written today.
	HooksCurrent
	// HooksOutdated means Entire hooks are installed but stale — an older CLI
	// wrote a config that no longer matches the current one. Fix:
	// `entire agent add <agent>`; add --force if that does not fix it.
	HooksOutdated
	// HooksForOtherHost means Entire's hooks are the form install writes on
	// the other OS (sh or Windows), which this host's agent cannot run, so no
	// hook fires here. Usually a hooks file committed from a teammate's
	// checkout. Fix: `entire agent add <agent>`, which rewrites the file for
	// this OS and, if it is committed, breaks it for the other OS.
	HooksForOtherHost
)

// HookFreshness is implemented by hook-supporting agents that can report
// whether their installed config has drifted from the current one.
//
// AreHooksInstalled answers "is Entire wired up here at all?" — for agents
// whose hook config is a generated file checked into the repo, that stays true
// forever even after the generated content goes stale, because the file is
// still present and still recognisably Entire's. CheckHookConfig answers the
// separate question "is what's installed still what we'd write today?", so
// `entire status` and `entire doctor` can flag a stale config instead of
// reporting it healthy while its hooks silently no-op.
//
// Implementations must be read-only: they are diagnostics and must never
// modify the agent's config.
type HookFreshness interface {
	Agent

	// CheckHookConfig reports whether this agent's Entire hook config is
	// absent, current, or outdated in the current repo.
	CheckHookConfig(ctx context.Context) HookConfigState
}

// StaleHookReporter is implemented by hook-supporting agents whose install
// also rewrites Entire hooks that older CLIs wrote: pruning ones this CLI no
// longer writes (for Claude Code, the retired post-todo hook) or updating ones
// whose shape changed (Claude Code's hook timeouts). `entire enable` asks before
// installing, so it can say it updated them instead of reporting the hooks as
// already installed. Implementations must be read-only.
type StaleHookReporter interface {
	Agent

	// HasStaleManagedHooks reports whether the agent's hook config holds
	// Entire hooks the next install will remove or update.
	HasStaleManagedHooks(ctx context.Context) bool
}

// HookTimeoutRepairer is implemented by agents whose Entire hooks carry
// timeouts that configs written by older CLIs lack. `entire doctor` offers
// the repair, because a user who already enabled Entire has no reason to run
// enable again. The repair must only give Entire's own hooks a missing
// timeout and leave everything the user chose as it is.
type HookTimeoutRepairer interface {
	Agent

	// HasMissingHookTimeouts reports whether RepairHookTimeouts would rewrite
	// the hook config, so doctor can say so before asking. Read-only; an
	// absent or unreadable config reports false.
	HasMissingHookTimeouts(ctx context.Context) bool

	// RepairHookTimeouts adds the missing timeouts and reports whether it
	// rewrote the hook config. An absent config is not an error.
	RepairHookTimeouts(ctx context.Context) (bool, error)
}

// MissingHookInstaller is implemented by agents whose install can add only the
// hooks this CLI writes that are absent, leaving every other entry as it is.
// `entire doctor` uses it, with the user's yes or --force, when a
// RequiredHooksReporter says hooks this CLI needs are missing. A full install
// would also drop every Entire hook it does not know, which includes hooks a
// teammate's newer CLI wrote; this one never removes or rewrites a hook,
// backfills no timeout on an existing entry and touches no permission rule.
type MissingHookInstaller interface {
	Agent

	// InstallMissingHooks adds the absent hooks and returns how many it
	// added. With none to add it does not write the config.
	InstallMissingHooks(ctx context.Context) (int, error)
}

// EffectiveHookDiagnostics marks agents whose effective hook state is reported
// by an agent-owned diagnostic surface rather than generic freshness output.
type EffectiveHookDiagnostics interface {
	Agent
	OwnsEffectiveHookDiagnostics()
}

// FileWatcher is implemented by agents that use file-based detection.
// Agents like Aider that don't support hooks can use file watching
// to detect session activity.
type FileWatcher interface {
	Agent

	// GetWatchPaths returns paths to watch for session changes
	GetWatchPaths() ([]string, error)

	// OnFileChange handles a detected file change and returns session info
	OnFileChange(path string) (*SessionChange, error)
}

// ProtectedFilesProvider is implemented by agents that need to exclude
// repo-root-relative files owned by the agent integration itself from session
// tracking or destructive operations.
type ProtectedFilesProvider interface {
	Agent

	// ProtectedFiles returns repo-root-relative files that belong to the
	// agent's own config/state and should be excluded from tracking.
	ProtectedFiles() []string
}

// TranscriptAnalyzer provides format-specific transcript parsing.
// Agents that implement this get richer checkpoints (transcript-derived file lists,
// prompts, summaries). Agents that don't still participate in the checkpoint lifecycle
// via git-status-based file detection and raw transcript storage.
type TranscriptAnalyzer interface {
	Agent

	// GetTranscriptPosition returns the current position (length) of a transcript.
	// For JSONL formats (Claude Code), this is the line count.
	// For JSON formats (OpenCode), this is the message count.
	// Returns 0 if the file doesn't exist or is empty.
	GetTranscriptPosition(path string) (int, error)

	// ExtractModifiedFilesFromOffset extracts files modified since a given offset.
	// For JSONL formats (Claude Code), offset is the starting line number.
	// For JSON formats (OpenCode), offset is the starting message index.
	// Returns:
	//   - files: list of file paths modified by the agent (from Write/Edit tools)
	//   - currentPosition: the current position (line count or message count)
	//   - error: any error encountered during reading
	ExtractModifiedFilesFromOffset(ctx context.Context, path string, startOffset int) (files []string, currentPosition int, err error)
}

// PromptExtractor extracts user prompts from a transcript file.
// Used as a fallback when prompt data isn't captured via hooks (e.g., Factory AI
// Droid's exec mode doesn't fire UserPromptSubmit).
type PromptExtractor interface {
	Agent

	// ExtractPrompts returns user prompts from the transcript starting at the given offset.
	ExtractPrompts(sessionRef string, fromOffset int) ([]string, error)
}

// TranscriptPromptExtractor extracts user prompts from transcript CONTENT the
// caller already holds. Condensation reads the transcript once — from the live
// path, or from the copy stored at the last Stop when the live path cannot be
// read — and
// stores those bytes in the checkpoint; the prompts it records must come from
// the same bytes, not from a second read of the path that can see a different
// (missing, shorter, or later) file. Optional: agents that only implement
// PromptExtractor keep the path-based fallback.
type TranscriptPromptExtractor interface {
	Agent

	// ExtractPromptsFromTranscript returns user prompts from content starting
	// at the given offset, using the same offset metric as ExtractPrompts.
	ExtractPromptsFromTranscript(content []byte, fromOffset int) ([]string, error)
}

// TranscriptPreparer is called before ReadTranscript to handle agent-specific
// flush/sync requirements (e.g., Claude Code's async transcript writing).
// The framework calls PrepareTranscript before ReadTranscript if implemented.
type TranscriptPreparer interface {
	Agent

	// PrepareTranscript ensures the transcript is ready to read.
	// For Claude Code, this waits for the async transcript flush to complete.
	PrepareTranscript(ctx context.Context, sessionRef string) error
}

// LateTranscriptWriter marks agents whose transcript file is written only
// AFTER the Stop hook rather than streamed during the turn (e.g. Antigravity).
// Implementing this interface is the trait signal the strategy layer keys off
// instead of hardcoding agent types: mid-turn, such an agent's on-disk
// transcript can only contain previous turns' content, so an empty live
// transcript at condensation is a legitimate state (degrade, don't error) and
// transcript positions recorded at Stop may lag when the flush loses the race.
type LateTranscriptWriter interface {
	Agent

	// CountTranscriptPosition returns the checkpoint-offset position for raw
	// transcript content, using the same counting rule as the agent's readers
	// (GetTranscriptPosition, ExtractPrompts). The value is stored in
	// CheckpointTranscriptStart and later fed back to those readers as an
	// offset — writer and readers must agree on the metric or an interior
	// format quirk (e.g. a blank line) silently shifts extraction for the
	// next checkpoint.
	CountTranscriptPosition(content []byte) int

	// SliceTranscriptFromPosition returns content scoped to the lines after
	// startOffset, counted by the same rule CountTranscriptPosition uses.
	// Consumers that scope a transcript to one checkpoint range must go
	// through this rather than a generic line slicer: startOffset was
	// produced by the agent's metric, and re-deriving it under another rule
	// reintroduces exactly the drift CountTranscriptPosition exists to stop.
	// Returns nil when nothing follows startOffset.
	SliceTranscriptFromPosition(content []byte, startOffset int) []byte
}

// TranscriptFetcher is implemented by agents that can materialize a session
// transcript on demand (e.g. OpenCode via `opencode export`), including for
// sessions Entire never tracked — where no hook-cached transcript file exists
// (e.g. sessions spawned by an external host rather than a hooked terminal).
// TranscriptPreparer, by contrast, only refreshes an already-existing file.
type TranscriptFetcher interface {
	Agent

	// FetchTranscript writes the session's transcript to the agent's cache
	// location and returns its path. Errors may be shown to users after other
	// transcript sources fail, so they must be concise and safe to display.
	FetchTranscript(ctx context.Context, sessionID string) (string, error)
}

// SessionImporter is implemented by external agents that can hand over past
// sessions for `entire import`. Built-in agents have an agentimport.Importer.
type SessionImporter interface {
	Agent

	// ImportSessions writes past sessions of the current repository to files.
	ImportSessions(ctx context.Context, req ImportSessionsRequest) (*ImportSessionsResponse, error)
}

// ImportSessionsRequest asks for past sessions. SessionIDs names them; when it is
// empty, all sessions used since Since are meant that belong to the repository.
type ImportSessionsRequest struct {
	Since      time.Time `json:"since"`
	SessionIDs []string  `json:"session_ids,omitempty"`
	// OutputDir is an existing directory for the transcripts.
	OutputDir string `json:"output_dir"`
	// Cloud asks for sessions in the agent's cloud instead of on this machine. Only
	// for agents that ImportsCloudSessions.
	Cloud bool `json:"cloud,omitempty"`
	// Env is what the agent needs from the environment for this and is given for
	// nothing else.
	Env []string `json:"-"`
}

// ImportSessionsResponse lists the sessions written, and those left out.
type ImportSessionsResponse struct {
	Sessions []ImportedSession `json:"sessions"`
	LeftOut  []LeftOutSession  `json:"left_out"`
	// Available lists cloud sessions that can be imported by name.
	Available []AvailableSession `json:"available"`
	// Repository is the one that the agent's cloud was asked for.
	Repository string `json:"repository"`
	// People is how many different people wrote in the cloud sessions, at least.
	People int `json:"people"`
}

// AvailableSession is a session in an agent's cloud.
type AvailableSession struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updated_at"`
}

// ImportedSession is one session written to SessionFile. TurnsLeftOut counts the
// turns that are not in it because they may belong to another repository.
type ImportedSession struct {
	SessionID    string         `json:"session_id"`
	SessionFile  string         `json:"session_file"`
	Turns        []ImportedTurn `json:"turns"`
	TurnsLeftOut int            `json:"turns_left_out"`
}

// ImportedTurn is one turn, in lines of the session file: LineStart is its first,
// counted from 0, and LineEnd the one after its last.
type ImportedTurn struct {
	ID         string      `json:"id"`
	LineStart  int         `json:"line_start"`
	LineEnd    int         `json:"line_end"`
	Prompt     string      `json:"prompt"`
	Model      string      `json:"model"`
	CreatedAt  time.Time   `json:"created_at"`
	TokenUsage *TokenUsage `json:"token_usage"`
}

// LeftOutSession is a session that is not imported. Reason follows the words "the
// session".
type LeftOutSession struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

// SubagentTranscriptFetcher is implemented by agents whose subagents are
// sessions the agent can still export after the fact, keyed by the task
// record's AgentID (OpenCode: the child session ID). Condensation calls it for
// a completed task record whose transcript was never declared or can no
// longer be read (a subagent-stop whose export failed), so a transcript that
// still exists in the agent's store is not recorded as unavailable. Callers go
// through FetchSubagentTranscript, which honours WithSubagentFetchBudget. Agents whose AgentID is not a fetchable session
// (Claude Code's agent IDs) must not implement it.
type SubagentTranscriptFetcher interface {
	Agent

	// FetchSubagentTranscript writes the transcript of the task call
	// toolUseID, run by subagent agentID between startedAt and completedAt
	// (either zero when unknown or still running), to the agent's cache
	// location and returns its path. The window matters when one subagent
	// backs several calls: a re-export after a later call must not carry it.
	FetchSubagentTranscript(ctx context.Context, agentID, toolUseID string, startedAt, completedAt time.Time) (string, error)
}

// LiveSubagentFileReporter is implemented by agents that can report what a
// still-running subagent call has modified so far (OpenCode: by exporting the
// child session). The co-authorship check in post-commit uses it for a live
// task record, which has no transcript on disk until its stop hook runs. It
// must not write anything a task record declares or a later capture reads: a
// report that lands after the call's stop must not replace its transcript.
type LiveSubagentFileReporter interface {
	Agent

	// LiveSubagentModifiedFiles returns the files the task call toolUseID,
	// run by subagent agentID since startedAt (zero when unknown), has
	// modified so far.
	LiveSubagentModifiedFiles(ctx context.Context, agentID, toolUseID string, startedAt time.Time) ([]string, error)
}

// ChildSessionSubagents is implemented by agents whose subagents run as
// sessions of their own (OpenCode child sessions): a child's token usage is
// recorded only in its own session, never in the parent's transcript or its
// subagent snapshot. The completion that claims a child's task record, whether
// a real stop or the SessionEnd sweep, credits that usage to the parent
// session's total, once per call. Do not implement it when the parent's
// transcript already counts its children, or each child would count twice.
type ChildSessionSubagents interface {
	Agent

	// SubagentUsageOutsideParent marks the capability; it does nothing.
	SubagentUsageOutsideParent()
}

// SidecarImageProvider is implemented by agents that keep images OUTSIDE the
// transcript Entire condenses — e.g. Cursor stores pasted images in a per-session
// SQLite blob store, not the JSONL transcript. The strategy layer calls this
// during condensation/finalize to capture those images as checkpoint assets so
// they're preserved with the session. Best-effort: returns nil (no error) when
// the sidecar store is unavailable or unreadable.
type SidecarImageProvider interface {
	Agent

	// SidecarImages returns images stored outside the transcript for the session
	// identified by sessionRef (the transcript path).
	SidecarImages(ctx context.Context, sessionRef string) ([]CompactedTranscriptAsset, error)
}

// TranscriptFormatChecker is implemented by agents whose hooks can name a
// session file that is not in the agent's own format: a tool hosting Pi can
// report its SQLite database. Such bytes must not reach a checkpoint: no reader
// can use them, and redaction, which works line by line, can miss a secret in
// them. ParseHookEvent refuses the file (Event.TranscriptRefused); condensation
// checks again for sessions whose state or stored copy predates that.
type TranscriptFormatChecker interface {
	Agent

	// CheckTranscriptFormat returns why data is not a transcript of this
	// agent, or nil. data may be only the first TranscriptHeadSize bytes, and
	// empty data is accepted. The error is logged, so it must not quote data.
	CheckTranscriptFormat(data []byte) error
}

// TranscriptSanitizer is implemented by agents whose native transcript format
// carries state that Entire must not keep in its own copy — e.g. Codex rollouts
// embed encrypted reasoning payloads and compaction blobs that are bound to the
// originating session and cannot be replayed out of a checkpoint, and Claude
// Code, Codex and Pi record the text they attach to their model requests
// (system prompt, instruction files, memory notes), which comes from outside
// the conversation.
//
// A sanitizer must not add or remove lines: checkpoint offsets count lines in
// the agent's transcript and are applied to the stored copy.
//
// Entire always leaves the agent's own transcript untouched; this transform applies
// only to the copy Entire stores. Sanitizing before redaction is what keeps
// non-replayable payloads out of storage AND keeps the redaction layers from
// scanning megabytes of ciphertext they would only discard afterwards (base64 is
// the pathological input for the entropy layer).
//
// Implementations must be pure byte transforms: idempotent (sanitizing an
// already-sanitized transcript is a no-op), safe to call from hooks, and never
// dependent on the agent process being alive.
type TranscriptSanitizer interface {
	Agent

	// SanitizeTranscriptForStorage returns the transcript with non-portable state
	// removed. It must return the input unchanged rather than nil when it cannot
	// parse the transcript, so a sanitizer failure never loses the session.
	SanitizeTranscriptForStorage(data []byte) []byte
}

// TokenCalculator provides token usage calculation for a session.
// The framework calls this during step save and checkpoint if implemented.
type TokenCalculator interface {
	Agent

	// CalculateTokenUsage computes token usage from the transcript starting at the given offset.
	CalculateTokenUsage(transcriptData []byte, fromOffset int) (*TokenUsage, error)
}

// OutOfBandTokenSource provides token usage from a source other than the
// transcript, for agents that never write token data into their transcript or
// hook payloads. Antigravity's only surface is its title/statusline pipe,
// captured to disk by `entire hooks antigravity title-tee` (see
// agent/antigravity/statusline.go); Factory AI Droid keeps a running total in
// the .settings.json beside each transcript (see agent/factoryaidroid/tokens.go).
//
// Flow: the lifecycle calls SnapshotTokenBaseline at TurnStart and stores the
// opaque baseline in PrePromptState; at TurnEnd (when transcript-based
// calculation yields nothing) it calls CalculateTokenUsageSince to get the
// checkpoint-scoped delta — the same cumulative-totals-minus-baseline pattern
// Codex uses, sourced out-of-band.
type OutOfBandTokenSource interface {
	Agent

	// SnapshotTokenBaseline returns an opaque, agent-defined marker of the
	// current cumulative token position for the session. sessionRef is the
	// hook's transcript path and may be empty. A nil baseline with nil error
	// means "no usage observed yet" (delta will count from zero), unless the
	// agent defines a nil baseline as "position unknown".
	SnapshotTokenBaseline(ctx context.Context, sessionID, sessionRef string) (json.RawMessage, error)

	// CalculateTokenUsageSince computes usage between the baseline and now.
	// A nil result with nil error means no data is available (degrade to no
	// token counts, never to an error).
	CalculateTokenUsageSince(ctx context.Context, sessionID, sessionRef string, baseline json.RawMessage) (*TokenUsage, error)
}

// SubagentReference is the authoritative record of one spawned agent supplied
// by the session ledger. Transcript paths are hints only: implementations must
// verify that a path's native metadata identifies this exact AgentID.
type SubagentReference struct {
	// ObservedTurnIDs are child turn identities recorded by native hooks.
	ObservedTurnIDs        []string
	AgentID                string
	DeclaredTranscriptPath string
	ResolvedTranscriptPath string
}

// SubagentAnalysis is the exact evidence available for one supplied subagent.
// TokenUsage is nil when its cumulative native usage cannot be read exactly.
type SubagentAnalysis struct {
	AgentID         string
	ResolvedPath    string
	ModifiedFiles   []string
	TokenUsage      *TokenUsage
	TerminalTurnIDs []string
}

// InventoryExtraction contains parent evidence plus analysis of the supplied
// authoritative child inventory. TokenUsage records parent usage and, when
// complete, its exact cumulative child aggregate in SubagentTokens.
type InventoryExtraction struct {
	TokenUsage *TokenUsage
	Children   []SubagentAnalysis
}

// InventoryAwareExtractor analyzes only an already-authoritative inventory of
// children. It is intentionally built-in only: external agents have no
// equivalent protocol capability yet.
type InventoryAwareExtractor interface {
	Agent

	ExtractWithSubagentInventory(ctx context.Context, parent []byte, fromOffset int, refs []SubagentReference) (InventoryExtraction, error)
}

// HomeScopedInventoryExtractor is implemented by InventoryAwareExtractors that
// can look up child transcripts in the session stores beneath a given agent
// home instead of the active home.
type HomeScopedInventoryExtractor interface {
	InventoryAwareExtractor

	// ExtractWithSubagentInventoryUnderHome is like
	// ExtractWithSubagentInventory but looks up child transcripts in the
	// stores beneath home. home must have passed ResolveTrustedHome; the
	// method does not check it.
	ExtractWithSubagentInventoryUnderHome(ctx context.Context, parent []byte, fromOffset int, refs []SubagentReference, home string) (InventoryExtraction, error)
}

// ModelExtractor extracts the LLM model identifier from a transcript for agents
// that do not report the model through lifecycle hooks. Pi, for example, records
// the model on every assistant message (message.model) but its hook events carry
// no model field, so the transcript is the only source. The framework calls this
// during condensation to backfill session state when the model is otherwise
// unknown.
type ModelExtractor interface {
	Agent

	// ExtractModel returns the model identifier from the transcript (e.g.
	// "gpt-5.5"), or "" if none can be determined.
	ExtractModel(transcriptData []byte) (string, error)
}

// TextGenerator is an optional interface for agents whose CLI supports
// non-interactive text generation (e.g., claude --print).
// Used for AI-powered metadata generation (trail titles, summaries).
type TextGenerator interface {
	Agent

	// GenerateText sends a prompt to the agent's CLI and returns the raw text response.
	// model is a hint (e.g., "haiku", "sonnet"). Implementations may ignore if not applicable.
	GenerateText(ctx context.Context, prompt string, model string) (string, error)
}

// ProgressPhase identifies a coarse stage in streaming text generation.
type ProgressPhase string

const (
	// PhaseConnecting is emitted once when the CLI signals it is making the upstream request.
	PhaseConnecting ProgressPhase = "connecting"
	// PhaseFirstToken is emitted once when the upstream responds with the first event,
	// carrying TTFT and input/cache token counts.
	PhaseFirstToken ProgressPhase = "first-token"
	// PhaseGenerating is emitted repeatedly as text or thinking deltas arrive.
	// OutputTokens carries a running estimate based on delta sizes.
	PhaseGenerating ProgressPhase = "generating"
	// PhaseDone is emitted once when the final result event is received without error.
	PhaseDone ProgressPhase = "done"
)

// GenerationProgress reports a snapshot of streaming text generation progress.
// Fields not relevant to the current Phase may be zero-valued.
type GenerationProgress struct {
	Phase             ProgressPhase
	OutputTokens      int // running estimate during PhaseGenerating; final at PhaseDone
	InputTokens       int // populated at PhaseFirstToken
	CachedInputTokens int // populated at PhaseFirstToken
	TTFTms            int // time-to-first-token, populated at PhaseFirstToken
	DurationMs        int // populated at PhaseDone (final result event)
}

// ProgressFn receives streaming progress updates. It must not block — invoke it
// from the same goroutine that reads the stream and keep handlers fast.
type ProgressFn func(GenerationProgress)

// StreamingTextGenerator is an optional interface for text generators whose
// underlying CLI exposes a streaming output mode. Callers can use AsStreamingTextGenerator
// to detect support and fall back to plain GenerateText when unavailable.
type StreamingTextGenerator interface {
	Agent

	// GenerateTextStreaming invokes the agent's streaming text generation and
	// calls progress for each phase update. progress may be nil to suppress
	// reporting. The returned string is the final response text.
	GenerateTextStreaming(ctx context.Context, prompt, model string, progress ProgressFn) (string, error)
}

// CompactedTranscript contains the result of transcript compaction into Entire
// Transcript Format. Assets are accepted in the protocol shape for forward
// compatibility but may not yet be persisted by all call sites.
type CompactedTranscript struct {
	Transcript []byte
	Assets     []CompactedTranscriptAsset
}

// CompactedTranscriptAsset is binary data extracted during transcript compaction.
type CompactedTranscriptAsset struct {
	Name      string
	MediaType string
	Data      []byte
}

// TranscriptCompactor is implemented by agents that can produce Entire
// Transcript Format directly from their native transcript representation.
type TranscriptCompactor interface {
	Agent

	// CompactTranscript converts the transcript referenced by sessionRef into
	// Entire Transcript Format and returns the compact transcript bytes.
	CompactTranscript(ctx context.Context, sessionRef string) (*CompactedTranscript, error)
}

// HookResponseWriter is implemented by agents that support structured hook responses.
// Agents that implement this can output messages (e.g., banners) to the user via
// the agent's response protocol. For example, Claude Code outputs JSON with a
// systemMessage field to stdout. Agents that don't implement this will silently
// skip hook response output.
type HookResponseWriter interface {
	Agent

	// WriteHookResponse outputs a message to the user via the agent's hook response protocol.
	WriteHookResponse(message string) error
}

// SessionEndBudgeter is implemented by agents whose host enforces a hard
// wall-clock budget on the session-end hook, because it runs inside the agent's
// own shutdown sequence rather than between turns.
//
// Codex is the motivating case: it defaults SessionEnd handlers to a 1s timeout
// and clamps any configured value to 3s (SESSION_END_MAX_TIMEOUT_SEC in
// codex-rs/hooks/src/events/session_end.rs), keeping teardown inside
// app-server's five-second shutdown bound. On expiry it terminates the hook's
// entire process tree.
//
// Declaring a budget makes Entire stop itself just short of that ceiling rather
// than being killed mid-write: the session is marked ENDED first (a single
// atomic state-file rename), and only the eager condense — which is fail-open
// — runs against the remaining budget. PostCommit handles sessions with pending
// files; doctor retries no-file ENDED sessions. Agents whose session-end hook
// has a normal timeout should not implement this.
type SessionEndBudgeter interface {
	Agent

	// SessionEndBudget returns the wall-clock budget for the whole session-end
	// hook invocation, measured from process start. A non-positive value means
	// no budget applies.
	SessionEndBudget() time.Duration
}

// TurnEndHookTimeouter is implemented by agents whose host bounds the hook that
// ends a turn. Entire derives a finalize budget from the timeout with
// TurnEndBudgetWithin and bounds the network-bound part of turn-end checkpoint
// finalization by it, so a slow remote makes Entire give up on the remaining
// checkpoints instead of the host killing the hook before the session state is
// saved. Agents that do not implement it get a conservative default.
type TurnEndHookTimeouter interface {
	Agent

	// TurnEndHookTimeout returns how long the host lets the turn-end hook run
	// before killing it: the host's own limit, not a budget. A non-positive
	// value is treated as unknown, and the default applies.
	TurnEndHookTimeout() time.Duration
}

// TurnEndBudgetWithin returns the turn-end budget for a host hook timeout. It
// keeps a fifth of the timeout, between 2s and 10s, for what the hook does
// after finalization (saving session state) and for the shell wrapper and
// binary load that run before Entire's clock starts.
func TurnEndBudgetWithin(hookTimeout time.Duration) time.Duration {
	headroom := min(max(hookTimeout/5, 2*time.Second), 10*time.Second)
	return max(hookTimeout-headroom, 0)
}

// RestoredSessionPathResolver is implemented by agents that need a
// transcript-specific path when Entire reconstructs a session from checkpoint
// metadata. This is used for restored sessions only; live sessions still use
// the agent's native hook/session references.
type RestoredSessionPathResolver interface {
	Agent

	// ResolveRestoredSessionFile returns where Entire should write a restored
	// transcript so the agent can discover it later.
	ResolveRestoredSessionFile(sessionDir, agentSessionID string, transcript []byte) (string, error)
}

// TestOnly is implemented by agents that exist solely for testing (e.g., the Vogon canary agent).
// These agents are excluded from the user-facing agent selection in `entire enable`.
type TestOnly interface {
	Agent
	IsTestOnly() bool
}

// DiscoveredSkill describes one review-adjacent skill found on disk by a
// SkillDiscoverer. Name is the agent-native invocation form (e.g. a
// slash-prefixed command); Description is scraped from on-disk metadata
// if available; SourcePath is kept for debug logging and is not shown to
// the user.
type DiscoveredSkill struct {
	Name        string
	Description string
	SourcePath  string
}

// SkillDiscoverer is implemented by agents that can enumerate review-adjacent
// skills installed locally on disk (e.g. plugin skills under
// ~/.claude/plugins/...). This powers the "Installed plugin skills" section
// of the `entire review` picker and the runtime verification that configured
// skills still exist before spawn.
//
// Contract:
//   - Safe to call on fresh installs where no plugin dir exists yet —
//     return (nil, nil), not an error.
//   - Malformed individual skill metadata must be skipped with a Debug log,
//     not propagated as an error.
//   - A (nil, non-nil) error means "discovery could not run at all" (e.g.
//     home dir inaccessible). Callers may treat all errors as "found nothing"
//     and log at Debug — discovery must never block the picker.
type SkillDiscoverer interface {
	Agent
	DiscoverReviewSkills(ctx context.Context) ([]DiscoveredSkill, error)
}

// SessionBaseDirProvider is implemented by agents that store transcripts in a
// home-directory-based structure with per-project subdirectories. This enables
// cross-project transcript search (e.g., when a session was started from a
// different working directory). Agents with ephemeral/temp-based storage or
// flat session layouts should NOT implement this interface.
type SessionBaseDirProvider interface {
	Agent

	// GetSessionBaseDir returns the base directory containing per-project
	// session subdirectories (e.g., ~/.claude/projects, ~/.cursor/projects).
	GetSessionBaseDir() (string, error)
}

// SubagentSessionLink identifies the parent task invocation that spawned a
// subagent session. It is resolved from the subagent's own transcript, so it
// stays valid regardless of when the parent's tool hooks fire.
type SubagentSessionLink struct {
	// ParentSessionID is the session that invoked the task tool.
	ParentSessionID string

	// ToolUseID is the parent's tool-use ID for this invocation. It keys the
	// task checkpoint's metadata directory, so it must be stable across hooks.
	ToolUseID string

	// ParentTranscriptPath locates the parent session's transcript, which the
	// task checkpoint stores alongside the subagent's own. Empty when the agent
	// cannot resolve it; the checkpoint is then written without it.
	ParentTranscriptPath string

	// SubagentType is the kind of subagent (e.g. "worker"); may be empty.
	SubagentType string

	// TaskDescription is a short human-readable task label; may be empty.
	TaskDescription string
}

// SubagentSessionResolver is implemented by agents that run subagents as
// full sessions of their own — with their own SessionStart/UserPromptSubmit/Stop
// hooks — rather than as a blocking tool call inside the parent's turn.
//
// For such agents the parent's post-tool hook cannot delimit the subagent's
// work: it fires when the task is *dispatched*, not when it completes, so the
// worktree is still untouched at that point. Turn-end consults this instead, to
// recognize a subagent session and attribute its work to the parent as a task
// checkpoint rather than minting an unrelated top-level session checkpoint.
//
// Agents whose subagents block the parent turn (Claude Code's Task tool) must
// NOT implement this — their SubagentEnd path already bounds the work correctly.
type SubagentSessionResolver interface {
	Agent

	// ResolveSubagentSession reports whether the session behind sessionRef was
	// spawned by a parent task invocation, and if so identifies the parent.
	// Returns false for ordinary top-level sessions and whenever the link
	// cannot be read — callers treat a failure as "not a subagent session".
	ResolveSubagentSession(sessionRef string) (SubagentSessionLink, bool)
}

// SubagentAwareExtractor provides methods for extracting files and tokens including subagents.
// Agents that support spawning subagents (like Claude Code's Task tool) should implement this
// to ensure subagent contributions are included in checkpoints.
type SubagentAwareExtractor interface {
	Agent

	// ExtractAllModifiedFiles extracts files modified by both the main agent and any spawned subagents.
	// The subagentsDir parameter specifies where subagent transcripts are stored.
	// Returns a deduplicated list of all modified file paths.
	ExtractAllModifiedFiles(transcriptData []byte, fromOffset int, subagentsDir string) ([]string, error)

	// CalculateTotalTokenUsage computes token usage including all spawned subagents.
	// The subagentsDir parameter specifies where subagent transcripts are stored
	// (an empty subagentsDir skips subagent accounting and leaves SubagentTokens nil).
	//
	// CONTRACT — the returned SubagentTokens is a CUMULATIVE-SINCE-SESSION-START
	// snapshot, NOT a delta scoped to fromOffset like the main-agent fields
	// (InputTokens/OutputTokens/...). Implementations MUST discover spawned agent
	// IDs from the FULL transcript prefix [0,end) — so a subagent spawned before
	// fromOffset is still found (#329) — and re-read each subagent transcript from
	// line 0 on every call. Consequently a subagent's full total repeats on every
	// call after it is first discovered.
	//
	// Callers that accumulate across checkpoints/turns therefore MUST NOT sum
	// SubagentTokens across calls: replace the running total with the latest
	// snapshot, and rescope any window delta by subtracting a previously captured
	// baseline (see accumulateTokenUsage / resetCheckpointWindow and
	// session.State.SubagentTokensBaseline in cmd/entire/cli/strategy, and
	// rescopeSubagentTokensToDeltas in cmd/entire/cli/agentimport for the import
	// path). An implementation that instead returned per-window deltas would
	// silently break that accounting with no compile-time or test signal.
	CalculateTotalTokenUsage(transcriptData []byte, fromOffset int, subagentsDir string) (*TokenUsage, error)
}
