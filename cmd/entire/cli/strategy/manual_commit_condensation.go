package strategy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/agent/opencode"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/summarize"
	"github.com/entireio/cli/cmd/entire/cli/transcript/geminilegacy"
	"github.com/entireio/cli/cmd/entire/cli/transcript/imageextract"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/perf"
	"github.com/entireio/cli/redact"
	transcriptlib "github.com/entireio/cli/transcript"

	"github.com/go-git/go-git/v6"
)

var (
	discoverExternalSummaryProviders = external.DiscoverAndRegister
	isSummaryProviderCLIAvailable    = agent.IsSummaryCLIAvailable
)

// listCheckpoints returns all checkpoints from committed checkpoint storage.
func (s *ManualCommitStrategy) listCheckpoints(ctx context.Context) ([]CheckpointInfo, error) {
	repo, err := OpenRepository(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to open git repository: %w", err)
	}
	defer repo.Close()

	WarnIfMetadataDisconnected(ctx)
	store, err := s.getPersistentStore(ctx, repo)
	if err != nil {
		return nil, err
	}

	committed, err := store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list committed checkpoints: %w", err)
	}

	return checkpointInfosFromCommitted(committed), nil
}

// condenseOpts provides pre-resolved git objects to avoid redundant reads.
type condenseOpts struct {
	repoDir string // Worktree root of the committing worktree (home-worktree check)

	// writtenByCommit is the commit whose post-commit runs this condensation,
	// recorded in the checkpoint as WriteOptions.WrittenByCommits. Only
	// PostCommit sets it: every other condensation (doctor, session end,
	// snapshots) is made by no commit.
	writtenByCommit string

	// recordedBranch overrides HEAD for ID-based salvage, including an empty
	// branch recorded at detached HEAD. Commit-driven condensation keeps HEAD.
	recordedBranch *string

	// reconcileInterrupted allows this condensation to return a *different*
	// checkpoint ID than the caller passed, when it recognises the transcript
	// range in a checkpoint left behind by an interrupted write from a CLI that
	// predates reservations. Only a caller that chooses the ID itself may set it.
	//
	// PostCommit must NOT: its ID comes from the commit's Entire-Checkpoint
	// trailer, which is already written and cannot be revised. Redirecting the
	// write there leaves the commit naming a checkpoint that was never stored.
	reconcileInterrupted bool

	// searchProbeAllowed gates the telemetry-only search-usage transcript scan
	// (detectSearchUsage). nil or false means don't scan: the probe then stays
	// its zero value, which the payload layer refuses to present as a
	// measurement (searchProbe.measured). Only PostCommit — the sole path that
	// emits the commit-condensed signal — passes a gate; the doctor and
	// session-end condensation paths never scan because nothing would read the
	// result. The gate is memoized per commit by commitCondensedEmitter, so the
	// settings load behind it runs at most once per PostCommit.
	searchProbeAllowed func() bool

	// failOnRedactionError makes a runtime redaction failure abort the write
	// instead of dropping the transcript and continuing. The hook paths drop
	// and continue because a commit must never be blocked on it; an explicit
	// snapshot exists for its transcript, so one written without it — or
	// reported as "nothing to checkpoint" — would be a silent wrong answer.
	failOnRedactionError bool

	// storedRoot is the .entire root holding the session's stored transcript
	// and prompt copy (storedSessionRoot), when the caller already resolved it
	// so it can also release the copy afterwards. nil means CondenseSession
	// resolves it itself, once.
	storedRoot *os.Root

	// agentCommitFiles is set by PostCommit only, when the session's own agent
	// made the commit mid-turn (isAgentOwnCommit). The checkpoint's
	// files_touched then credits these committed files (every one, or for an
	// amend those the amend changed), not just the recorded ones.
	agentCommitFiles map[string]struct{}
}

// redactSessionJSONLBytes runs the regex-only redaction pipeline (the
// eight always-on/opt-in layers) over a session transcript at
// post-commit condensation. OPF is intentionally NOT included here —
// it runs exclusively in the pre-push rewrite path
// (strategy/manual_commit_opf_rewrite.go), which re-redacts the
// regex-only blobs and produces OPF-applied (9-layer) commits before
// the push.
//
// Exposed as a var so tests can inject deterministic success/error
// returns. The signature still takes a context so the var can be
// re-wired to JSONLBytesWithPrivacyFilter from tests that need OPF.
var redactSessionJSONLBytes = func(_ context.Context, b []byte) (redact.RedactedBytes, error) {
	return redact.JSONLBytes(b)
}

// extractSessionImages lifts inline base64 images out of a transcript into
// externalized assets via the per-agent image codec, returning the rewritten
// (placeholder-bearing) transcript. Agents with no codec, or transcripts with no
// externalizable images, pass through unchanged. Injectable for tests.
var extractSessionImages = func(agentType types.AgentType, transcript []byte) ([]byte, []cpkg.TranscriptAsset, error) {
	codec := imageextract.CodecFor(agentType)
	if codec == nil {
		return transcript, nil, nil
	}
	rewritten, assets, err := codec.ExtractImages(transcript)
	if err != nil {
		return transcript, nil, fmt.Errorf("extract images: %w", err)
	}
	if len(assets) == 0 {
		return transcript, nil, nil
	}
	out := make([]cpkg.TranscriptAsset, len(assets))
	for i, a := range assets {
		out[i] = cpkg.TranscriptAsset{Name: a.Name, MediaType: a.MediaType, Data: a.Data}
	}
	return rewritten, out, nil
}

// externalizeSessionImages runs the opt-in image-externalization step over a
// session transcript before redaction. When enabled it returns the rewritten
// (placeholder-bearing) transcript plus the extracted assets; when disabled,
// unsupported for the agent, or on error it returns the transcript unchanged with
// nil assets (the checkpoint then stores the inline transcript).
//
// It deliberately does NOT mutate the caller's transcript: the pre-externalization
// bytes are what CondenseResult.TranscriptSizeBaseline is measured on, and that
// baseline must stay in the stored turn-end transcript's coordinate (sanitized but
// NOT image-externalized, matching what the Stop path writes to
// .entire/metadata/<session>/full.jsonl; see storedTranscriptSize) — feeding it the shrunken
// externalized size would report spurious growth on every subsequent commit.
func externalizeSessionImages(ctx, logCtx context.Context, state *SessionState, transcript []byte) ([]byte, []cpkg.TranscriptAsset) {
	if !settings.IsImageExternalizationEnabled(ctx) {
		return transcript, nil
	}
	rewritten, assets, err := extractSessionImages(state.AgentType, transcript)
	if err != nil {
		logging.Warn(logCtx, "image externalization failed; leaving transcript inline",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()))
		return transcript, nil
	}
	return rewritten, assets
}

// prepareTranscriptForStorage runs the first two steps of the stored-copy pipeline
// in order — sanitize (drop non-portable agent state), then externalize inline
// images. Redaction is the caller's next step, so the whole pipeline reads
// sanitize -> externalize -> redact. See prepareTaskTranscriptForStorage for
// the twin that runs the same pipeline over a subagent's own transcript.
//
// Each step has to precede the next:
//
//   - Sanitize first, so we neither externalize images out of items we are about to
//     discard — which would store an asset whose referencing transcript line is gone
//     moments later — nor redact megabytes of ciphertext only to throw it away.
//     Base64 is the pathological input for the entropy layer, so on a large Codex
//     rollout that scan alone costs tens of seconds.
//   - Externalize before redaction, because base64 is high-entropy and redaction
//     would otherwise flag and destroy it.
//
// It returns the sanitized size rather than the sanitized bytes: that size is the
// coordinate the CheckpointTranscriptSize growth baseline must use (see
// CondenseResult.TranscriptSizeBaseline), and returning the slice would keep a
// second multi-MB buffer reachable for the rest of the condensation just to read
// its length.
func prepareTranscriptForStorage(
	ctx, logCtx context.Context,
	ag agent.Agent,
	state *SessionState,
	raw []byte,
) (externalized []byte, assets []cpkg.TranscriptAsset, sanitizedSize int64) {
	sanitized := agent.SanitizeTranscriptForStorage(ag, raw)
	externalized, assets = externalizeSessionImages(ctx, logCtx, state, cpkg.DropImagesIfEnabled(ctx, sanitized))
	return externalized, assets, int64(len(sanitized))
}

// prepareTaskTranscriptForStorage runs the sanitize -> externalize -> redact
// chain for a single subagent transcript, mirroring prepareTranscriptForStorage's
// first two steps and then completing with the same redaction the session
// transcript gets (see redactSessionTranscript). It is a SEPARATE entry point
// rather than a wrapper around prepareTranscriptForStorage for one reason:
// that function returns the session transcript's sanitized SIZE, which seeds
// CondenseResult.TranscriptSizeBaseline — the session's own growth-dedup
// baseline (SessionState.CheckpointTranscriptSize). A task transcript must
// NEVER contribute to that coordinate (it is not the session transcript), so
// this helper only returns the pipeline's terminal artifacts: redacted bytes
// and any externalized image assets. Callers append the assets to the
// checkpoint's own Assets list (TaskPayload has no Assets field of its own).
//
// It also carries checkpoint.prepareSubagentTranscript's size guard, for the
// same reason: agent-<agent-id>.jsonl is neither chunked nor capped, and
// redaction runs at roughly 220ms/MB. The cap is measured against the SANITIZED
// bytes, not the raw ones — sanitizing strips the bulk (Codex encrypted_content
// runs to ~20% of a rollout's bytes), so measuring raw would drop a transcript
// oversized only by payloads about to be discarded.
func prepareTaskTranscriptForStorage(
	ctx, logCtx context.Context,
	ag agent.Agent,
	state *SessionState,
	path string,
	raw []byte,
	externalizeImages bool,
) (redacted redact.RedactedBytes, assets []cpkg.TranscriptAsset, tooLarge bool, err error) {
	sanitized := cpkg.DropImagesIfEnabled(ctx, agent.SanitizeTranscriptForStorage(ag, raw))
	if len(sanitized) > agent.MaxChunkSize {
		logging.Warn(logCtx, "subagent transcript exceeds the blob size cap; storing task without it",
			slog.String("session_id", state.SessionID),
			slog.String("path", path),
			slog.Int("raw_bytes", len(raw)),
			slog.Int("sanitized_bytes", len(sanitized)),
			slog.Int("cap", agent.MaxChunkSize))
		return redact.RedactedBytes{}, nil, true, nil
	}
	externalized := sanitized
	if externalizeImages {
		externalized, assets = externalizeSessionImages(ctx, logCtx, state, sanitized)
	}
	// nil repo declines prefix reuse: a subagent transcript is written once per
	// task, not appended across checkpoints, so there is nothing to reuse.
	redacted, _, err = redactSessionTranscript(logCtx, nil, "", externalized)
	if err != nil {
		return redact.RedactedBytes{}, nil, false, err
	}
	return redacted, assets, false, nil
}

// resolveTaskTranscriptPath falls back to the agent-layout convention when a
// task record has no declared transcript path (e.g. an agent that reports the
// path only on some events, or a legacy record captured before an agent
// started reporting one at all). The layout lives in
// paths.ResolveSubagentTranscriptPath, shared with cli.ResolveAgentTranscriptPath
// (which this package cannot call: the cli package imports strategy).
func resolveTaskTranscriptPath(state *SessionState, agentID string) string {
	if agentID == "" || state.TranscriptPath == "" {
		return ""
	}
	return paths.ResolveSubagentTranscriptPath(filepath.Dir(state.TranscriptPath), state.SessionID, agentID)
}

// resolveInventoryTaskTranscripts resolves, by agent ID, the transcripts of
// task records whose declared path is missing or cannot be read, using the
// agent's verified child inventory reader. Codex records its child's rollout
// path on a task record only when the parent's turn-end inventory refresh sees
// a terminal turn, so a commit the parent makes mid-turn — after the child
// finished but before the parent's Stop — condenses a record with no path; and
// Codex can archive or relocate a rollout after its path was recorded. The
// Claude-layout fallback finds neither. A record whose declared path opens is
// not offered, so the common case reads no rollout here. The extractor accepts
// a rollout only after matching its session_meta.id to the agent ID, so this
// never attributes a coincidental file. Only inventory entries are offered: the inventory, not
// the task record, is the authoritative child ledger.
func resolveInventoryTaskTranscripts(ctx context.Context, ag agent.Agent, state *SessionState) map[string]string {
	needed := make(map[string]struct{})
	for _, record := range state.TaskRecords {
		if record.TranscriptUnavailable || record.AgentID == "" {
			continue
		}
		if record.DeclaredTranscriptPath == "" || agent.CheckTranscriptReadable(record.DeclaredTranscriptPath) != nil {
			needed[record.AgentID] = struct{}{}
		}
	}
	var refs []agent.SubagentReference
	for _, entry := range state.SubagentInventory {
		if _, ok := needed[entry.AgentID]; !ok {
			continue
		}
		refs = append(refs, agent.SubagentReference{
			ObservedTurnIDs:        entry.ObservedTurnIDs,
			AgentID:                entry.AgentID,
			DeclaredTranscriptPath: entry.DeclaredTranscriptPath,
			ResolvedTranscriptPath: entry.ResolvedTranscriptPath,
		})
	}
	if len(refs) == 0 {
		return nil
	}
	extraction, ok := agent.ExtractWithSubagentInventory(ctx, ag, nil, 0, refs, state.AgentHome)
	if !ok {
		return nil
	}
	resolved := make(map[string]string, len(extraction.Children))
	for _, child := range extraction.Children {
		if child.ResolvedPath != "" {
			resolved[child.AgentID] = child.ResolvedPath
		}
	}
	return resolved
}

// taskTranscriptReasonUnresolvable, taskTranscriptReasonUnreadable,
// taskTranscriptReasonEmpty, taskTranscriptReasonRedactionFailed, and
// taskTranscriptReasonTooLarge are the stable
// TaskPayload.TranscriptUnavailableReason categories. They deliberately
// carry no path or underlying-error detail: task.json is pushed to
// entire/checkpoints/v1, so a local filesystem path (which os.ReadFile's error
// text embeds) must never end up in it. The detailed error goes only to
// logging.Warn at the call site.
const (
	taskTranscriptReasonUnresolvable    = "transcript path unresolvable"
	taskTranscriptReasonUnreadable      = "transcript unreadable"
	taskTranscriptReasonEmpty           = "transcript empty"
	taskTranscriptReasonRedactionFailed = "transcript redaction failed"
	taskTranscriptReasonTooLarge        = "transcript too large"
)

// materializeTaskRecords resolves and redacts each of state.TaskRecords'
// subagent transcripts for storage under this checkpoint's
// tasks/<tool-use-id>/ subtree — the durable-records materializer for #2058:
// subagent transcripts used to die at condensation because no producer ever
// set the (now deleted) WriteOptions.IsTask route.
//
// Every record is materialized on every condensation, whether completed or
// still in flight: a completed record's transcript is stored once here and
// then removed from session state by the caller (see resetCheckpointWindow);
// an in-flight record's transcript-so-far is stored and the record stays so
// the next condensation re-materializes it. A record whose transcript cannot
// be resolved or read still produces a payload — with TranscriptUnavailableReason
// set instead of a Transcript — so the pointer is never silently dropped.
//
// A record with an unsafe or empty ToolUseID or AgentID is skipped entirely —
// no payload at all, not even a reason-only one: an unsafe ToolUseID has no
// safe tasks/<id>/ directory to put a task.json under in the first place, and
// an empty/unsafe AgentID cannot be stored safely and would corrupt the
// agent-<id>.jsonl filename (see writeTaskRecordEntries, which re-validates as
// a last resort). This must
// never wedge condensation — a poisoned record produces zero payloads, not an
// error, and the caller's normal completed-record removal
// (resetCheckpointWindow) still drops it once completed, since a record that
// can never materialize would otherwise retry forever.
//
// Task assets are appended to the incoming assets slice and returned (rather
// than living on TaskPayload, which has no Assets field of its own) so they
// join the checkpoint's own Assets list — see WriteOptions.Assets.
func (s *ManualCommitStrategy) materializeTaskRecords(
	ctx, logCtx context.Context,
	ag agent.Agent,
	state *SessionState,
	assets []cpkg.TranscriptAsset,
) ([]cpkg.TaskPayload, []cpkg.TranscriptAsset) {
	if len(state.TaskRecords) == 0 {
		return nil, assets
	}

	// One fetch budget for every record: each may re-export its subagent.
	ctx = agent.WithSubagentFetchBudget(ctx, agent.SubagentFetchBudget)
	inventoryPaths := resolveInventoryTaskTranscripts(ctx, ag, state)
	payloads := make([]cpkg.TaskPayload, 0, len(state.TaskRecords))
	for _, record := range state.TaskRecords {
		payload, taskAssets, ok := taskPayload(ctx, logCtx, ag, state, record, inventoryPaths[record.AgentID], true)
		if !ok {
			continue
		}
		assets = append(assets, taskAssets...)
		payloads = append(payloads, payload)
	}

	return payloads, assets
}

// taskPayload builds one task record's stored form; see materializeTaskRecords
// for the rules. ok is false for a record with an unsafe or missing ToolUseID
// or AgentID, which cannot be stored at all.
func taskPayload(
	ctx, logCtx context.Context,
	ag agent.Agent,
	state *SessionState,
	record session.TaskRecord,
	inventoryPath string,
	externalizeImages bool,
) (payload cpkg.TaskPayload, assets []cpkg.TranscriptAsset, ok bool) {
	if record.ToolUseID == "" || validation.ValidateToolUseID(record.ToolUseID) != nil {
		logging.Warn(logCtx, "skipping task record: unsafe or empty tool_use_id",
			slog.String("session_id", state.SessionID),
			slog.String("tool_use_id", record.ToolUseID),
		)
		return cpkg.TaskPayload{}, nil, false
	}
	if record.AgentID == "" || validation.ValidateAgentID(record.AgentID) != nil {
		logging.Warn(logCtx, "skipping task record: unsafe or missing agent_id",
			slog.String("session_id", state.SessionID),
			slog.String("tool_use_id", record.ToolUseID),
		)
		return cpkg.TaskPayload{}, nil, false
	}

	payload = cpkg.TaskPayload{
		ToolUseID:       record.ToolUseID,
		AgentID:         record.AgentID,
		SubagentType:    record.SubagentType,
		TaskDescription: record.TaskDescription,
		Files:           record.Files,
		TokenUsage:      record.TokenUsage,
		StartedAt:       record.StartedAt,
		CompletedAt:     record.CompletedAt,
	}
	raw, transcriptPath, readErr := readTaskTranscript(ctx, logCtx, ag, state, record, inventoryPath)
	if transcriptPath == "" && readErr == nil {
		payload.TranscriptUnavailableReason = taskTranscriptReasonUnresolvable
		return payload, nil, true
	}
	if readErr != nil {
		logging.Warn(logCtx, "failed to read subagent transcript; storing task without it",
			slog.String("session_id", state.SessionID),
			slog.String("tool_use_id", record.ToolUseID),
			slog.String("error", readErr.Error()),
		)
		payload.TranscriptUnavailableReason = taskTranscriptReasonUnreadable
		return payload, nil, true
	}
	if len(raw) == 0 {
		payload.TranscriptUnavailableReason = taskTranscriptReasonEmpty
		return payload, nil, true
	}
	payload.TokenUsage = condensedTaskTokenUsage(ctx, ag, record, raw)

	redacted, taskAssets, tooLarge, prepErr := prepareTaskTranscriptForStorage(ctx, logCtx, ag, state, transcriptPath, raw, externalizeImages)
	if tooLarge {
		payload.TranscriptUnavailableReason = taskTranscriptReasonTooLarge
		return payload, nil, true
	}
	if prepErr != nil {
		logging.Warn(logCtx, "failed to redact subagent transcript; storing task without it",
			slog.String("session_id", state.SessionID),
			slog.String("tool_use_id", record.ToolUseID),
			slog.String("error", prepErr.Error()),
		)
		payload.TranscriptUnavailableReason = taskTranscriptReasonRedactionFailed
		return payload, nil, true
	}

	payload.Transcript = redacted
	return payload, taskAssets, true
}

// ErrTaskNotStorable reports a task record whose identity cannot be stored, so
// writing it can never succeed.
var ErrTaskNotStorable = errors.New("task record has no storable identity")

// AttachTaskToCheckpoint stores a completed task record directly in an
// existing checkpoint, for a foreground subagent whose own commit condensed the
// session before its record existed. The record never enters state.TaskRecords:
// the checkpoint holds it, so no later commit has anything to claim.
//
// Images stay inline in the stored transcript, as they do whenever image
// externalization is off: a checkpoint's assets belong to its session, and
// turn-end replaces them when it rewrites that session.
func (s *ManualCommitStrategy) AttachTaskToCheckpoint(ctx context.Context, ag agent.Agent, state *SessionState, record session.TaskRecord, checkpointID id.CheckpointID) error {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	ctx = agent.WithSubagentFetchBudget(ctx, agent.SubagentFetchBudget)
	scoped := *state
	scoped.TaskRecords = []session.TaskRecord{record}
	inventoryPath := resolveInventoryTaskTranscripts(ctx, ag, &scoped)[record.AgentID]
	payload, _, ok := taskPayload(ctx, logCtx, ag, state, record, inventoryPath, false)
	if !ok {
		return ErrTaskNotStorable
	}

	stores, closeRepo, err := s.openHookStores(ctx)
	if err != nil {
		return err
	}
	defer closeRepo()
	if err := stores.Persistent.Write(ctx, cpkg.Tasks{
		CheckpointID: checkpointID,
		Tasks:        []cpkg.TaskPayload{payload},
	}); err != nil {
		return fmt.Errorf("add task to checkpoint %s: %w", checkpointID, err)
	}
	return nil
}

// TaskCheckpointForFiles picks which of candidates, newest first, holds a
// commit carrying any of files: the first whose stored files touched include
// one. When none matches and every candidate was readable, it returns the empty
// ID. A candidate it cannot read could be the match, so then it returns the
// newest candidate rather than drop the task.
func (s *ManualCommitStrategy) TaskCheckpointForFiles(ctx context.Context, candidates []id.CheckpointID, files []string) id.CheckpointID {
	if len(candidates) == 0 {
		return id.EmptyCheckpointID
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	stores, closeRepo, err := s.openHookStores(ctx)
	if err != nil {
		logging.Warn(logCtx, "cannot check which checkpoint holds the task's commit; using the newest",
			slog.Any("candidates", candidates),
			slog.String("error", err.Error()))
		return candidates[0]
	}
	defer closeRepo()
	var unreadable []id.CheckpointID
	var readErr error
	for _, candidate := range candidates {
		summary, err := cpkg.ReadCheckpoint(ctx, stores.Persistent, candidate)
		if err != nil {
			unreadable = append(unreadable, candidate)
			readErr = err
			continue
		}
		if slices.ContainsFunc(summary.FilesTouched, func(f string) bool { return slices.Contains(files, f) }) {
			return candidate
		}
	}
	if len(unreadable) > 0 {
		logging.Warn(logCtx, "could not read every candidate checkpoint for the task's commit; using the newest",
			slog.Any("candidates", candidates),
			slog.Any("unreadable", unreadable),
			slog.String("error", readErr.Error()))
		return candidates[0]
	}
	return id.EmptyCheckpointID
}

// maxTaskAttachmentRetries bounds how many turn ends retry a pending task
// attachment before it is dropped.
const maxTaskAttachmentRetries = 3

// retryPendingTaskAttachments writes each pending task attachment into its
// checkpoint, keeping the ones that fail until maxTaskAttachmentRetries turn
// ends have failed too.
func (s *ManualCommitStrategy) retryPendingTaskAttachments(ctx context.Context, state *SessionState) {
	if len(state.PendingTaskAttachments) == 0 {
		return
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		logging.Warn(logCtx, "cannot retry pending task attachments: unknown agent",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()))
		return
	}
	var kept []session.TaskAttachment
	for _, attachment := range state.PendingTaskAttachments {
		attrs := []any{
			slog.String("session_id", state.SessionID),
			slog.String("tool_use_id", attachment.Record.ToolUseID),
			slog.String("checkpoint_id", attachment.CheckpointID),
		}
		checkpointID, err := id.NewCheckpointID(attachment.CheckpointID)
		if err == nil {
			err = s.AttachTaskToCheckpoint(ctx, ag, state, attachment.Record, checkpointID)
		}
		if err == nil {
			logging.Info(logCtx, "added pending task record to its checkpoint", attrs...)
			continue
		}
		attachment.FailedRetries++
		if errors.Is(err, ErrTaskNotStorable) || attachment.FailedRetries >= maxTaskAttachmentRetries {
			logging.Warn(logCtx, "dropping task record that could not be added to its checkpoint",
				append(attrs, slog.Int("failed_retries", attachment.FailedRetries), slog.String("error", err.Error()))...)
			continue
		}
		logging.Warn(logCtx, "task record still not added to its checkpoint; will retry at the next turn end",
			append(attrs, slog.Int("failed_retries", attachment.FailedRetries), slog.String("error", err.Error()))...)
		kept = append(kept, attachment)
	}
	state.PendingTaskAttachments = kept
}

// openHookStores opens the checkpoint store with the git-hook envelope. The
// returned func closes the repository.
func (s *ManualCommitStrategy) openHookStores(ctx context.Context) (*cpkg.Stores, func(), error) {
	repo, err := OpenRepository(ctx)
	if err != nil {
		return nil, nil, err
	}
	stores, err := cpkg.Open(ctx, repo, s.hookCheckpointStoreOptions(ctx))
	if err != nil {
		_ = repo.Close()
		return nil, nil, fmt.Errorf("open checkpoint store: %w", err)
	}
	return stores, func() { _ = repo.Close() }, nil
}

// readTaskTranscript reads a task record's transcript: the agent-declared
// path first, then the agent's verified inventory resolution (inventoryPath),
// then the agent-layout fallback — declared paths are unreliable (agents
// relocate/clean up transcripts), which is why the fallback resolvers exist at
// all, so a declared-but-unreadable path must not short-circuit past them. A
// record marked TranscriptUnavailable skips all three, since its agent said
// nothing at those paths belongs to it.
//
// When none yields a transcript, an agent that can re-export its subagents
// (SubagentTranscriptFetcher) is asked for one, for a completed record whose
// stop hook's export failed. A live record is not fetched: its transcript is
// partial, and the record is stored again once it completes. A fetch error is
// logged and the earlier outcome stands.
//
// Returns an empty path and nil error when nothing could be resolved, and a
// non-nil error when a candidate existed but could not be read.
func readTaskTranscript(ctx, logCtx context.Context, ag agent.Agent, state *SessionState, record session.TaskRecord, inventoryPath string) ([]byte, string, error) {
	var candidates []string
	if !record.TranscriptUnavailable {
		if record.DeclaredTranscriptPath != "" {
			candidates = append(candidates, record.DeclaredTranscriptPath)
		}
		if inventoryPath != "" {
			candidates = append(candidates, inventoryPath)
		}
		if fallback := resolveTaskTranscriptPath(state, record.AgentID); fallback != "" && fallback != record.DeclaredTranscriptPath {
			candidates = append(candidates, fallback)
		}
	}
	var readErr error
	if len(candidates) > 0 {
		raw, path, err := readFirstTranscript(candidates)
		if err == nil {
			return raw, path, nil
		}
		readErr = err
	}

	fetcher, ok := agent.AsSubagentTranscriptFetcher(ag)
	if !ok || record.CompletedAt.IsZero() {
		return nil, "", readErr
	}
	path, err := agent.FetchSubagentTranscript(ctx, fetcher, record.AgentID, record.ToolUseID, record.StartedAt, record.CompletedAt)
	if err != nil {
		logging.Warn(logCtx, "failed to fetch subagent transcript from the agent",
			slog.String("session_id", state.SessionID),
			slog.String("tool_use_id", record.ToolUseID),
			slog.String("error", err.Error()),
		)
		return nil, "", readErr
	}
	raw, err := agent.ReadTranscriptFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("read fetched subagent transcript: %w", err)
	}
	return raw, path, nil
}

// condensedTaskTokenUsage returns the token usage to store for a task: its
// recorded usage, or, when that usage was computed from the subagent's
// transcript at completion, the usage of the transcript read now. An agent can
// stop before it has written its last API calls (Claude Code), and a
// background agent woken again by a child it launched stops more than once
// while only its first stop completes the record, so the transcript at
// condensation is the complete one.
//
// Only completed records are recomputed: a live record's usage would be
// partial, and stored again in full once it completes. External agents are
// left alone, since their usage is computed from what their binary's
// read-transcript returns, not from the raw file. The recompute never lowers
// the recorded call count: the transcript only grows, so a smaller result
// means a different or unparseable file was read. Usage is computed from the
// raw bytes, before redaction, like every other token count; redaction could
// rewrite the message IDs that usage is deduplicated by.
func condensedTaskTokenUsage(ctx context.Context, ag agent.Agent, record session.TaskRecord, raw []byte) *agent.TokenUsage {
	recorded := record.TokenUsage
	if !record.TokenUsageFromTranscript || record.CompletedAt.IsZero() || ag == nil || external.IsExternal(ag) {
		return recorded
	}
	usage := agent.CalculateTokenUsage(ctx, ag, raw, 0, "")
	if !HasTokenUsageData(usage) || (recorded != nil && usage.APICallCount < recorded.APICallCount) {
		return recorded
	}
	return usage
}

// readFirstTranscript tries each candidate path in order and returns the bytes
// of the first one that reads successfully, along with the path it came from
// (for logging — never for storage). Returns the last error when every
// candidate fails (callers only reach here with at least one candidate).
func readFirstTranscript(candidates []string) ([]byte, string, error) {
	var lastErr error
	for _, path := range candidates {
		data, err := agent.ReadTranscriptFile(path)
		if err == nil {
			return data, path, nil
		}
		lastErr = err
	}
	return nil, "", lastErr
}

// sidecarSessionImages captures images an agent stores OUTSIDE the transcript
// (e.g. Cursor's per-session SQLite blob store) as checkpoint assets, so they are
// preserved with the session even though they never appear in full.jsonl. Unlike
// externalizeSessionImages there is no transcript placeholder and no round trip:
// these assets are preserve/view-only (the agent reads its own store on restore).
//
// Gated on the same opt-in flag. Best-effort: agents without the capability, or
// any capture error, yield no assets (the checkpoint is written without them).
func sidecarSessionImages(ctx, logCtx context.Context, ag agent.Agent, state *SessionState) []cpkg.TranscriptAsset {
	if !settings.IsImageExternalizationEnabled(ctx) {
		return nil
	}
	provider, ok := agent.AsSidecarImageProvider(ag)
	if !ok {
		return nil
	}
	assets, err := provider.SidecarImages(ctx, state.TranscriptPath)
	if err != nil {
		logging.Warn(logCtx, "sidecar image capture failed; checkpoint stored without them",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()))
		return nil
	}
	if len(assets) == 0 {
		return nil
	}
	out := make([]cpkg.TranscriptAsset, len(assets))
	for i, a := range assets {
		out[i] = cpkg.TranscriptAsset{Name: a.Name, MediaType: a.MediaType, Data: a.Data}
	}
	return out
}

// checkpointStepCount returns the number of user prompts attributed to the
// checkpoint being written: the turns counted since the current window's base.
// The base is re-anchored (deferred) the next time a turn is counted after a
// checkpoint write, so back-to-back checkpoints with no prompt between them share
// a count. Floored at 1 so we never record 0 (covers a fast-path checkpoint
// before any turn, and exec-mode gaps where turns weren't counted). Attach has
// its own count (see attachStepCount); it does not go through this path.
func checkpointStepCount(s *SessionState) int {
	if w := s.SessionTurnCount - s.PromptWindowBase; w >= 1 {
		return w
	}
	return 1
}

// CondenseSession condenses a session's pending work to permanent storage.
// checkpointID is the 12-hex-char value from the Entire-Checkpoint trailer.
// Metadata is stored at sharded path: <checkpoint_id[:2]>/<checkpoint_id[2:]>/
// Uses checkpoint.PersistentStore.Write with a checkpoint.Session request for persistent storage.
//
// The transcript comes from the agent's live transcript, falling back to the
// sanitized copy the last Stop stored under .entire/metadata/<session>/ (see
// condensationTranscript); files touched come from session state.
//
// A condensation that writes the session into a checkpoint (or finds that an
// interrupted one already did) adds the checkpoint to state.CheckpointIDs, so
// every caller that saves the state afterwards keeps the session's checkpoint
// history the same way. The snapshot, which discards the state, appends the ID
// itself.
func (s *ManualCommitStrategy) CondenseSession(ctx context.Context, repo *git.Repository, checkpointID id.CheckpointID, state *SessionState, committedFiles map[string]struct{}, opts ...condenseOpts) (*CondenseResult, error) {
	result, err := s.condenseSession(ctx, repo, checkpointID, state, committedFiles, opts...)
	if err == nil && result != nil && !result.Skipped {
		state.RecordCheckpointID(result.CheckpointID)
	}
	return result, err
}

func (s *ManualCommitStrategy) condenseSession(ctx context.Context, repo *git.Repository, checkpointID id.CheckpointID, state *SessionState, committedFiles map[string]struct{}, opts ...condenseOpts) (*CondenseResult, error) {
	ag, _ := agent.GetByAgentType(state.AgentType) //nolint:errcheck // ag may be nil for unknown agent types; callers use type assertions so nil is safe
	var o condenseOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	condenseStart := time.Now()

	// Re-resolve transcript path before any reads — handles agents that relocate
	// transcripts mid-session (e.g., Cursor CLI flat → nested layout change).
	// Errors are ignored; downstream readers handle missing transcripts gracefully.
	resolveTranscriptPath(state) //nolint:errcheck,gosec // best-effort; downstream readers handle missing files

	// Complete a turn-end offset advance that lost the transcript flush race
	// (late-transcript agents) before any offset-scoped extraction below.
	resolvePendingTranscriptOffset(logCtx, ag, state)

	extractStart := time.Now()
	_, extractSessionDataSpan := perf.Start(ctx, "extract_session_data")
	storedRoot := o.storedRoot
	if storedRoot == nil {
		storedRoot = storedSessionRootOrNil(ctx, state)
	}
	// The session the agent-commit fast path stamped this trailer for made the
	// commit: its checkpoint is written even without a transcript or recorded
	// files, since the trailer already names it (agentStampedFor).
	stampedFor := agentStampedFor(ctx, checkpointID, state.SessionID)
	sessionData, extractErr := s.extractSessionDataFrom(ctx, ag, state, storedRoot, stampedFor)
	if extractErr != nil {
		extractSessionDataSpan.RecordError(extractErr)
		extractSessionDataSpan.End()
		return nil, extractErr
	}
	extractSessionDataSpan.End()
	extractDuration := time.Since(extractStart)

	// Read the live transcript now, so a commit in the middle of a turn
	// stores everything used up to it.
	if ObserveTokenLedger(ctx, state) {
		// Child sessions' usage is credited outside the ledger; add it here as
		// resolveCondensedTokenUsage does, and resetCheckpointWindow rebaselines it.
		sessionData.TokenUsage = session.WithChildSessionTokens(state.TokenLedger.Pending(), state.PendingChildSessionTokens())
	} else {
		resolveCondensedTokenUsage(ctx, ag, state, sessionData)
	}

	// Backfill the model from the transcript for agents that don't report it via
	// hooks (e.g., Pi records message.model but its hook events carry no model
	// field). Only fills when the model is otherwise unknown — hook-reported
	// models take precedence.
	if state.ModelName == "" {
		if model := sessionStateBackfillModel(ctx, ag, sessionData.Transcript); model != "" {
			state.ModelName = model
		}
	}

	if !stampedFor {
		if skipped := skipIfNothingToCondense(logCtx, sessionData, state, checkpointID); skipped != nil {
			return skipped, nil
		}
	}

	filterFilesTouched(sessionData, committedFiles, state, o.agentCommitFiles)

	// sessionData.Transcript is left as the raw transcript; only the sanitized,
	// externalized, redacted copy is stored.
	externalizedTranscript, extractedAssets, transcriptSizeBaseline := prepareTranscriptForStorage(ctx, logCtx, ag, state, sessionData.Transcript)

	redactedTranscript, redactDuration, err := redactOrDrop(logCtx, repo, state.SessionID, externalizedTranscript, checkpointID, o.failOnRedactionError)
	if err != nil {
		return nil, err
	}
	// A trailer the fast path stamped for this session is already in the
	// commit, so its checkpoint is written even when nothing is left to store.
	if !stampedFor {
		if skipped := skipIfPostRedactionEmpty(logCtx, redactedTranscript, sessionData, state, checkpointID); skipped != nil {
			return skipped, nil
		}
	}

	// Telemetry-only search probe, computed exactly once for every result this
	// function can return (the recovery result below included) so no
	// construction site can ship the zero value by omission — the fabricated
	// negative searchProbe.measured exists to catch. Gated: the scan is a
	// full-transcript pass, and only the PostCommit path, with telemetry
	// enabled, has a reader for it. detectSearchUsage maps a nil agent or
	// empty transcript to unsupported, which is the honest answer for the
	// no-transcript extraction branch.
	if o.searchProbeAllowed != nil && o.searchProbeAllowed() {
		sessionData.SearchProbe = detectSearchUsage(ag, sessionData.Transcript)
	}

	// Capture agent sidecar images (e.g. Cursor's SQLite store) after the skip
	// check, so the sqlite3 shell-out is avoided when the checkpoint is discarded.
	extractedAssets = append(extractedAssets, sidecarSessionImages(ctx, logCtx, ag, state)...)

	// Materialize this session's subagent task records (#2058): every
	// completed-or-in-flight record's transcript is resolved, redacted, and
	// stored under this checkpoint's tasks/<tool-use-id>/ subtree.
	taskPayloads, extractedAssets := s.materializeTaskRecords(ctx, logCtx, ag, state, extractedAssets)

	store, err := s.getPersistentStore(ctx, repo)
	if err != nil {
		return nil, err
	}
	recovery := recoverInterruptedCondensation(
		ctx, logCtx,
		o.reconcileInterrupted && state.NeedsCondensationRecovery(),
		store, state, redactedTranscript, extractedAssets, sessionData, transcriptSizeBaseline,
	)
	if recovery.done {
		return recovery.result, recovery.err
	}

	// An amend in the same turn writes the checkpoint again after the commit
	// before it used up prompt.txt, and the write replaces all the session has
	// there: carry the prompts over.
	if len(sessionData.Prompts) == 0 {
		sessionData.Prompts = storedSessionPrompts(ctx, store, checkpointID, state.SessionID)
	}
	if len(sessionData.Prompts) == 0 && len(sessionData.Transcript) > 0 && stampedFor && o.writtenByCommit != "" {
		sessionData.Prompts = messageOnlyAmendPrompts(ctx, repo, store, state, checkpointID, o.writtenByCommit)
	}

	writeOpts, newSkillEvents := buildCondensationWriteOptions(
		ctx, repo, state, sessionData, redactedTranscript, extractedAssets,
		taskPayloads, checkpointID,
	)
	if o.recordedBranch != nil {
		writeOpts.Branch = *o.recordedBranch
	}
	if commitSHA, ok := recordedCommitLink(ctx); ok {
		writeOpts.LinkedCommits = []cpkg.LinkedCommit{{SHA: commitSHA}}
	}
	if o.writtenByCommit != "" {
		writeOpts.WrittenByCommits = []string{o.writtenByCommit}
	}

	writeV1Start := time.Now()
	writeCtx, writeCommittedSpan := perf.Start(ctx, "write_committed_v1")
	writeRequest := condensationSessionWriteRequest(writeOpts)
	if err := store.Write(writeCtx, writeRequest); err != nil {
		writeCommittedSpan.RecordError(err)
		writeCommittedSpan.End()
		return nil, fmt.Errorf("failed to write checkpoint metadata: %w", err)
	}
	writeCommittedSpan.End()
	writeV1Duration := time.Since(writeV1Start)

	// Deferred prompt-window reset: a checkpoint was written, so the window base
	// must be re-anchored — but not now. We defer until the next counted turn (in
	// persistEventMetadataToState) so two checkpoints with no prompt between them
	// report the same count instead of the second showing 0.
	state.PromptWindowResetPending = true

	logging.Debug(logCtx, "condense timings",
		slog.String("session_id", state.SessionID),
		slog.String("checkpoint_id", checkpointID.String()),
		slog.Int64("extract_session_data_ms", extractDuration.Milliseconds()),
		slog.Int64("redact_transcript_ms", redactDuration.Milliseconds()),
		slog.Int64("write_committed_v1_ms", writeV1Duration.Milliseconds()),
		slog.Int64("total_ms", time.Since(condenseStart).Milliseconds()),
		slog.Int("transcript_bytes", len(sessionData.Transcript)),
		slog.Int("transcript_lines", sessionData.FullTranscriptLines),
	)

	return &CondenseResult{
		CheckpointID:           checkpointID,
		SessionID:              state.SessionID,
		CheckpointsCount:       checkpointStepCount(state),
		FilesTouched:           sessionData.FilesTouched,
		Prompts:                sessionData.Prompts,
		TotalTranscriptLines:   sessionData.FullTranscriptLines,
		TranscriptSizeBaseline: transcriptSizeBaseline,
		NewSkillEvents:         newSkillEvents,
		SearchProbe:            sessionData.SearchProbe,
	}, nil
}

// condensationSessionWriteRequest returns the write request for one
// condensation. Every condensation write is ReservedSession, unconditionally.
//
// The tempting refinement — send ReservedSession only when this session's own
// pending attempt matches the checkpoint ID, and plain Session otherwise —
// is wrong, and wrong in a worse direction than the problem it solves. A
// checkpoint can hold several sessions, and only the one that reserved the ID
// carries the reservation in its state. Routing per session would send the
// reserving session's write to the backend the ID belongs to and every sibling's
// write to the configured primary, splitting one checkpoint across both
// backends. Reads are not symmetrical about that: a ULID resolves from git-refs
// only, so the siblings written to the branch would simply be invisible. See
// TestCondensationSessionWrites_KeepSharedReservedCheckpointInOneBackend.
//
// The cost of routing everything by ID format is narrow. It only diverges from
// the configured primary when the ID's format disagrees with the primary, and
// the two fail-soft defaults agree: GenerateCheckpointID mints hex when the
// checkpoints config cannot be read, and resolvePrimaryType defaults to
// git-branch on the same unreadable config. Reaching a mismatch on a *fresh* ID
// therefore takes a config read that succeeds for one call and fails for the
// other — and even then the checkpoint stays readable, because a hex ID under a
// git-refs primary falls through to the branch on read.
//
// If the per-checkpoint routing decision ever does need to be conditional, it
// has to be made once for the whole checkpoint (from the commit trailer or a
// checkpoint-level flag), never per session.
func condensationSessionWriteRequest(opts cpkg.WriteOptions) cpkg.WriteRequest {
	return cpkg.ReservedSession(opts)
}

func buildCondensationWriteOptions(
	ctx context.Context,
	repo *git.Repository,
	state *SessionState,
	sessionData *ExtractedSessionData,
	transcript redact.RedactedBytes,
	assets []cpkg.TranscriptAsset,
	tasks []cpkg.TaskPayload,
	checkpointID id.CheckpointID,
) (cpkg.WriteOptions, []agent.SkillEvent) {
	authorName, authorEmail := GetGitAuthorFromRepo(repo)

	var summary *cpkg.Summary
	if settings.IsSummarizeEnabled(ctx) && transcript.Len() > 0 {
		summary = generateSummary(ctx, transcript, sessionData.FilesTouched, state)
	}

	// Post-commit emits regex-only blobs. OPF runs later in the
	// pre-push rewrite path, never here.
	newSkillEvents, skillEvents := persistNewSkillEvents(state, sessionData.SkillEvents)
	return cpkg.WriteOptions{
		CheckpointID:                checkpointID,
		SessionID:                   state.SessionID,
		Strategy:                    StrategyNameManualCommit,
		Branch:                      GetCurrentBranchName(repo),
		Transcript:                  transcript,
		Assets:                      assets,
		Tasks:                       tasks,
		Prompts:                     sessionData.Prompts,
		FilesTouched:                sessionData.FilesTouched,
		CheckpointsCount:            checkpointStepCount(state),
		SaveStepCount:               state.StepCount,
		AuthorName:                  authorName,
		AuthorEmail:                 authorEmail,
		Agent:                       state.AgentType,
		Model:                       state.ModelName,
		TurnID:                      state.TurnID,
		PreviousCheckpointID:        new(state.PreviousCheckpointIDFor(checkpointID)),
		TranscriptIdentifierAtStart: state.TranscriptIdentifierAtStart,
		CheckpointTranscriptStart:   state.CheckpointTranscriptStart,
		TokenUsage:                  sessionData.TokenUsage,
		SessionTokenUsage:           SessionTokenUsage(state),
		SkillEvents:                 skillEvents,
		SessionMetrics:              buildSessionMetrics(state),
		Summary:                     summary,
		Kind:                        string(state.Kind),
		ReviewSkills:                state.ReviewSkills,
		ReviewPrompt:                state.ReviewPrompt,
		HasReview:                   state.Kind.IsReview(),
		HasInvestigation:            state.Kind.IsInvestigate(),
		InvestigateRunID:            state.InvestigateRunID,
		InvestigateTopic:            state.InvestigateTopic,
	}, newSkillEvents
}

// redactOrDrop runs redactSessionTranscript and, on failure, logs a warning
// and returns empty bytes. Drop-on-failure is the long-standing contract here:
// hooks have no retry path, and a failed redaction must not block the commit.
// failOnError returns the failure instead, for callers whose only purpose is
// the transcript (condenseOpts.failOnRedactionError).
func redactOrDrop(logCtx context.Context, repo *git.Repository, sessionID string, transcript []byte, checkpointID id.CheckpointID, failOnError bool) (redact.RedactedBytes, time.Duration, error) {
	redactedTranscript, redactDuration, err := redactSessionTranscript(logCtx, repo, sessionID, transcript)
	if err != nil && failOnError {
		return redact.RedactedBytes{}, redactDuration, fmt.Errorf("failed to redact transcript: %w", err)
	}
	if err != nil {
		logging.Warn(logCtx, "failed to redact transcript secrets, dropping transcript for checkpoint",
			slog.String("session_id", sessionID),
			slog.String("checkpoint_id", checkpointID.String()),
			slog.String("error", err.Error()),
		)
		return redact.RedactedBytes{}, redactDuration, nil
	}
	return redactedTranscript, redactDuration, nil
}

// skipIfNothingToCondense returns a Skipped result when there is no
// transcript, no files touched, AND no task records — nothing meaningful to
// condense, so return early instead of writing a metadata-only stub. A
// records-only session (read-only background subagent, empty parent
// transcript) must still write: its task payloads are the checkpoint's content.
//
// This check MUST run before filterFilesTouched. That function's fallback
// assigns all committed files to sessions with empty FilesTouched (designed
// for mid-turn commits where SaveStep hasn't run yet). Without this ordering,
// genuinely empty sessions (no transcript, no steps, no tracked files) would
// acquire committed files from the fallback and bypass this gate.
func skipIfNothingToCondense(logCtx context.Context, sessionData *ExtractedSessionData, state *SessionState, checkpointID id.CheckpointID) *CondenseResult {
	if len(sessionData.Transcript) > 0 || len(sessionData.FilesTouched) > 0 || state.HasTaskContent() {
		return nil
	}
	logging.Info(logCtx, "session skipped: no transcript or files to condense",
		slog.String("session_id", state.SessionID),
		slog.String("agent_type", string(state.AgentType)),
		slog.String("checkpoint_id", checkpointID.String()),
		slog.Int("step_count", state.StepCount),
		slog.String("transcript_path", state.TranscriptPath),
	)
	return newSkippedResult(checkpointID, state.SessionID)
}

// skipIfPostRedactionEmpty returns a Skipped result when redaction emptied the
// transcript AND the filtered FilesTouched is also empty. Without this, a
// session that passed the pre-redaction gate but got its transcript dropped by
// a malformed-JSONL redaction error would write a metadata-only stub. A
// session with task payloads to materialize must still write even when its
// parent transcript redacts to empty.
func skipIfPostRedactionEmpty(logCtx context.Context, redactedTranscript redact.RedactedBytes, sessionData *ExtractedSessionData, state *SessionState, checkpointID id.CheckpointID) *CondenseResult {
	if redactedTranscript.Len() > 0 || len(sessionData.FilesTouched) > 0 || state.HasTaskContent() {
		return nil
	}
	logging.Info(logCtx, "session skipped: nothing to persist after redaction",
		slog.String("session_id", state.SessionID),
		slog.String("agent_type", string(state.AgentType)),
		slog.String("checkpoint_id", checkpointID.String()),
	)
	return newSkippedResult(checkpointID, state.SessionID)
}

func newSkippedResult(checkpointID id.CheckpointID, sessionID string) *CondenseResult {
	return &CondenseResult{
		CheckpointID: checkpointID,
		SessionID:    sessionID,
		Skipped:      true,
	}
}

// redactSessionTranscript redacts the transcript once for use by both the compact
// package and the checkpoint stores. Returns the redacted bytes and the duration
// of the redaction operation for perf logging. Also the redaction step
// prepareTaskTranscriptForStorage reuses for a subagent's own transcript.
//
// A non-nil repo with a sessionID opts into prefix reuse (see
// checkpoint/redact_cache.go); a nil repo or empty sessionID redacts the whole
// content, which is what the per-subagent caller wants -- a task transcript is
// not the append-only stream the cache assumes.
func redactSessionTranscript(
	ctx context.Context,
	repo *git.Repository,
	sessionID string,
	transcript []byte,
) (redact.RedactedBytes, time.Duration, error) {
	start := time.Now()
	_, span := perf.Start(ctx, "redact_transcript")
	defer span.End()

	if len(transcript) == 0 {
		return redact.RedactedBytes{}, time.Since(start), nil
	}

	redacted, err := cpkg.RedactTranscriptCached(ctx, repo, sessionID, transcript, redactSessionJSONLBytes)
	if err != nil {
		span.RecordError(err)
		return redact.RedactedBytes{}, time.Since(start), fmt.Errorf("failed to redact transcript secrets: %w", err)
	}
	return redacted, time.Since(start), nil
}

// filterFilesTouched narrows sessionData.FilesTouched to files present in
// committedFiles. When no prior files were recorded, it falls back to the
// committed set (minus Entire metadata) — but only when sessionHasEvidenceOfWork
// is true. The fallback was originally unconditional, which let sessions that
// were registered at SessionStart but never produced anything (e.g. ephemeral
// Codex sessions whose hooks fired with a null transcript_path and never
// reached SaveStep) inherit another session's committed files.
//
// agentCommitFiles (condenseOpts.agentCommitFiles), when set, means the
// session's own agent made the commit mid-turn: the result is every credited
// file outside Entire and agent metadata, plus committed metadata files the
// session recorded editing, and the evidence-of-work guard is skipped because
// the commit itself is the evidence. Only the checkpoint's files_touched
// changes; session state and carry-forward still use the recorded files.
// The session the fast path stamped the trailer for (agentStampedFor) earns
// whole-commit credit only this way, under the same rule.
func filterFilesTouched(sessionData *ExtractedSessionData, committedFiles map[string]struct{}, state *SessionState, agentCommitFiles map[string]struct{}) {
	if len(committedFiles) == 0 {
		return
	}
	if len(agentCommitFiles) > 0 {
		sessionData.FilesTouched = agentCommitFilesTouched(sessionData.FilesTouched, committedFiles, agentCommitFiles)
		return
	}
	if len(sessionData.FilesTouched) > 0 {
		filtered := make([]string, 0, len(sessionData.FilesTouched))
		for _, f := range sessionData.FilesTouched {
			if _, ok := committedFiles[f]; ok {
				filtered = append(filtered, f)
			}
		}
		sessionData.FilesTouched = filtered
		// A record of another worktree that shares nothing with a commit made
		// there is not this commit's work: the session was linked otherwise
		// (its agent made the commit, say from a shell edit), so treat it as
		// having recorded nothing, as it would without that record.
		if len(filtered) > 0 || state == nil || !state.InWorktreeView {
			return
		}
	}
	if !sessionHasEvidenceOfWork(sessionData, state) {
		return
	}
	sessionData.FilesTouched = committedFilesExcludingMetadata(committedFiles)
}

// agentCommitFilesTouched returns the sorted union of the recorded files the
// commit contains and every credited file outside Entire metadata. Recorded
// files matter for metadata paths (e.g. opencode.json) the session itself
// edited, which the ordinary recorded ∩ committed path also keeps.
func agentCommitFilesTouched(recorded []string, committedFiles, credited map[string]struct{}) []string {
	union := committedFilesExcludingMetadata(credited)
	seen := make(map[string]struct{}, len(union))
	for _, f := range union {
		seen[f] = struct{}{}
	}
	for _, f := range recorded {
		_, inCommit := committedFiles[f]
		_, dup := seen[f]
		if inCommit && !dup {
			seen[f] = struct{}{}
			union = append(union, f)
		}
	}
	slices.Sort(union)
	return union
}

// sessionHasEvidenceOfWork returns true when the session looks like a real
// participant — it produced a readable transcript, a prior SaveStep recorded a
// checkpoint (StepCount > 0), or it has a transcript that was refused for its
// format (without files, only a session the fast path stamped the commit for
// gets here with one; see skipIfNothingToCondense). False means the session
// was likely registered but never did anything; treating such a session as the
// author of the committed files would attribute another session's work to it.
// Task records deliberately do NOT count here: a record-bearing session may
// have touched no files at all (read-only subagent), so letting records
// qualify the session for the committed-files fallback would be the exact
// mis-attribution this guard prevents.
func sessionHasEvidenceOfWork(sessionData *ExtractedSessionData, state *SessionState) bool {
	if len(sessionData.Transcript) > 0 {
		return true
	}
	return state != nil && (state.StepCount > 0 || state.TranscriptRefused)
}

// sliceByAgentMetric scopes a transcript through the agent's own offset metric
// when it declares one, so the slice and the stored offset share a counting
// rule. ok is false for agents without the capability, which scope by
// transcript format instead.
func sliceByAgentMetric(agentType types.AgentType, content []byte, startOffset int) (scoped []byte, ok bool) {
	ag, err := agent.GetByAgentType(agentType)
	if err != nil {
		return nil, false
	}
	lw, ok := agent.AsLateTranscriptWriter(ag)
	if !ok {
		return nil, false
	}
	return lw.SliceTranscriptFromPosition(content, startOffset), true
}

// generateSummary produces an LLM-generated summary of the session transcript.
// The transcript must be pre-redacted to avoid sending secrets to the LLM.
// Returns nil if the scoped transcript is empty or generation fails.
func generateSummary(ctx context.Context, redactedTranscript redact.RedactedBytes, filesTouched []string, state *SessionState) *cpkg.Summary {
	summarizeCtx := logging.WithComponent(ctx, "summarize")
	transcriptBytes := redactedTranscript.Bytes()

	var scopedTranscript []byte
	// Late-transcript agents own their offset metric, so they own the slice
	// too: CheckpointTranscriptStart was produced by the agent's own counting
	// rule (CountTranscriptPosition), and re-deriving the position here with a
	// generic line slicer reintroduces exactly the drift that rule exists to
	// prevent. Same delegation the counting side already uses.
	if scoped, viaAgentMetric := sliceByAgentMetric(state.AgentType, transcriptBytes, state.CheckpointTranscriptStart); viaAgentMetric {
		scopedTranscript = scoped
	} else {
		switch state.AgentType {
		case agent.AgentTypeGemini:
			// No new Gemini sessions start, but one still in the session store when
			// Gemini CLI support was removed is condensed on the next commit.
			scoped, sliceErr := geminilegacy.SliceFromMessage(transcriptBytes, state.CheckpointTranscriptStart)
			if sliceErr != nil {
				logging.Warn(summarizeCtx, "failed to scope Gemini transcript for summary",
					slog.String("session_id", state.SessionID),
					slog.String("error", sliceErr.Error()))
			}
			scopedTranscript = scoped
		case agent.AgentTypeOpenCode:
			scoped, sliceErr := opencode.SliceFromMessage(transcriptBytes, state.CheckpointTranscriptStart)
			if sliceErr != nil {
				logging.Warn(summarizeCtx, "failed to scope OpenCode transcript for summary",
					slog.String("session_id", state.SessionID),
					slog.String("error", sliceErr.Error()))
			}
			scopedTranscript = scoped
		case agent.AgentTypeCodex, agent.AgentTypeClaudeCode, agent.AgentTypeCursor, agent.AgentTypeFactoryAIDroid, agent.AgentTypeAntigravity, agent.AgentTypeUnknown:
			// Plain JSONL: one record per line, so the stored offset is a
			// line count. Antigravity is listed only to keep the switch
			// exhaustive — it scopes through its own metric above, and
			// reaches this line only if its registry lookup fails.
			scopedTranscript = transcriptlib.SliceFromLine(transcriptBytes, state.CheckpointTranscriptStart)
		}
	}

	if len(scopedTranscript) == 0 {
		return nil
	}

	generator := buildSummaryGenerator(summarizeCtx)
	// scopedTranscript is sliced from redactedTranscript, which was redacted earlier in CondenseSession.
	summary, err := summarize.GenerateFromTranscript(summarizeCtx, redact.AlreadyRedacted(scopedTranscript), filesTouched, state.AgentType, generator, nil) // no progress in the auto-summary hot path
	if err != nil {
		logging.Warn(summarizeCtx, "summary generation failed",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()))
		return nil
	}
	logging.Info(summarizeCtx, "summary generated",
		slog.String("session_id", state.SessionID))
	return summary
}

// buildSummaryGenerator returns a Generator based on the configured summary provider.
// Returns nil if no provider is configured (GenerateFromTranscript falls back to ClaudeGenerator).
//
// The return type is the summarize.Generator interface rather than the concrete
// adapter pointer so callers can't accidentally hold a non-nil interface that
// wraps a nil pointer (the classic Go nil-interface footgun).
func buildSummaryGenerator(ctx context.Context) summarize.Generator {
	s, err := settings.Load(ctx)
	if err != nil {
		// Warn (not Debug): this is the auto-summarize hot path on every commit.
		// A settings-load failure silently downgrades the user's configured
		// provider to the default, and Debug would hide that from operators.
		logging.Warn(ctx, "could not load settings for summary provider, using default",
			"error", err.Error())
		return nil
	}
	if s.SummaryGeneration == nil || s.SummaryGeneration.Provider == "" {
		return nil
	}

	providerName := types.AgentName(s.SummaryGeneration.Provider)
	ag, err := agent.Get(providerName)
	if err != nil {
		discoverExternalSummaryProviders(ctx)
		ag, err = agent.Get(providerName)
		if err != nil {
			logging.Warn(ctx, "configured summary provider not available, using default",
				"provider", s.SummaryGeneration.Provider, "error", err.Error())
			return nil
		}
	}

	tg, ok := agent.AsTextGenerator(ag)
	if !ok {
		logging.Warn(ctx, "configured summary provider does not support text generation, using default",
			"provider", s.SummaryGeneration.Provider)
		return nil
	}

	// Check binary on PATH, not DetectPresence — a repo can use one agent
	// for development while a different agent generates summaries. Fall back
	// silently (Warn log) because this runs in the post-commit hook and a
	// hard error would block the commit.
	if !external.IsExternal(ag) && !isSummaryProviderCLIAvailable(providerName) {
		logging.Warn(ctx, "configured summary provider CLI binary not on PATH, using default",
			"provider", s.SummaryGeneration.Provider)
		return nil
	}

	return &summarize.TextGeneratorAdapter{
		TextGenerator: tg,
		Model:         summarize.ResolveModel(providerName, s.SummaryGeneration.Model),
	}
}

// buildSessionMetrics creates a SessionMetrics from session state if any metrics are available.
// Returns nil if no hook-provided metrics exist (e.g., for agents that don't report them).
func buildSessionMetrics(state *SessionState) *cpkg.SessionMetrics {
	if state.SessionDurationMs == 0 && state.SessionTurnCount == 0 && state.ContextTokens == 0 && state.ContextWindowSize == 0 {
		return nil
	}
	return &cpkg.SessionMetrics{
		DurationMs:        state.SessionDurationMs,
		TurnCount:         state.SessionTurnCount,
		ContextTokens:     state.ContextTokens,
		ContextWindowSize: state.ContextWindowSize,
	}
}

// resolveCondensedTokenUsage settles the token usage that goes into the
// condensed checkpoint metadata (sessionData.TokenUsage) and backfills the
// session-state total, applying the per-source fallbacks in priority order:
//
//  1. Session-state backfill from the freshly-extracted transcript: Copilot
//     CLI writes session.shutdown after the hooks return, so by condensation
//     time the authoritative full-session total is recoverable while
//     checkpoint metadata stays scoped to the token offset (TokenStart).
//  2. Accumulated per-checkpoint usage (state.CheckpointTokenUsage, reset at
//     every condensation). This is what carries out-of-band token counts
//     (e.g. Antigravity, whose transcript has no token data — SaveStep
//     accumulates the title-tee delta here). Deliberately NOT
//     state.TokenUsage: that is the session-cumulative total, which is never
//     reset at condensation and would double-count earlier turns on every
//     checkpoint after the first.
//     Known limitation (mid-turn commits): the out-of-band baseline only
//     re-snapshots at TurnStart, so a mid-turn commit condenses with zero
//     tokens and the whole turn's delta lands on the next condensation.
//     Totals across the turn remain correct; only per-checkpoint scoping is
//     coarse.
func resolveCondensedTokenUsage(ctx context.Context, ag agent.Agent, state *SessionState, sessionData *ExtractedSessionData) {
	// Backfill session state token usage from the freshly-extracted transcript.
	// Copilot CLI writes session.shutdown after the hooks return, so by condensation
	// time we can recover the authoritative full-session total from the transcript
	// while keeping checkpoint metadata scoped to the token offset (TokenStart). The
	// recompute drops SubagentTokens (subagentsDir=""); the helper preserves the
	// cumulative subagent total across the backfill so resetCheckpointWindow's
	// baseline does not regress to nil (finding 019f5ebf-a57e).
	applyBackfilledSessionTokenUsage(ctx, ag, state, sessionData.Transcript, sessionData.TokenUsage)

	if !HasTokenUsageData(sessionData.TokenUsage) && HasTokenUsageData(state.CheckpointTokenUsage) {
		// Whole-value fallback: accumulateTokenUsage already carries SubagentTokens.
		sessionData.TokenUsage = accumulateTokenUsage(nil, state.CheckpointTokenUsage)
	} else {
		// Refill only the subagent total the recompute dropped. Runs after
		// applyBackfilledSessionTokenUsage, which needs the usage without it.
		sessionData.TokenUsage = fillMissingSubagentTokensFrom(sessionData.TokenUsage, state.CheckpointTokenUsage)
	}
	// Child sessions' usage is credited outside both sources above, so it
	// is added exactly here; resetCheckpointWindow then rebaselines it.
	sessionData.TokenUsage = session.WithChildSessionTokens(sessionData.TokenUsage, state.PendingChildSessionTokens())
}

// SessionTokenUsage is the session's running total a checkpoint records, for
// token-ledger sessions; nil for the per-turn path, whose total is not one.
func SessionTokenUsage(state *SessionState) *agent.TokenUsage {
	if state == nil || !state.TokenLedger.IsActive() {
		return nil
	}
	return state.TotalTokenUsage()
}

// AttachTokenUsage returns the tokens `entire session attach` stores for a
// session's transcript and the transcript end position in the agent's offset
// units. With existing state it counts only what no checkpoint has counted yet
// (from TokenStart), falling back to the pending hook-reported usage the way
// condensation does; without state it counts the whole transcript. The caller
// records pos with ConsumeAttachTokenWindow once the checkpoint is written.
// While a turn runs, its subagents' tokens aren't in the pending usage yet
// (Stop records them), so they are read live as a mid-turn condensation does;
// that also moves state.TokenUsage's cumulative subagent total, which the
// caller must keep so the re-baseline covers what this checkpoint stored.
func AttachTokenUsage(ctx context.Context, ag agent.Agent, state *SessionState, transcript []byte, transcriptPath string) (*agent.TokenUsage, int) {
	if state != nil && transcriptPath != "" {
		// Read the transcript being attached; attach records it as the
		// session's path when it saves.
		state.TranscriptPath = transcriptPath
	}
	if ObserveTokenLedger(ctx, state) {
		usage := session.WithChildSessionTokens(state.TokenLedger.Pending(), state.PendingChildSessionTokens())
		return usage, countTranscriptItems(ag.Type(), string(transcript))
	}
	var usage *agent.TokenUsage
	if state == nil {
		usage = agent.CalculateTokenUsage(ctx, ag, transcript, 0, "")
	} else {
		usage = calculateLiveTranscriptTokenUsage(ctx, ag, transcript, state, transcriptPath)
	}
	if state != nil {
		if !HasTokenUsageData(usage) && HasTokenUsageData(state.CheckpointTokenUsage) {
			usage = accumulateTokenUsage(nil, state.CheckpointTokenUsage)
		} else {
			// The transcript recompute reads no subagent transcripts; take the
			// pending window's subagent total, as condensation does.
			usage = fillMissingSubagentTokensFrom(usage, state.CheckpointTokenUsage)
		}
		// As condensation does, store the credited child-session share; see
		// CompleteChildSessionTaskRecord for where its task record lands.
		usage = session.WithChildSessionTokens(usage, state.PendingChildSessionTokens())
	}
	return usage, countTranscriptItems(ag.Type(), string(transcript))
}

// ConsumeAttachTokenWindow marks the tokens an attach checkpoint stored as
// counted (a token ledger is marked by the caller, up to the reading attach
// stored): the token offset moves to pos and the pending window is reset, so
// the session's next checkpoint does not count them again. The displayed
// transcript window (CheckpointTranscriptStart) is left alone.
//
// Credited child-session usage (PendingChildSessionTokens) is consumed too,
// because AttachTokenUsage stored it, while that child's completed task record
// stays in state and its task.json lands in the session's next checkpoint.
// That checkpoint lists the task without its tokens; nothing is counted twice.
func ConsumeAttachTokenWindow(state *SessionState, pos int) {
	state.CheckpointTokenUsage = nil
	state.RebaselineSubagentTokens()
	state.SetTokenStart(pos)
}

// HasTokenUsageData reports whether usage, or its subagent usage, carries any counts.
func HasTokenUsageData(usage *agent.TokenUsage) bool {
	if usage == nil {
		return false
	}

	if usage.InputTokens > 0 || usage.CacheCreationTokens > 0 || usage.CacheReadTokens > 0 || usage.OutputTokens > 0 || usage.APICallCount > 0 {
		return true
	}

	return HasTokenUsageData(usage.SubagentTokens)
}

// fillMissingSubagentTokensFrom fills absent child coverage from this checkpoint
// window. Explicit completeness (including incomplete coverage) is authoritative.
func fillMissingSubagentTokensFrom(destination, source *agent.TokenUsage) *agent.TokenUsage {
	if destination == nil || destination.SubagentTokens != nil || destination.SubagentTokensComplete != nil {
		return destination
	}
	return replaceSubagentTokensFrom(destination, source)
}

// replaceSubagentTokensFrom replaces child coverage with the source snapshot.
// Session state needs cumulative coverage while checkpoint metadata keeps its
// window delta. Copying preserves both values when they share a pointer.
func replaceSubagentTokensFrom(destination, source *agent.TokenUsage) *agent.TokenUsage {
	if source == nil || (source.SubagentTokens == nil && source.SubagentTokensComplete == nil) {
		return destination
	}
	if destination == nil {
		destination = &agent.TokenUsage{}
	}
	filled := *destination
	filled.SubagentTokens = source.SubagentTokens
	filled.SubagentTokensComplete = nil
	if source.SubagentTokensComplete != nil {
		complete := *source.SubagentTokensComplete
		filled.SubagentTokensComplete = &complete
		if !complete {
			filled.SubagentTokens = nil
		}
	}
	return &filled
}

// applyBackfilledSessionTokenUsage overwrites state.TokenUsage with the
// transcript-recomputed session total (see sessionStateBackfillTokenUsage) when
// one is available, preserving the cumulative subagent total across the backfill.
//
// resetCheckpointWindow captures the next window's baseline from
// state.TokenUsage.SubagentTokens after CondenseSession returns, so letting the
// backfill drop it would make the baseline nil and the next checkpoint re-report
// the full cumulative subagent total. replaceSubagentTokensFrom therefore
// replaces the backfill's nested value from state without mutating checkpointUsage,
// which remains the checkpoint-scoped value written to metadata.
func applyBackfilledSessionTokenUsage(ctx context.Context, ag agent.Agent, state *SessionState, transcript []byte, checkpointUsage *agent.TokenUsage) {
	backfillUsage := sessionStateBackfillTokenUsage(ctx, ag, state.AgentType, transcript, checkpointUsage)
	if backfillUsage == nil {
		return
	}
	state.TokenUsage = replaceSubagentTokensFrom(backfillUsage, state.TokenUsage)
}

// sessionStateBackfillTokenUsage returns the best session-level token usage to
// persist in session state after condensation.
func sessionStateBackfillTokenUsage(ctx context.Context, ag agent.Agent, agentType types.AgentType, transcript []byte, checkpointUsage *agent.TokenUsage) *agent.TokenUsage {
	if agentType != agent.AgentTypeCopilotCLI {
		return nil
	}

	if len(transcript) > 0 {
		fullSessionUsage := agent.CalculateTokenUsage(ctx, ag, transcript, 0, "")
		if HasTokenUsageData(fullSessionUsage) {
			return fullSessionUsage
		}
		logging.Debug(ctx, "copilot-cli: full-session token read produced no data, falling back to checkpoint usage")
	}

	if HasTokenUsageData(checkpointUsage) {
		return checkpointUsage
	}

	return nil
}

// sessionStateBackfillModel extracts the LLM model from the transcript for
// agents that don't report it through hooks (e.g., Pi). Returns "" when the
// agent doesn't support model extraction, the transcript is empty, or no model
// can be determined. Errors are debug-logged because callers treat "" as "no
// model available".
func sessionStateBackfillModel(ctx context.Context, ag agent.Agent, transcript []byte) string {
	me, ok := agent.AsModelExtractor(ag)
	if !ok {
		return ""
	}
	model, err := me.ExtractModel(transcript)
	if err != nil {
		logging.Debug(ctx, "model backfill from transcript failed", slog.String("error", err.Error()))
		return ""
	}
	return model
}

// committedFilesExcludingMetadata returns committed files with CLI- and
// agent-managed paths filtered out. Files under `.entire/`, `.git/`, agent
// config directories (e.g. `.cursor/`, `.claude/`), and registered protected
// files (e.g. `opencode.json`) are created by `entire enable` or the agent
// integration itself, not by user-prompted work, so they should not appear in
// files_touched when this fallback fires for sessions with no FilesTouched.
func committedFilesExcludingMetadata(committedFiles map[string]struct{}) []string {
	protectedFiles := agent.AllProtectedFiles()
	result := make([]string, 0, len(committedFiles))
	for f := range committedFiles {
		if isProtectedPath(f) {
			continue
		}
		if slices.Contains(protectedFiles, f) {
			continue
		}
		result = append(result, f)
	}
	slices.Sort(result)
	return result
}

// condensationTranscript returns the transcript a condensation stores and the
// path it was read from: the agent's live transcript when it is readable and
// non-empty, else the sanitized copy the last Stop stored under
// .entire/metadata/<session>/ (storedTranscriptSize). The stored copy is how a
// transcript the agent has since moved, rotated away, or deleted still reaches
// the checkpoint; it is the only pre-commit copy Entire keeps. path is empty
// when the bytes came from the stored copy, so path-based readers (subagent
// transcripts, late-flush prompt extraction) do not misread it.
//
// For a session with a live transcript path that is still active, the
// transcript is prepared first (OpenCode creates it lazily via `opencode
// export`).
//
// Bytes the agent refuses (agent.TranscriptFormatChecker) are never returned.
// The hooks refuse such a file themselves; this covers a path or stored copy
// recorded before they did, and marks the session refused (refuseTranscript).
//
// storedRoot is the .entire root holding the stored copy (storedSessionRoot),
// resolved once per condensation; nil means there is none to read.
func condensationTranscript(ctx context.Context, ag agent.Agent, state *SessionState, storedRoot *os.Root) (data []byte, path string) {
	if state.TranscriptPath != "" {
		if state.Phase.IsActive() {
			prepareTranscriptIfNeeded(ctx, ag, state.TranscriptPath)
		}
		if transcriptPath, err := resolveTranscriptPath(state); err == nil {
			if live, readErr := agent.ReadTranscriptFile(transcriptPath); readErr == nil && len(live) > 0 {
				if !refuseTranscript(ctx, ag, state, live, transcriptPath) {
					return live, transcriptPath
				}
			}
		}
	}
	if storedRoot == nil {
		return nil, ""
	}
	stored := readStoredTranscriptIn(storedRoot, state.SessionID)
	if refuseTranscript(ctx, ag, state, stored, "") {
		return nil, ""
	}
	return stored, ""
}

// refuseTranscript reports whether data is not in ag's transcript format. If so
// it logs why and marks the session refused in state, dropping the recorded
// path; the agent's next hook naming a usable file ends that. path is where
// data was read from, "" for the stored copy.
func refuseTranscript(ctx context.Context, ag agent.Agent, state *SessionState, data []byte, path string) bool {
	err := agent.CheckTranscriptFormat(ag, data)
	if err == nil {
		return false
	}
	logging.Warn(logging.WithComponent(ctx, "checkpoint"), "refusing transcript in another format",
		slog.String("session_id", state.SessionID),
		slog.String("transcript_path", path),
		slog.String("reason", err.Error()))
	state.TranscriptPath, state.TranscriptRefused = "", true
	return true
}

// extractSessionData extracts what a condensation stores for a session: its
// transcript (condensationTranscript), prompts, files touched, token usage,
// and skill events.
//
// When no transcript is available at all, the outcome depends on whether that
// can be a transient race:
//   - No transcript path and nothing stored: empty data. The session never had
//     a transcript (e.g. Codex hooks with a null transcript_path), and the
//     skip gate in CondenseSession decides whether anything is left.
//   - A LateTranscriptWriter (e.g. agy) flushes its transcript only AFTER the
//     Stop hook, so a mid-turn commit legitimately condenses while it is still
//     an empty placeholder: degrade to a files/prompt-only checkpoint.
//     Erroring here would happen after prepare-commit-msg already stamped the
//     Entire-Checkpoint trailer, leaving the commit pointing at a checkpoint
//     that never gets written.
//   - A session with a recorded turn-end step (StepCount > 0) had a transcript
//     at that Stop, so it is not coming back: degrade likewise rather than lose
//     the step's files and prompts.
//   - An ended session (State.IsEnded) has no write still in flight, so a
//     missing transcript will not appear: degrade likewise. Erroring here made
//     the zombie sweep retry such a session at every session start until it
//     aged out.
//   - A refused transcript (State.TranscriptRefused) will not become readable:
//     degrade likewise.
//   - Anything else is treated as a transient race (the file exists but the
//     write has not landed): error, leaving session state untouched for the
//     next commit. That commit gets a new checkpoint ID, so this applies only
//     where no trailer depends on the write (see extractSessionDataFrom).
func (s *ManualCommitStrategy) extractSessionData(ctx context.Context, ag agent.Agent, state *SessionState) (*ExtractedSessionData, error) {
	return s.extractSessionDataFrom(ctx, ag, state, storedSessionRootOrNil(ctx, state), false)
}

// extractSessionDataFrom is extractSessionData with the stored-copy root
// already resolved (see condensationTranscript). stampedFor marks the session
// the agent-commit fast path stamped the trailer for (agentStampedFor): a
// missing transcript then degrades like the cases above, since erroring would
// leave the already-written trailer naming a checkpoint that never exists. A
// failed condensation does not retry into the same ID: the reservation is
// taken only after extraction succeeds.
func (s *ManualCommitStrategy) extractSessionDataFrom(ctx context.Context, ag agent.Agent, state *SessionState, storedRoot *os.Root, stampedFor bool) (*ExtractedSessionData, error) {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	transcript, transcriptPath := condensationTranscript(ctx, ag, state, storedRoot)

	if len(transcript) == 0 {
		_, lateWriter := agent.AsLateTranscriptWriter(ag)
		switch {
		case state.TranscriptPath == "" && !state.TranscriptRefused:
			logging.Debug(logCtx, "no transcript path and no stored transcript, returning empty session data",
				slog.String("session_id", state.SessionID),
				slog.String("agent_type", string(state.AgentType)),
			)
			return &ExtractedSessionData{FilesTouched: state.FilesTouched}, nil
		case state.TranscriptRefused || lateWriter || state.StepCount > 0 || state.IsEnded() || stampedFor:
			logging.Warn(logCtx, "transcript unavailable at condensation, degrading to files/prompt-only checkpoint",
				slog.String("session_id", state.SessionID),
				slog.Int("step_count", state.StepCount))
		default:
			return nil, errors.New("failed to extract session data from live transcript: live transcript is empty or unreadable")
		}
	}

	data := &ExtractedSessionData{}
	if len(transcript) > 0 {
		data.Transcript = transcript
		data.FullTranscriptLines = countTranscriptItems(state.AgentType, string(transcript))
	}

	promptSource := "filesystem prompt.txt"
	if storedRoot != nil {
		data.Prompts = readPromptsIn(storedRoot, state.SessionID)
	}
	// Late-flush fallback: re-extract from the transcript bytes being
	// checkpointed when prompt.txt is still empty (e.g. Antigravity writes the
	// transcript after the Stop hook).
	if len(data.Prompts) == 0 {
		promptSource = "transcript"
		data.Prompts = resolveCondensationPrompts(ctx, ag, data.Transcript, transcriptPath, state.CheckpointTranscriptStart)
	}
	logCondensationPrompts(ctx, state.SessionID, promptSource, len(data.Prompts), state.CheckpointTranscriptStart)

	// Resolve files touched: prefers hook-populated state, falls back to transcript extraction
	data.FilesTouched = s.resolveFilesTouched(ctx, state)

	// Calculate token usage from the token offset: everything no earlier
	// checkpoint counted, even when carry-forward widened the displayed window.
	// Skill events annotate the stored raw transcript, which is full-session, so
	// extract them from offset 0; consumers can filter by checkpoint_transcript_start
	// if they only render the checkpoint-scoped slice.
	if len(data.Transcript) > 0 {
		// The subagent transcripts are still readable here. Their total is
		// cumulative, so it is rescoped against the baseline captured after the
		// previous checkpoint before being stored.
		data.TokenUsage = calculateLiveTranscriptTokenUsage(ctx, ag, data.Transcript, state, transcriptPath)
		data.SkillEvents = agent.ExtractSkillEvents(ctx, ag, data.Transcript, 0)
	}

	return data, nil
}

// resolvePendingTranscriptOffset completes a turn-end advance of
// CheckpointTranscriptStart that HandleTurnEnd could not perform because a
// late-transcript agent (agent.LateTranscriptWriter) had not flushed its
// transcript by the Stop hook. TranscriptOffsetPending guarantees everything
// the flush eventually wrote is already-condensed content, and mid-turn
// (ACTIVE) such an agent's file cannot yet contain the current turn — so the
// flushed file end IS the correct start of the current checkpoint scope.
// Without this, prompt extraction and the scoped transcript for the current
// checkpoint would start inside the previous turn, attributing the previous
// turn's prompt to this checkpoint.
//
// The flag is consumed by every outcome EXCEPT the one it exists for: an
// ACTIVE session whose transcript still has not flushed, where the advance
// cannot be computed yet (GetTranscriptPosition fails, or returns a position
// no later than the stale offset). Clearing it there discarded the deferral on
// a second commit made inside the same unflushed window and reproduced the
// prompt shift the flag was added to prevent. Letting it survive is safe:
// condensation rewrites CheckpointTranscriptStart to the transcript end on
// success, so a flag that outlives a successful pass finds pos <= start on the
// next one and no-ops. Outside ACTIVE phase the file may already include the
// current turn's (uncondensed) content, so the advance is skipped and the flag
// IS consumed — the scope is bloated by the condensed tail this once, then
// self-heals. The capability checks consume it too: they can never come true
// for this agent, so a surviving flag would be re-read forever.
func resolvePendingTranscriptOffset(ctx context.Context, ag agent.Agent, state *SessionState) {
	if !state.TranscriptOffsetPending {
		return
	}
	if !state.Phase.IsActive() {
		state.TranscriptOffsetPending = false
		// Logged at the same level as the advance below, so the skip and the
		// advance are equally visible: this is where the checkpoint scope
		// silently keeps the previous turn's already-condensed tail, which
		// then shows up as duplicated content in a summary.
		logging.Info(ctx, "skipping deferred turn-end offset advance outside ACTIVE phase; this checkpoint's scope keeps the condensed tail",
			slog.String("session_id", state.SessionID),
			slog.String("phase", string(state.Phase)),
			slog.Int("offset", state.CheckpointTranscriptStart),
		)
		return
	}
	// Permanent for this agent: a flag left set would be re-read on every
	// condensation for the life of the session without ever resolving.
	if _, ok := agent.AsLateTranscriptWriter(ag); !ok {
		state.TranscriptOffsetPending = false
		return
	}
	analyzer, ok := agent.AsTranscriptAnalyzer(ag)
	if !ok {
		state.TranscriptOffsetPending = false
		return
	}
	// From here the flag SURVIVES a failure: the transcript simply has not
	// flushed yet, which is the state the deferral was recorded for, so the
	// next condensation must get the same chance rather than inherit a stale
	// offset pointing inside the previous, already-condensed turn.
	transcriptPath, err := resolveTranscriptPath(state)
	if err != nil {
		return
	}
	pos, posErr := analyzer.GetTranscriptPosition(transcriptPath)
	if posErr != nil || pos <= state.CheckpointTranscriptStart {
		logging.Info(ctx, "deferred turn-end offset advance still unresolved (transcript not flushed); keeping it pending",
			slog.String("session_id", state.SessionID),
			slog.Int("offset", state.CheckpointTranscriptStart),
		)
		return
	}
	logging.Info(ctx, "completing deferred turn-end offset advance before condensation",
		slog.String("session_id", state.SessionID),
		slog.Int("old_offset", state.CheckpointTranscriptStart),
		slog.Int("new_offset", pos),
	)
	state.AdvanceDisplayWindow(pos)
	state.TranscriptOffsetPending = false
}

// resolveCondensationPrompts is the last rung of the prompt ladder. It
// extracts from the transcript BYTES condensation is about to store, through
// agent.TranscriptPromptExtractor, so the recorded prompts always describe the
// stored transcript — including when that transcript came from the
// stored turn-end copy because the live path could not be read, which is exactly
// when a re-read of the path would find nothing and record no prompt while the
// checkpoint carried the full conversation. Agents without the bytes extractor
// keep the path-based fallback.
func resolveCondensationPrompts(ctx context.Context, ag agent.Agent, transcript []byte, transcriptPath string, offset int) []string {
	if len(transcript) > 0 {
		if extractor, ok := agent.AsTranscriptPromptExtractor(ag); ok {
			prompts, err := extractor.ExtractPromptsFromTranscript(transcript, offset)
			if err != nil {
				logging.Warn(ctx, "condensation prompt extraction from transcript bytes failed",
					slog.String("error", err.Error()))
			} else {
				return prompts
			}
		}
	}
	return resolvePromptsFromLateFlushedTranscript(ctx, ag, transcriptPath, offset)
}

// With "commit --amend -m", Git reports the same prepare-commit-msg source as
// a new commit. The agent can get a fresh checkpoint after its prompt was
// already consumed. Only post-commit can verify a message-only replacement.
func messageOnlyAmendPrompts(ctx context.Context, repo *git.Repository, store cpkg.PersistentStore, state *SessionState, next id.CheckpointID, writtenBy string) []string {
	prior := state.LastCheckpointID
	if !state.Phase.IsActive() || state.TurnID == "" || prior.IsEmpty() || prior == next {
		return nil
	}
	entries := headReflog(ctx)
	if len(entries) == 0 || reflogAction(entries[0].msg) != "commit (amend)" {
		return nil
	}
	change := entries[0]
	if change.newHash.String() != writtenBy || change.oldHash.String() != state.BaseCommit {
		return nil
	}
	old, err := repo.CommitObject(change.oldHash)
	if err != nil || old.NumParents() > 1 || !slices.Equal(LinkedCheckpoints(ctx, old.Message), []id.CheckpointID{prior}) {
		return nil
	}
	current, err := repo.CommitObject(change.newHash)
	if err != nil || current.TreeHash != old.TreeHash || !slices.Equal(current.ParentHashes, old.ParentHashes) ||
		!slices.Equal(LinkedCheckpoints(ctx, current.Message), []id.CheckpointID{next}) {
		return nil
	}
	deleted, err := cpkg.LoadDeletedCheckpoints(ctx)
	if err != nil || deleted.Contains(prior) {
		return nil
	}
	summary, err := store.Read(ctx, prior)
	if err != nil || summary == nil || len(summary.Sessions) != 1 || !slices.Contains(summary.WrittenByCommits, state.BaseCommit) {
		return nil
	}
	meta, prompts, err := store.ReadSessionMetadataAndPrompts(ctx, prior, 0)
	if err != nil || meta == nil || meta.CheckpointID != prior || meta.SessionID != state.SessionID ||
		meta.TurnID != state.TurnID || meta.Agent != state.AgentType {
		return nil
	}
	// A prior checkpoint can hold more than one prompt. Do not guess which
	// one belongs to this turn.
	saved := splitPromptContent(prompts)
	if len(saved) != 1 {
		return nil
	}
	return saved
}

// storedSessionPrompts returns the prompts sessionID already has in checkpointID,
// or nil when the checkpoint or session is not stored yet.
func storedSessionPrompts(ctx context.Context, store cpkg.PersistentStore, checkpointID id.CheckpointID, sessionID string) []string {
	warn := func(err error) {
		logging.Warn(logging.WithComponent(ctx, "checkpoint"), "cannot read the checkpoint being written; prompts it may have are not kept",
			slog.String("session_id", sessionID),
			slog.String("checkpoint_id", checkpointID.String()),
			slog.String("error", err.Error()))
	}
	index, meta, err := findCheckpointSession(ctx, store, checkpointID, sessionID)
	if err != nil {
		warn(err)
	}
	if meta == nil {
		return nil
	}
	prompts, err := store.ReadSessionPrompts(ctx, checkpointID, index)
	if err != nil {
		warn(err)
		return nil
	}
	return splitPromptContent(prompts)
}

// logCondensationPrompts records which rung of the prompt ladder supplied the
// checkpoint's prompts. Every rung fails silently by design (a missing file is
// "no prompts"), which made a checkpoint that carried a full transcript and no
// prompt undiagnosable after the fact; this is the breadcrumb that was missing.
func logCondensationPrompts(ctx context.Context, sessionID, source string, count, offset int) {
	if count == 0 {
		source = "none"
	}
	logging.Debug(logging.WithComponent(ctx, "checkpoint"), "condensation prompts resolved",
		slog.String("session_id", sessionID),
		slog.String("source", source),
		slog.Int("count", count),
		slog.Int("transcript_offset", offset),
	)
}

// resolvePromptsFromLateFlushedTranscript re-extracts user prompts directly
// from a populated transcript at condensation time. Agents like Antigravity
// write their transcript AFTER the Stop hook, so the TurnEnd prompt backfill
// (lifecycle.go) saw an empty transcript and prompt.txt is empty. By
// condensation the live transcript is populated. General — any PromptExtractor
// benefits; callers only invoke this when prompts are otherwise empty.
func resolvePromptsFromLateFlushedTranscript(ctx context.Context, ag agent.Agent, transcriptPath string, offset int) []string {
	if transcriptPath == "" {
		return nil
	}
	extractor, ok := agent.AsPromptExtractor(ag)
	if !ok {
		return nil
	}
	prompts, err := extractor.ExtractPrompts(transcriptPath, offset)
	if err != nil {
		logging.Warn(ctx, "condensation prompt extraction failed",
			slog.String("error", err.Error()))
		return nil
	}
	return prompts
}

func calculateLiveTranscriptTokenUsage(
	ctx context.Context,
	ag agent.Agent,
	transcript []byte,
	state *SessionState,
	transcriptPath string,
) *agent.TokenUsage {
	subagentsDir := liveSubagentsDir(ag, state, transcriptPath)
	usage := agent.CalculateTokenUsage(ctx, ag, transcript, state.TokenStart(), subagentsDir)
	if usage == nil || usage.SubagentTokens == nil {
		return usage
	}

	// Keep the cumulative value on session state so resetCheckpointWindow can
	// advance the baseline after this condensation. Only the returned checkpoint
	// value is scoped against the prior baseline.
	state.TokenUsage = replaceSubagentTokensFrom(state.TokenUsage, usage)
	scoped := *usage
	scoped.SubagentTokens = types.SubtractTokenUsage(usage.SubagentTokens, state.SubagentTokensBaseline)
	if !HasTokenUsageData(scoped.SubagentTokens) {
		// A zero delta is absence, not a checkpoint subagent total. Keeping an
		// all-zero pointer would both change the JSON shape and prevent the normal
		// SaveStep-computed window delta from filling this value later.
		scoped.SubagentTokens = nil
	}
	return &scoped
}

func liveSubagentsDir(ag agent.Agent, state *SessionState, transcriptPath string) string {
	if state.SessionID == "" || (state.CheckpointTokenUsage != nil && state.CheckpointTokenUsage.SubagentTokens != nil) {
		return ""
	}
	if _, ok := agent.AsSubagentAwareExtractor(ag); !ok {
		return ""
	}

	sessionDir := filepath.Dir(transcriptPath)
	subagentsDir := paths.SubagentsDir(sessionDir, state.SessionID)
	store, err := agent.OpenSessionStoreAt(ag, sessionDir)
	if err != nil {
		return ""
	}
	name, err := store.Name(subagentsDir)
	if err != nil || !store.IsDir(name) {
		// Preserve CalculateTokenUsage's cheap main-transcript-only path when no
		// real subagent directory exists. Refuse symlinked path components rather
		// than sending an agent or plugin to read through one.
		return ""
	}
	return subagentsDir
}

// countTranscriptItems counts lines (JSONL) or messages (JSON) in a transcript.
// For Claude Code and JSONL-based agents, this counts lines.
// For OpenCode (export JSON) and Gemini CLI (session JSON, from sessions
// still in the store when its support was removed), this counts messages.
// Returns 0 if the content is empty or malformed.
func countTranscriptItems(agentType types.AgentType, content string) int {
	if content == "" {
		return 0
	}

	// OpenCode uses export JSON format with {"info": {...}, "messages": [...]}
	if agentType == agent.AgentTypeOpenCode {
		session, err := opencode.ParseExportSession([]byte(content))
		if err == nil && session != nil {
			return len(session.Messages)
		}
		return 0
	}

	if agentType == agent.AgentTypeGemini {
		transcript, err := geminilegacy.ParseTranscript([]byte(content))
		if err == nil && transcript != nil {
			return len(transcript.Messages)
		}
		return 0
	}

	// Late-transcript agents (e.g. Antigravity) own their offset metric: the
	// value counted here lands in CheckpointTranscriptStart and is later fed
	// back to the agent's own readers (ExtractPrompts, GetTranscriptPosition)
	// as an offset, so writer and readers must agree on the counting rule.
	// Delegating via the capability keeps the metric in one place instead of
	// hand-syncing a copy across the package boundary.
	if ag, agErr := agent.GetByAgentType(agentType); agErr == nil {
		if lw, ok := agent.AsLateTranscriptWriter(ag); ok {
			return lw.CountTranscriptPosition([]byte(content))
		}
	}

	// Claude Code and other JSONL-based agents
	allLines := strings.Split(content, "\n")
	// Trim trailing empty lines (from final \n in JSONL)
	for len(allLines) > 0 && strings.TrimSpace(allLines[len(allLines)-1]) == "" {
		allLines = allLines[:len(allLines)-1]
	}
	return len(allLines)
}

// splitPromptContent splits prompt.txt content on the "\n\n---\n\n" separator.
// Returns nil if content is empty.
func splitPromptContent(content string) []string {
	if content == "" {
		return nil
	}
	parts := strings.Split(content, "\n\n---\n\n")
	var result []string
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// readPromptsFromFilesystem reads prompt.txt from the filesystem session metadata directory.
// This file is written at turn start and backfilled at turn end, providing prompt data
// even for mid-turn commits.
func readPromptsFromFilesystem(ctx context.Context, state *SessionState) []string {
	root := storedSessionRootOrNil(ctx, state)
	if root == nil {
		return nil
	}
	return readPromptsIn(root, state.SessionID)
}

// readPromptsIn is readPromptsFromFilesystem against an already-opened .entire
// root (storedSessionRoot for a condensation).
func readPromptsIn(root *os.Root, sessionID string) []string {
	name, err := storedSessionFileName(sessionID, paths.PromptFileName)
	if err != nil {
		return nil
	}
	data, err := entiredir.ReadFile(root, name)
	if err != nil || len(data) == 0 {
		return nil
	}
	return splitPromptContent(string(data))
}

// storedTranscriptFileNames are the names the turn-end transcript copy may
// have under .entire/metadata/<session>/, current spelling first: every staged
// file except the prompt.
var storedTranscriptFileNames = stagedSessionFiles[1:]

// resolveStoredTranscript finds the session's stored turn-end transcript: the
// sanitized copy every Stop writes to .entire/metadata/<session>/full.jsonl
// (see lifecycle.go), or the legacy full.log. ok is false when no regular file
// exists under either name, which is normal before the first Stop and after
// condensation released it.
func resolveStoredTranscript(ctx context.Context, state *SessionState) (root *os.Root, name string, info fs.FileInfo, ok bool) {
	root = storedSessionRootOrNil(ctx, state)
	if root == nil {
		return nil, "", nil, false
	}
	name, info, ok = resolveStoredTranscriptIn(root, state.SessionID)
	if !ok {
		return nil, "", nil, false
	}
	return root, name, info, true
}

// resolveStoredTranscriptIn is resolveStoredTranscript against an
// already-opened .entire root. Every component is Lstat'ed without following a
// symlink, so a symlinked metadata directory or transcript is not found.
func resolveStoredTranscriptIn(root *os.Root, sessionID string) (name string, info fs.FileInfo, ok bool) {
	for _, base := range storedTranscriptFileNames {
		candidate, err := storedSessionFileName(sessionID, base)
		if err != nil {
			return "", nil, false
		}
		stat, statErr := osroot.LstatNoSymlinks(root, candidate)
		if statErr == nil && stat.Mode().IsRegular() {
			return candidate, stat, true
		}
	}
	return "", nil, false
}

// storedTranscriptSize returns the size of the session's stored turn-end
// transcript (see resolveStoredTranscript).
//
// The size is in the coordinate CheckpointTranscriptSize is measured in —
// sanitized, not image-externalized (CondenseResult.TranscriptSizeBaseline) —
// which is what makes the growth comparison in sessionHasNewContent sound.
func storedTranscriptSize(ctx context.Context, state *SessionState) (size int64, ok bool) {
	_, _, info, ok := resolveStoredTranscript(ctx, state)
	if !ok {
		return 0, false
	}
	return info.Size(), true
}

// readStoredTranscript returns the session's stored turn-end transcript (see
// resolveStoredTranscript), or nil when there is none or it is empty.
func readStoredTranscript(ctx context.Context, state *SessionState) []byte {
	root := storedSessionRootOrNil(ctx, state)
	if root == nil {
		return nil
	}
	return readStoredTranscriptIn(root, state.SessionID)
}

// readStoredTranscriptIn is readStoredTranscript against an already-opened
// .entire root (storedSessionRoot for a condensation).
func readStoredTranscriptIn(root *os.Root, sessionID string) []byte {
	name, _, ok := resolveStoredTranscriptIn(root, sessionID)
	if !ok {
		return nil
	}
	data, err := entiredir.ReadFile(root, name)
	if err != nil || len(data) == 0 {
		return nil
	}
	return data
}

// sessionMetadataFileName returns one of a session's staged metadata files
// relative to the .entire root. Parameterized by filename because there are
// several (prompt.txt, full.jsonl, and the legacy full.log) and the prefix
// arithmetic should exist once.
func sessionMetadataFileName(sessionID, name string) string {
	return entiredir.MustName(paths.SessionMetadataDirFromSessionID(sessionID)) + "/" + name
}

// storedSessionFileName is sessionMetadataFileName for the stored-copy readers:
// it validates sessionID before the name is built, so an ID carrying a path
// separator or traversal cannot name a file outside the session's own metadata
// directory, and builds the name through entiredir.Name rather than joining
// strings.
func storedSessionFileName(sessionID, base string) (string, error) {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return "", fmt.Errorf("stored session file: %w", err)
	}
	return entiredir.Name(filepath.Join(paths.SessionMetadataDirFromSessionID(sessionID), base)) //nolint:wrapcheck // Name names the path
}

// storedSessionRoot returns the .entire root a condensation reads state's
// stored transcript and prompt copy from.
//
// The copy is written by the session's own turn-end hooks, so it lives in the
// session's home worktree. That is usually the current worktree, but the
// sweep and doctor condense sessions homed in other worktrees of the same
// repository, and reading the current worktree's .entire for those finds
// nothing — the checkpoint then loses its transcript when the agent's live
// file is gone. homeEntireRoot handles that case; anything it does not
// positively accept falls back to the current worktree, which is the
// behaviour before it existed.
//
// Every reader of the stored copy goes through it — condensation, the
// commit-time content gate, prompts and the pending preview — and the
// turn-end hooks write the copy through OpenSessionEntireDir, so a turn that
// ends in another worktree of the repository adds to the same copy rather
// than starting a second one there.
func storedSessionRoot(ctx context.Context, state *SessionState) (*os.Root, error) {
	home := state
	if state.InWorktreeView {
		// WorktreePath and WorktreeID name the committing worktree for the
		// view; the copy is still the home's.
		view := *state
		view.WorktreePath, view.WorktreeID = state.ViewHomePath, state.ViewHomeID
		home = &view
	}
	if root, _ := homeEntireRoot(ctx, home, entiredir.OpenAtForRead); root != nil {
		return root, nil
	}
	return entiredir.OpenForRead(ctx) //nolint:wrapcheck // callers treat any failure as "no stored copy"
}

// storedSessionRootOrNil is storedSessionRoot with a failure reported as nil:
// no .entire to read a stored copy from.
func storedSessionRootOrNil(ctx context.Context, state *SessionState) *os.Root {
	root, err := storedSessionRoot(ctx, state)
	if err != nil {
		return nil
	}
	return root
}

// homeEntireRoot opens the .entire directory of state's home worktree when,
// and only when, that home is confirmed (confirmedHome) and is not the
// current worktree. root is nil, and refused false, for a session with no
// recorded home and for a home that is the current worktree. root is nil and
// refused true when the home cannot be confirmed (a path git does not list for
// this repository, a relative path, a worktree git added at the home's path
// after moving or removing it) or its .entire is missing, a symlink, or
// otherwise fails paths.ValidateEntireDirAt. A refusal is never returned as an
// error, but it is logged at Warn naming the reason: the caller then uses the
// current worktree's copy instead, and a transcript-less or stale checkpoint
// should be explainable from the log. The common cases (no recorded path, or
// the current worktree is the home) return without logging or listing
// worktrees.
//
// The recorded path arrived as data, so it is never used as a root base. It
// only selects an entry from `git worktree list`, and the path git printed is
// what the root is opened on. A home moved by `git worktree move` before any
// hook could record its new path is found by its marker, so while it is
// confirmed the worktree git then added at its old path neither receives nor
// supplies the session's copy.
func homeEntireRoot(ctx context.Context, state *SessionState, open func(worktreeRoot string) (*os.Root, error)) (root *os.Root, refused bool) {
	recorded := state.WorktreePath
	if recorded == "" {
		return nil, false
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	refuse := func(reason string, attrs ...any) (*os.Root, bool) {
		logging.Warn(logCtx, "stored session copy: not using the session's home worktree; using the current worktree's copy instead",
			append([]any{slog.String("reason", reason), slog.String("recorded_worktree", recorded)}, attrs...)...)
		return nil, true
	}
	current, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return refuse("current worktree unresolved", slog.String("error", err.Error()))
	}
	// The current worktree is the home at its recorded path under the rule
	// confirmedHome applies there, or as the home moved here. A session
	// without a marker has only its path, and a fallback would land here
	// anyway. A worktree at a marked session's recorded path that its marker
	// and ID do not confirm may be one git added there after the home moved,
	// so that is left to confirmedHome.
	atRecorded := filepath.Clean(recorded) == filepath.Clean(current)
	if state.WorktreeID == "" || state.WorktreeIncarnation == "" {
		if atRecorded {
			return nil, false
		}
	} else if verdict := homeAt(ctx, state, current); verdict == homeMovedHere || (atRecorded && homeAtPath(state, current, verdict)) {
		return nil, false
	}
	registered, err := gitrepo.ListWorktreePaths(ctx, current)
	if err != nil {
		return refuse("git worktree list failed", slog.String("error", err.Error()))
	}
	home, proof := confirmedHome(ctx, state, registered)
	if proof == homeNotConfirmed {
		return refuse("session's home worktree could not be confirmed for this repository")
	}
	if paths.SameDir(home, current) {
		return nil, false
	}
	if err := paths.ValidateEntireDirAt(home); err != nil {
		return refuse("home worktree's .entire failed validation", slog.String("error", err.Error()))
	}
	root, err = open(home)
	if err != nil {
		return refuse("home worktree's .entire could not be opened", slog.String("error", err.Error()))
	}
	return root, false
}

// OpenSessionEntireDir opens, for writing, the .entire directory that holds
// sessionID's stored transcript and prompt copy: its confirmed home
// worktree's, under the same rules storedSessionRoot reads it by, else the
// current worktree's (a session with no state yet, or whose home can't be
// confirmed). A session resumed in another worktree of the repository
// therefore keeps one copy, in the place every reader looks, and while a moved
// home is confirmed a worktree git added at its old path receives none of it.
func OpenSessionEntireDir(ctx context.Context, sessionID string) (*os.Root, error) {
	state, err := LoadSessionState(ctx, sessionID)
	if err == nil && state != nil && state.WorktreePath != "" {
		root, refused := homeEntireRoot(ctx, state, entiredir.OpenAt)
		if root != nil {
			return root, nil
		}
		if refused {
			// The copy now starts over here, where readers of this session
			// won't look while its home is registered: say so.
			logging.Warn(logging.WithComponent(ctx, "checkpoint"), "session's home worktree .entire unavailable; storing its transcript and prompts in the current worktree",
				slog.String("session_id", sessionID),
				slog.String("home_worktree", state.WorktreePath))
		}
	}
	return entiredir.Open(ctx) //nolint:wrapcheck // callers name the directory
}

// stagedSessionFiles are the files Entire writes into
// .entire/metadata/<session>/ as a staging buffer for the checkpoint writer,
// and releases together once that buffer has been consumed. full.log is the
// legacy spelling of full.jsonl, written by older CLI versions and still read
// as a fallback elsewhere.
//
// The prompt comes first; the rest are the transcript names, current spelling
// first, which storedTranscriptFileNames reuses.
var stagedSessionFiles = []string{
	paths.PromptFileName,
	paths.TranscriptFileName,
	paths.TranscriptFileNameLegacy,
}

// clearStagedFilesIn releases a session's staged metadata files after
// its work has been condensed into a checkpoint and no carry-forward files
// remain. Best-effort throughout: a file left behind is overwritten or ignored
// rather than breaking the next turn.
//
// Prompt and transcript are released together because they are one operation
// under one condition, not two. The guard at the call site is shared for a real
// reason: if carry-forward files remain, BOTH must survive so the next
// condensation can read them, since nothing guarantees a Stop refreshes them
// first.
//
// These files are a staging buffer, not a store. The transcript is rewritten
// WHOLESALE from the agent's own transcript on every Stop (see the
// copy_transcript span in lifecycle.go), and its readers are condensation's
// fallback when the live transcript is unreadable (condensationTranscript),
// the growth check in sessionHasNewContent (storedTranscriptSize), and
// copyEntireMetadataDir (v1). So releasing them costs a continuing session
// nothing: the next Stop recreates them.
//
// Without this, nothing ever removed the transcript. It stayed in the worktree
// permanently after its content was already committed and pushed, growing to
// hundreds of MB across a few hundred sessions.
//
// The incremental redaction cache is unaffected: it lives in the git common dir
// and is keyed by prefix content hash, not by these paths' existence, so the
// next Stop still redacts incrementally rather than from scratch.
//
// The session's metadata directory itself is left in place — the next Stop
// writes into it.
//
// root is the .entire root the condensation read the stored copy from
// (storedSessionRoot, resolved once per condensation), which may be the
// session's own linked worktree rather than the committing one; releasing
// anywhere else would leave the consumed copy behind. Removal goes through that
// anchored root without following a symlinked metadata or session directory,
// never through an assembled path.
//
// Callers pass the root they resolved and the session's recorded worktree
// (for the log only). A nil root means the .entire the copy was read from could
// not be opened, so nothing is released; that is logged at Warn with where the
// copy lives, since it otherwise stays behind indefinitely.
func clearStagedFilesIn(ctx context.Context, root *os.Root, sessionID, worktreePath string) {
	if validation.ValidateSessionID(sessionID) != nil {
		return
	}
	if root == nil {
		where := worktreePath
		if where == "" {
			where = "the current worktree"
		}
		logging.Warn(logging.WithComponent(ctx, "checkpoint"), "stored session copy not released after condensation: its .entire could not be opened",
			slog.String("session_id", sessionID),
			slog.String("worktree", where),
			slog.String("metadata_dir", paths.SessionMetadataDirFromSessionID(sessionID)))
		return
	}
	// Open the session directory once and remove leaves from it. The obvious
	// osroot.RemoveNoSymlinks(root, <full path>) per file would re-resolve
	// .entire/metadata and the session directory on every call, three times over
	// on the PostCommit hook path.
	dir, closeDir, err := osroot.OpenDirNoSymlinks(root, entiredir.MustName(paths.SessionMetadataDirFromSessionID(sessionID)))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logging.Warn(logging.WithComponent(ctx, "checkpoint"), "stored session copy not released after condensation",
				slog.String("session_id", sessionID),
				slog.String("error", err.Error()))
		}
		return
	}
	defer closeDir()
	for _, name := range stagedSessionFiles {
		_ = osroot.Remove(dir, name) //nolint:errcheck // best-effort; absence is the normal case for the legacy name
	}
	// A condensed session may never see another Stop, so its interrupted
	// writes' temps are reaped here too, not only by the next turn end.
	removeStaleTempsIn(ctx, dir, sessionID)
}

// storedCopyRelease is what a successful commit-less condensation needs to
// release the stored copy it read: the resolved root and, for the log, the
// session's recorded worktree.
type storedCopyRelease struct {
	root         *os.Root
	worktreePath string
}

func ensureCondensationAttemptID(ctx context.Context, state *SessionState) (id.CheckpointID, bool, error) {
	if checkpointID := state.PendingCondensationID(); checkpointID != id.EmptyCheckpointID {
		return checkpointID, false, nil
	}
	checkpointID, err := GenerateCheckpointID(ctx)
	if err != nil {
		return id.EmptyCheckpointID, false, fmt.Errorf("generate checkpoint ID: %w", err)
	}
	state.BeginCondensationAttempt(checkpointID)
	return checkpointID, true, nil
}

// PrepareSessionEndCondensation reserves an ID for content-bearing ENDED
// sessions or marks empty ENDED sessions fully condensed. File-bearing sessions
// remain eligible for PostCommit.
func PrepareSessionEndCondensation(ctx context.Context, state *SessionState) error {
	if state.Phase != session.PhaseEnded || state.HasPendingFiles() {
		return nil
	}
	if !state.HasPendingWork() {
		state.FullyCondensed = true
		state.ClearCondensationAttempt()
		return nil
	}
	_, _, err := ensureCondensationAttemptID(ctx, state)
	return err
}

func reserveDoctorCondensationAttempt(ctx context.Context, state *SessionState) (id.CheckpointID, error) {
	checkpointID, created, err := ensureCondensationAttemptID(ctx, state)
	if err != nil {
		return id.EmptyCheckpointID, err
	}
	if created && state.Phase == session.PhaseEnded && !state.HasPendingFiles() {
		state.RequireCondensationRecovery()
	}
	return checkpointID, nil
}

// openSessionCondensationRepository uses the session's recorded worktree when
// it is still available. The state path only selects a worktree of this
// repository: the main worktree, a registered linked worktree, or an
// unregistered checkout sharing it through commondir. A removed, replaced, or
// unusable worktree falls back to the caller's repository. The common
// directory, not registration, establishes the repository's identity. The
// caller owns the returned repository.
func openSessionCondensationRepository(ctx context.Context, state *SessionState) (*git.Repository, error) {
	current, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve current worktree: %w", err)
	}
	if filepath.IsAbs(state.WorktreePath) && filepath.Clean(state.WorktreePath) != filepath.Clean(current) {
		currentMetadata, err := gitrepo.ResolveWorktreeMetadata(current)
		if err != nil {
			return nil, fmt.Errorf("resolve current repository metadata: %w", err)
		}
		// The metadata resolver validates any linked-worktree registration the
		// Git directory claims. Compare the validated common directories
		// without spawning git under the lock.
		same, err := gitrepo.SameRepositoryAs(currentMetadata, state.WorktreePath)
		if err == nil && same {
			var repo *git.Repository
			repo, err = gitrepo.OpenPath(state.WorktreePath)
			if err == nil {
				return repo, nil
			}
		}
		// A home that exists but cannot be used falls back like a removed one;
		// failing here would leave the session's work pending on every retry.
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, gitrepo.ErrWorktreeMetadataNotFound) {
			logging.Warn(logging.WithComponent(ctx, "checkpoint"), "session's recorded worktree is unusable; condensing from the current worktree's repository",
				slog.String("session_id", state.SessionID),
				slog.String("recorded_worktree", state.WorktreePath),
				slog.String("error", err.Error()))
		}
	}
	return gitrepo.OpenPath(current) //nolint:wrapcheck // OpenPath provides repository context
}

// CondenseSessionByID condenses a session by its ID and cleans up.
// Sweep and doctor salvage pending work using the session's recorded branch,
// not the caller's HEAD (nor a later checkout in the session's worktree).
func (s *ManualCommitStrategy) CondenseSessionByID(ctx context.Context, sessionID string) error {
	logCtx := logging.WithComponent(ctx, "condense-by-id")

	// Records of worktrees removed since the session's last turn end are
	// pruned first: no commit can carry those files, and salvaging them would
	// fold them into this checkpoint.
	if hookRoot, rootErr := paths.WorktreeRoot(ctx); rootErr == nil {
		PruneRemovedWorktrees(ctx, sessionID, hookRoot)
	}

	var checkpointID id.CheckpointID
	reserveErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
		var reserveErr error
		checkpointID, reserveErr = reserveDoctorCondensationAttempt(ctx, state)
		return reserveErr
	})
	if errors.Is(reserveErr, ErrStateNotFound) {
		return fmt.Errorf("session not found: %s", sessionID)
	}
	if reserveErr != nil {
		return fmt.Errorf("failed to reserve checkpoint ID: %w", reserveErr)
	}

	var cleared bool
	var newSkillEvents []agent.SkillEvent
	// release is set once a condensation succeeded, with the root its stored
	// copy was read from (nil when that .entire could not be opened) and the
	// session's recorded worktree; the copy is released after the state is
	// saved.
	var release *storedCopyRelease
	mutErr := MutateSessionStateOnSaved(ctx, sessionID, func(state *SessionState) error {
		if state.PendingCondensationID() != checkpointID {
			return ErrMutationSkip
		}

		// A session with nothing pending (no turn-end step, no files, no task
		// records) has nothing to condense; record-bearing sessions must
		// materialize their records, not be cleared.
		if !state.HasPendingWork() {
			// A state with a checkpoint history is kept, so the session's
			// next checkpoint still follows its last one rather than
			// recording itself as the first; only the reservation goes.
			if len(state.CheckpointIDs) > 0 {
				logging.Info(logCtx, "no pending work for session, keeping its checkpoint history",
					slog.String("session_id", sessionID),
				)
				state.ClearCondensationAttempt()
				if state.Phase == session.PhaseEnded {
					state.FullyCondensed = true
				}
				return nil
			}
			logging.Info(logCtx, "no pending work for session, clearing state only",
				slog.String("session_id", sessionID),
			)
			// Clear while still holding this session's gate (we're inside
			// the locked mutation closure), not after releasing it: a
			// concurrent, properly-locked write (e.g. a PostToolUse hook
			// for this same session) landing in an unlocked gap between
			// this decision and the actual delete would otherwise be
			// silently destroyed. See clearSessionState's doc comment.
			//
			// This is the ONLY correct way to clear from inside a frame, and
			// it works only because of the ErrMutationSkip below: the delete
			// sticks because the frame does not save. The gate alone would
			// not be enough -- a saving frame writes the state back out and
			// the clear vanishes, which is why the exported
			// ClearSessionState refuses to run reentrantly rather than
			// appearing to succeed.
			if clearErr := s.clearSessionStateLocked(ctx, sessionID); clearErr != nil {
				return fmt.Errorf("failed to clear session state: %w", clearErr)
			}
			cleared = true
			return ErrMutationSkip
		}

		repo, err := openSessionCondensationRepository(ctx, state)
		if err != nil {
			return fmt.Errorf("failed to open repository: %w", err)
		}
		defer repo.Close()

		// Resolve the stored copy's root once: the condensation reads it, and
		// a successful one releases it from the same root.
		storedRoot := storedSessionRootOrNil(ctx, state)
		// This checkpoint is the last record of the session's pending files,
		// which are cleared below: include those pending in other worktrees,
		// not only the home's.
		homeFiles := state.FilesTouched
		state.FilesTouched = state.PendingFiles()
		result, err := s.CondenseSession(ctx, repo, checkpointID, state, nil, condenseOpts{
			reconcileInterrupted: true,
			storedRoot:           storedRoot,
			recordedBranch:       &state.Branch,
		})
		state.FilesTouched = homeFiles
		if err != nil {
			return fmt.Errorf("failed to condense session: %w", err)
		}
		newSkillEvents = result.NewSkillEvents

		if result.Skipped {
			logging.Info(logCtx, "session condensation skipped (no transcript or files), marking fully condensed",
				slog.String("session_id", sessionID),
			)
			state.FullyCondensed = true
			state.ClearCondensationAttempt()
			return nil
		}

		logging.Info(logCtx, "session condensed by ID",
			slog.String("session_id", sessionID),
			slog.String("checkpoint_id", result.CheckpointID.String()),
			slog.Int("checkpoints_condensed", result.CheckpointsCount),
		)

		resetCheckpointWindow(state)
		state.AdvanceCheckpointWindow(result.TotalTranscriptLines)
		state.CheckpointTranscriptSize = result.TranscriptSizeBaseline
		state.LastCheckpointID = result.CheckpointID
		// An ENDED session stays ENDED and is marked FullyCondensed, as
		// CondenseAndMarkFullyCondensed leaves it: commits skip only that
		// pair, and only leaving ENDED clears EndedAt and FullyCondensed
		// (ActionClearEndedAt). A session in any other phase becomes IDLE
		// without FullyCondensed, which no turn start would clear.
		if state.Phase == session.PhaseEnded {
			state.FullyCondensed = true
		} else {
			state.Phase = session.PhaseIdle
		}
		// No commit carries this checkpoint, so the files it recorded will
		// never be linked by one either. Clearing them leaves nothing pending:
		// the sweep and doctor stop nominating the session, `checkpoint list
		// --pending` stops previewing it, and a resumed turn starts a fresh
		// window.
		state.FilesTouched = nil
		state.TouchedFileHashes = nil
		state.OtherWorktrees = nil
		release = &storedCopyRelease{root: storedRoot, worktreePath: state.WorktreePath}
		return nil
	}, func() {
		// Skill telemetry only. commitCondensedEmitter.emit is deliberately NOT
		// called here: its payload is commit-scoped (files_committed counts a
		// commit's files, and prior_ai_history's git-log probe uses --skip=1 to
		// exclude the commit just made). This path condenses without a commit —
		// doctor repairing an uncondensed session — so those fields would be
		// meaningless and --skip=1 would exclude an unrelated HEAD. See
		// newCommitCondensedSignal.
		EmitSkillInvocationTelemetry(ctx, newSkillEvents)
	})
	if errors.Is(mutErr, ErrStateNotFound) {
		return fmt.Errorf("session not found: %s", sessionID)
	}
	if mutErr != nil {
		return mutErr
	}

	// Nothing is left pending, so release the staged prompt.txt and full.jsonl
	// as the commit path does once every file is committed; otherwise they stay
	// in the worktree indefinitely. Only after the state is saved, so a failed
	// save leaves the copy for the retry. The next Stop recreates them.
	if release != nil {
		clearStagedFilesIn(ctx, release.root, sessionID, release.worktreePath)
	}

	if cleared {
		// Already cleared inside the locked mutation closure above -- see
		// its comment for why this must not happen a second time (or
		// outside the lock).
		logging.Debug(logCtx, "condense by ID cleared a session with no pending work",
			slog.String("session_id", sessionID))
	}
	return nil
}

// prepareEagerCondensation decides whether an ENDED session's leftover work
// can be condensed now: files waiting for a user commit belong to PostCommit's
// carry-forward path, and a session with no pending work is simply marked
// fully condensed.
func prepareEagerCondensation(state *SessionState) (shouldCondense bool, err error) {
	if state.HasPendingFiles() {
		return false, ErrMutationSkip
	}
	if !state.HasPendingWork() {
		state.FullyCondensed = true
		state.ClearCondensationAttempt()
		return false, nil
	}
	return true, nil
}

// CondenseAndMarkFullyCondensed condenses an ENDED session and marks it
// FullyCondensed in one operation. Used by the session stop hook to eagerly
// clean up sessions so PostCommit doesn't have to process them.
//
// This does NOT call CondenseSessionByID because that method calls
// clearSessionState when there is no pending work (deletes the state file
// entirely). Instead, we inline the condensation logic with ENDED-appropriate
// behavior.
//
// Fail-open: if condensation fails, the session remains eligible for a later
// retry with the same reserved checkpoint ID.
func (s *ManualCommitStrategy) CondenseAndMarkFullyCondensed(ctx context.Context, sessionID string) error {
	logCtx := logging.WithComponent(ctx, "checkpoint")

	repo, err := OpenRepository(ctx)
	if err != nil {
		logging.Warn(logCtx, "eager condense: failed to open repository",
			slog.String("session_id", sessionID),
			slog.String("error", err.Error()),
		)
		return nil
	}
	defer repo.Close()

	var checkpointID id.CheckpointID
	reservedState, loadErr := s.loadSessionState(ctx, sessionID)
	if loadErr != nil {
		logging.Warn(logCtx, "eager condense: failed to load reserved checkpoint ID",
			slog.String("session_id", sessionID),
			slog.String("error", loadErr.Error()),
		)
		return nil
	}
	if reservedState == nil {
		return nil
	}
	// Files waiting for a commit belong to PostCommit; a fully condensed
	// session proceeds only for work that arrived after its condensation.
	if reservedState.HasPendingFiles() || (reservedState.FullyCondensed && !reservedState.HasPendingWork()) {
		return nil
	}
	checkpointID = reservedState.PendingCondensationID()
	shouldCondense := checkpointID != id.EmptyCheckpointID
	if !shouldCondense {
		reserveErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
			var preflightErr error
			shouldCondense, preflightErr = prepareEagerCondensation(state)
			if preflightErr != nil || !shouldCondense {
				return preflightErr
			}
			checkpointID, _, preflightErr = ensureCondensationAttemptID(logCtx, state)
			return preflightErr
		})
		if errors.Is(reserveErr, ErrStateNotFound) || errors.Is(reserveErr, ErrMutationSkip) {
			return nil
		}
		if reserveErr != nil {
			logging.Warn(logCtx, "eager condense: failed to reserve checkpoint ID",
				slog.String("session_id", sessionID),
				slog.String("error", reserveErr.Error()),
			)
			return nil
		}
	}
	if !shouldCondense {
		return nil
	}

	var newSkillEvents []agent.SkillEvent
	mutErr := MutateSessionStateOnSaved(ctx, sessionID, func(state *SessionState) error {
		var preflightErr error
		shouldCondense, preflightErr = prepareEagerCondensation(state)
		if preflightErr != nil || !shouldCondense {
			return preflightErr
		}

		checkpointID = state.PendingCondensationID()
		if checkpointID == id.EmptyCheckpointID {
			return ErrMutationSkip
		}

		result, condErr := s.CondenseSession(ctx, repo, checkpointID, state, nil, condenseOpts{reconcileInterrupted: true})
		if condErr != nil {
			logging.Warn(logCtx, "eager condense on session stop failed, doctor will retry",
				slog.String("session_id", sessionID),
				slog.String("error", condErr.Error()),
			)
			return ErrMutationSkip // fail-open
		}
		newSkillEvents = result.NewSkillEvents

		if result.Skipped {
			logging.Info(logCtx, "eager condense skipped (no transcript or files), marking fully condensed",
				slog.String("session_id", sessionID),
			)
			state.FullyCondensed = true
			state.ClearCondensationAttempt()
			return nil
		}

		resetCheckpointWindow(state)
		state.AdvanceCheckpointWindow(result.TotalTranscriptLines)
		state.LastCheckpointID = result.CheckpointID
		state.FullyCondensed = true
		// Phase stays ENDED — do NOT set to IDLE

		logging.Info(logCtx, "eager condense on session stop succeeded",
			slog.String("session_id", sessionID),
			slog.String("checkpoint_id", result.CheckpointID.String()),
		)
		return nil
	}, func() {
		// Skill telemetry only — same reason as CondenseSessionByID: this
		// condenses the work left over after the last commit, so there is no
		// commit for the commit-condensed signal to describe.
		EmitSkillInvocationTelemetry(ctx, newSkillEvents)
	})
	if errors.Is(mutErr, ErrStateNotFound) {
		return nil
	}
	if mutErr != nil {
		return fmt.Errorf("failed to save session state: %w", mutErr)
	}
	return nil
}
