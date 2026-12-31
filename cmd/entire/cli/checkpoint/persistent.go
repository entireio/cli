package checkpoint

import (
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
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/agent/grok"
	"github.com/entireio/cli/cmd/entire/cli/agent/pi"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
	transcriptcompact "github.com/entireio/cli/cmd/entire/cli/transcript/compact"
	"github.com/entireio/cli/cmd/entire/cli/transcript/imageextract"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/cmd/entire/cli/vercelconfig"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
	"github.com/entireio/cli/perf"
	"github.com/entireio/cli/redact"
	transcriptlib "github.com/entireio/cli/transcript"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/utils/binary"
)

// errStopIteration is used to stop commit iteration early in GetCheckpointAuthor.
var errStopIteration = errors.New("stop iteration")

// chunkTranscript is an indirection over agent.ChunkTranscript so tests can
// count or intercept chunking calls (e.g., to verify the short-circuit avoids
// re-chunking identical content). Production code paths always use the
// unwrapped function.
var chunkTranscript = agent.ChunkTranscript

// writeSession writes a committed checkpoint to the entire/checkpoints/v1 branch.
// Checkpoints are stored at sharded paths: <id[:2]>/<id[2:]>/
//
// Subagent task records (opts.Tasks) are written under tasks/<tool-use-id>/ —
// see writeTaskRecordEntries.
func (s *GitStore) writeSession(ctx context.Context, opts WriteOptions) error {
	// Parity with this store's backfill writers and with the git-refs store: a
	// canceled ctx means stop doing work, and creating a checkpoint is the most
	// expensive write there is. Nothing below here observes cancellation
	// (ensureSessionsBranch, tree building and CreateCommit all ignore ctx), so
	// without this a bulk writer that ignores cancellation keeps minting
	// checkpoints after Ctrl-C.
	if err := ctx.Err(); err != nil {
		return err //nolint:wrapcheck // Propagating context cancellation
	}
	// Validate identifiers to prevent path traversal and malformed data
	if opts.CheckpointID.IsEmpty() {
		return errors.New("invalid checkpoint options: checkpoint ID is required")
	}
	if err := validation.ValidateSessionID(opts.SessionID); err != nil {
		return fmt.Errorf("invalid checkpoint options: %w", err)
	}

	// Ensure sessions branch exists
	if err := s.ensureSessionsBranch(ctx); err != nil {
		return fmt.Errorf("failed to ensure sessions branch: %w", err)
	}

	return s.updatePrimaryRef(ctx, func(parentHash, rootTreeHash plumbing.Hash) (plumbing.Hash, error) {
		// Build the checkpoint subtree from the fresh branch tip on every retry,
		// then splice it back into that same root tree.
		existing, err := s.subtreeObjAt(rootTreeHash, opts.CheckpointID.Path())
		if err != nil {
			return plumbing.ZeroHash, err
		}
		checkpointSubtree, err := s.applySessionWrite(ctx, opts, existing, opts.CheckpointID.Path()+"/")
		if err != nil {
			return plumbing.ZeroHash, err
		}

		newTreeHash, err := s.spliceCheckpointSubtree(rootTreeHash, opts.CheckpointID, checkpointSubtree)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		newTreeHash, err = s.maybeMergeVercelConfig(ctx, newTreeHash)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		commitMsg := s.buildCommitMessage(opts)
		return CreateCommit(ctx, s.repo, newTreeHash, parentHash, commitMsg, opts.AuthorName, opts.AuthorEmail)
	})
}

// subtreeObjAt returns the tree object for one checkpoint's subtree within a root
// tree, or (nil, nil) when the root or the checkpoint path does not exist yet.
// path is the in-tree checkpoint path (e.g. "a3/b2c4d5e6f7"); pass "" to return
// the root tree itself (the per-checkpoint-ref layout, where the whole tree is
// the checkpoint subtree).
func (s *treeWriter) subtreeObjAt(rootTreeHash plumbing.Hash, path string) (*object.Tree, error) {
	if rootTreeHash == plumbing.ZeroHash {
		return nil, nil //nolint:nilnil // absent checkpoint (no tree yet), not an error
	}
	rootTree, err := s.repo.TreeObject(rootTreeHash)
	if err != nil {
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			return nil, nil //nolint:nilnil // tree doesn't exist yet, not an error
		}
		return nil, fmt.Errorf("failed to read root tree %s: %w", rootTreeHash, err)
	}
	if path == "" {
		return rootTree, nil
	}
	subtree, err := rootTree.Tree(path)
	if err != nil {
		return nil, nil //nolint:nilnil,nilerr // checkpoint doesn't exist yet, not an error
	}
	return subtree, nil
}

// checkpointSubtreePath joins a checkpoint-relative git tree path from a base and
// trailing segments using path.Join. Git tree paths are always "/"-separated, so
// this uses the stdlib path package (never path/filepath, which would emit "\" on
// Windows and corrupt tree keys). path.Join cleans separators, so base may be ""
// (per-checkpoint-ref root), a clean dir ("a3/b2.../0"), or a trailing-slash dir
// ("a3/b2.../"): checkpointSubtreePath("", "0", "metadata.json") == "0/metadata.json"
// and checkpointSubtreePath("a3/b2.../", "0", "metadata.json") == "a3/b2.../0/metadata.json".
// Callers therefore need not maintain the trailing-slash invariant by hand.
func checkpointSubtreePath(base string, segs ...string) string {
	if len(segs) == 0 {
		// path.Join with no segments would clean a "" base to "." — an invalid
		// git tree key. At the ref root the correct key is ""; for a non-empty
		// base, clean it to keep the trailing-slash-stripping behavior.
		if base == "" {
			return ""
		}
		return path.Clean(base)
	}
	return path.Join(append([]string{base}, segs...)...)
}

// flattenExisting flattens a checkpoint's current subtree into a path->entry map
// keyed under basePath, so the per-checkpoint write helpers (which build paths as
// basePath+"<n>/<file>") see the existing files. basePath is "" for the
// per-checkpoint-ref layout or "<shard>/<id>/" for the v1 branch layout. A nil
// subtree (new checkpoint) yields an empty map.
func (s *treeWriter) flattenExisting(existing *object.Tree, basePath string) (map[string]object.TreeEntry, error) {
	entries := make(map[string]object.TreeEntry)
	if existing == nil {
		return entries, nil
	}
	if err := FlattenTree(s.repo, existing, strings.TrimSuffix(basePath, "/"), entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// buildCheckpointSubtree builds the checkpoint subtree object from entries keyed
// under basePath, stripping the prefix so the subtree is rooted at the checkpoint
// directory. With basePath "" the entries are already root-relative.
func (s *treeWriter) buildCheckpointSubtree(ctx context.Context, entries map[string]object.TreeEntry, basePath string) (plumbing.Hash, error) {
	relEntries := entries
	if basePath != "" {
		relEntries = make(map[string]object.TreeEntry, len(entries))
		for path, entry := range entries {
			relPath := strings.TrimPrefix(path, basePath)
			if relPath == path {
				continue // Entry doesn't have the expected prefix
			}
			relEntries[relPath] = entry
		}
	}
	subtree, err := BuildTreeFromEntries(ctx, s.repo, relEntries)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to build checkpoint subtree: %w", err)
	}
	return subtree, nil
}

// spliceCheckpointSubtree installs a prebuilt checkpoint subtree at the shard
// location in the v1 root tree using O(depth) tree surgery, returning the new
// root tree hash. The v1 branch always shards on the first two ID characters.
func (s *GitStore) spliceCheckpointSubtree(rootTreeHash plumbing.Hash, checkpointID id.CheckpointID, checkpointSubtree plumbing.Hash) (plumbing.Hash, error) {
	shardPrefix := string(checkpointID[:2])
	shardSuffix := string(checkpointID[2:])
	return UpdateSubtree(s.repo, rootTreeHash, []string{shardPrefix}, []object.TreeEntry{
		{Name: shardSuffix, Mode: filemode.Dir, Hash: checkpointSubtree},
	}, UpdateSubtreeOptions{MergeMode: MergeKeepExisting})
}

// applySessionWrite applies a Session write to a checkpoint's current subtree
// and returns the new checkpoint subtree hash. It is backing-independent: the
// v1-branch store passes the sharded basePath and the per-checkpoint-ref
// store passes "".
func (s *treeWriter) applySessionWrite(ctx context.Context, opts WriteOptions, existing *object.Tree, basePath string) (plumbing.Hash, error) {
	entries, err := s.flattenExisting(existing, basePath)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	if err := s.writeTaskRecordEntries(opts.Tasks, basePath, entries); err != nil {
		return plumbing.ZeroHash, err
	}

	if err := s.writeStandardCheckpointEntries(ctx, opts, basePath, entries); err != nil {
		return plumbing.ZeroHash, err
	}

	return s.buildCheckpointSubtree(ctx, entries, basePath)
}

// applyTasksBackfill adds tasks to the checkpoint's current subtree, leaving
// every session file as stored, and returns the new subtree hash. Returns
// ErrCheckpointNotFound when the checkpoint has no root summary.
func (s *treeWriter) applyTasksBackfill(ctx context.Context, existing *object.Tree, basePath string, tasks []TaskPayload) (plumbing.Hash, error) {
	entries, err := s.flattenExisting(existing, basePath)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, exists := entries[checkpointSubtreePath(basePath, paths.MetadataFileName)]; !exists {
		return plumbing.ZeroHash, ErrCheckpointNotFound
	}
	if err := s.writeTaskRecordEntries(tasks, basePath, entries); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.buildCheckpointSubtree(ctx, entries, basePath)
}

// applySummaryBackfill rewrites the latest session's summary on the checkpoint's
// current subtree, returning the new subtree hash and that session's ID (for the
// commit message). Returns ErrCheckpointNotFound when the checkpoint has no root
// summary.
func (s *treeWriter) applySummaryBackfill(ctx context.Context, existing *object.Tree, basePath string, summary *Summary) (plumbing.Hash, string, error) {
	entries, err := s.flattenExisting(existing, basePath)
	if err != nil {
		return plumbing.ZeroHash, "", err
	}

	rootMetadataPath := checkpointSubtreePath(basePath, paths.MetadataFileName)
	entry, exists := entries[rootMetadataPath]
	if !exists {
		return plumbing.ZeroHash, "", ErrCheckpointNotFound
	}

	checkpointSummary, err := s.readSummaryFromBlob(entry.Hash)
	if err != nil {
		return plumbing.ZeroHash, "", fmt.Errorf("failed to read checkpoint summary: %w", err)
	}

	latestFolder, err := sessionFolder(checkpointSummary, len(checkpointSummary.Sessions)-1)
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	sessionMetadataPath := checkpointSubtreePath(basePath, latestFolder, paths.MetadataFileName)
	sessionEntry, exists := entries[sessionMetadataPath]
	if !exists {
		return plumbing.ZeroHash, "", fmt.Errorf("session metadata not found at %s", sessionMetadataPath)
	}

	existingMetadata, err := s.readMetadataFromBlob(sessionEntry.Hash)
	if err != nil {
		return plumbing.ZeroHash, "", fmt.Errorf("failed to read session metadata: %w", err)
	}

	existingMetadata.Summary = RedactSummary(summary)

	metadataJSON, err := jsonutil.MarshalIndentWithNewline(existingMetadata, "", "  ")
	if err != nil {
		return plumbing.ZeroHash, "", fmt.Errorf("failed to marshal metadata: %w", err)
	}
	metadataHash, err := CreateBlobFromContent(s.repo, metadataJSON)
	if err != nil {
		return plumbing.ZeroHash, "", fmt.Errorf("failed to create metadata blob: %w", err)
	}
	entries[sessionMetadataPath] = object.TreeEntry{
		Name: sessionMetadataPath,
		Mode: filemode.Regular,
		Hash: metadataHash,
	}

	subtree, err := s.buildCheckpointSubtree(ctx, entries, basePath)
	if err != nil {
		return plumbing.ZeroHash, "", err
	}
	return subtree, existingMetadata.SessionID, nil
}

// openForBackfill reads an existing checkpoint's files, root summary and session
// folders. Returns ErrCheckpointNotFound when it has no sessions yet.
func (s *treeWriter) openForBackfill(existing *object.Tree, basePath string) (map[string]object.TreeEntry, *CheckpointSummary, []string, error) {
	entries, err := s.flattenExisting(existing, basePath)
	if err != nil {
		return nil, nil, nil, err
	}
	entry, exists := entries[checkpointSubtreePath(basePath, paths.MetadataFileName)]
	if !exists {
		return nil, nil, nil, ErrCheckpointNotFound
	}
	summary, err := s.readSummaryFromBlob(entry.Hash)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read checkpoint summary: %w", err)
	}
	if len(summary.Sessions) == 0 {
		return nil, nil, nil, ErrCheckpointNotFound
	}
	folders, err := requireSessionFolders(summary)
	if err != nil {
		return nil, nil, nil, err
	}
	return entries, summary, folders, nil
}

// applyTranscriptBackfill replaces a session's transcript, prompts, and skill
// events on the checkpoint's current subtree, returning the new subtree hash.
// Returns ErrCheckpointNotFound when the checkpoint has no sessions yet.
func (s *treeWriter) applyTranscriptBackfill(ctx context.Context, opts UpdateOptions, existing *object.Tree, basePath string) (plumbing.Hash, error) {
	entries, checkpointSummary, folders, err := s.openForBackfill(existing, basePath)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	rootMetadataPath := checkpointSubtreePath(basePath, paths.MetadataFileName)
	sessionIndex, sessionMeta := s.findBackfillSession(ctx, opts, basePath, folders, entries)
	sessionDir := checkpointSubtreePath(basePath, folders[sessionIndex])

	// Replace transcript (full replace, not append).
	// Transcript is pre-redacted by the caller (enforced by RedactedBytes type).
	summaryChanged := false
	if opts.Transcript.Len() > 0 {
		agentType := opts.Agent
		startLine := 0
		if sessionMeta != nil {
			startLine = sessionMeta.GetTranscriptStart()
			if agentType == "" {
				agentType = sessionMeta.Agent
			}
		}
		rewrote, err := s.replaceTranscript(ctx, opts.Transcript, agentType, startLine, opts.PrecomputedBlobs, sessionDir, entries)
		if err != nil {
			return plumbing.ZeroHash, fmt.Errorf("failed to replace transcript: %w", err)
		}

		// Only touch assets and the root pointers when the transcript was actually
		// rewritten. If replaceTranscript short-circuited (identical content), the
		// stored transcript, compact, and assets are all unchanged and already
		// consistent — clearing/rewriting assets here would strip the blobs a
		// still-present placeholder depends on, leaving a dangling placeholder.
		if rewrote {
			// Keep the externalized image assets consistent with the replaced
			// transcript: write the new set (clearing any stale ones), so a finalize
			// that re-externalizes matches its placeholders and one that produces an
			// inline transcript leaves no orphaned blobs.
			manifestPath, err := s.writeAssetsForBackfill(opts, sessionDir, entries)
			if err != nil {
				return plumbing.ZeroHash, fmt.Errorf("failed to write assets: %w", err)
			}

			// Keep the root metadata.json compact_transcript and assets_manifest
			// pointers consistent with the finalized tree. replaceTranscript may have
			// written transcript.jsonl that the initial write lacked (e.g. compaction
			// was skipped then and succeeds now), so re-derive both pointers from the
			// tree and rewrite the root summary once when either changed.
			compactPath := ""
			if _, ok := entries[checkpointSubtreePath(sessionDir, paths.CompactTranscriptFileName)]; ok {
				compactPath = "/" + checkpointSubtreePath(sessionDir, paths.CompactTranscriptFileName)
			}
			sess := &checkpointSummary.Sessions[sessionIndex]
			if sess.CompactTranscript != compactPath || sess.AssetsManifest != manifestPath {
				sess.CompactTranscript = compactPath
				sess.AssetsManifest = manifestPath
				summaryChanged = true
			}
		}

		// The counts follow the stored transcript. Identical bytes keep the
		// counts already recorded when this write does not know its own.
		if counts := opts.Transcript.Counts(); rewrote || counts != nil {
			if err := s.updateSessionMetadata(sessionDir, entries, func(metadata *Metadata) {
				metadata.Redaction = counts
			}); err != nil {
				return plumbing.ZeroHash, fmt.Errorf("failed to update redaction counts: %w", err)
			}
			// An unreadable sibling session leaves the total unknown rather
			// than failing the finalize.
			_, _, _, redaction, aggErr := s.reaggregateFromEntries(basePath, folders, entries)
			if aggErr != nil {
				logging.Debug(ctx, "backfillTranscript: cannot total redaction counts",
					slog.String("checkpoint_id", string(opts.CheckpointID)),
					slog.String("error", aggErr.Error()))
				redaction = nil
			}
			checkpointSummary.Redaction = redaction
			summaryChanged = true
		}
	}
	if summaryChanged {
		if err := s.replaceSummary(checkpointSummary, rootMetadataPath, entries); err != nil {
			return plumbing.ZeroHash, err
		}
	}

	// Replace prompts with regex-only-redacted content.
	if len(opts.Prompts) > 0 {
		promptContent := RedactedJoinedPrompts(opts.Prompts)
		blobHash, err := CreateBlobFromContent(s.repo, []byte(promptContent))
		if err != nil {
			return plumbing.ZeroHash, fmt.Errorf("failed to create prompt blob: %w", err)
		}
		promptPath := checkpointSubtreePath(sessionDir, paths.PromptFileName)
		entries[promptPath] = object.TreeEntry{
			Name: promptPath,
			Mode: filemode.Regular,
			Hash: blobHash,
		}
	}

	if len(opts.SkillEvents) > 0 {
		if err := s.replaceSkillEvents(opts.SkillEvents, sessionDir, entries); err != nil {
			return plumbing.ZeroHash, fmt.Errorf("failed to replace skill events: %w", err)
		}
	}

	return s.buildCheckpointSubtree(ctx, entries, basePath)
}

// replaceSummary rewrites the checkpoint's root metadata.json.
func (s *treeWriter) replaceSummary(summary *CheckpointSummary, rootMetadataPath string, entries map[string]object.TreeEntry) error {
	summaryJSON, err := jsonutil.MarshalIndentWithNewline(summary, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal checkpoint summary: %w", err)
	}
	summaryHash, err := CreateBlobFromContent(s.repo, summaryJSON)
	if err != nil {
		return fmt.Errorf("failed to create checkpoint summary blob: %w", err)
	}
	entries[rootMetadataPath] = object.TreeEntry{
		Name: rootMetadataPath,
		Mode: filemode.Regular,
		Hash: summaryHash,
	}
	return nil
}

// applyLateUsage adds usage to one session and the checkpoint's total, returning
// the new subtree hash.
func (s *treeWriter) applyLateUsage(ctx context.Context, existing *object.Tree, basePath string, req SessionLateUsage) (plumbing.Hash, error) {
	entries, summary, folders, err := s.openForBackfill(existing, basePath)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	index, meta := s.findBackfillSession(ctx, UpdateOptions{CheckpointID: req.CheckpointID, SessionID: req.SessionID}, basePath, folders, entries)
	if meta == nil || meta.SessionID != req.SessionID {
		return plumbing.ZeroHash, fmt.Errorf("checkpoint %s has no session %s to add token usage to", req.CheckpointID, req.SessionID)
	}
	if err := s.updateSessionMetadata(checkpointSubtreePath(basePath, folders[index]), entries, func(metadata *Metadata) {
		AddLateUsage(metadata, req)
	}); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to add token usage: %w", err)
	}
	_, _, tokenUsage, _, err := s.reaggregateFromEntries(basePath, folders, entries)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to total token usage: %w", err)
	}
	summary.TokenUsage = tokenUsage
	if err := s.replaceSummary(summary, checkpointSubtreePath(basePath, paths.MetadataFileName), entries); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.buildCheckpointSubtree(ctx, entries, basePath)
}

// AddLateUsage applies a SessionLateUsage to its session's metadata.
func AddLateUsage(metadata *Metadata, req SessionLateUsage) {
	if req.SessionTotal != nil && reflect.DeepEqual(metadata.SessionTokenUsage, req.SessionTotal) {
		return
	}
	metadata.TokenUsage = types.AddTokenUsage(metadata.TokenUsage, req.Usage)
	metadata.SessionTokenUsage = req.SessionTotal
}

// findBackfillSession returns the position of the session with opts.SessionID
// among folders (sessions[] order) and its metadata. When no session matches it
// falls back to the latest, whose metadata may be nil.
func (s *treeWriter) findBackfillSession(ctx context.Context, opts UpdateOptions, basePath string, folders []string, entries map[string]object.TreeEntry) (int, *Metadata) {
	for i, folder := range folders {
		metaPath := checkpointSubtreePath(basePath, folder, paths.MetadataFileName)
		if metaEntry, metaExists := entries[metaPath]; metaExists {
			meta, metaErr := s.readMetadataFromBlob(metaEntry.Hash)
			if metaErr == nil && meta.SessionID == opts.SessionID {
				return i, meta
			}
		}
	}
	// Fall back to latest session; log so mismatches are diagnosable.
	latest := len(folders) - 1
	logging.Debug(ctx, "backfillTranscript: session ID not found, falling back to latest",
		slog.String("session_id", opts.SessionID),
		slog.String("checkpoint_id", string(opts.CheckpointID)),
		slog.Int("fallback_index", latest),
	)
	var latestMeta *Metadata
	metaPath := checkpointSubtreePath(basePath, folders[latest], paths.MetadataFileName)
	if metaEntry, metaExists := entries[metaPath]; metaExists {
		latestMeta, _ = s.readMetadataFromBlob(metaEntry.Hash) //nolint:errcheck // best-effort; nil meta means start 0
	}
	return latest, latestMeta
}

// writeTaskRecordEntries materializes each of tasks into
// tasks/<tool-use-id>/{agent-<agent-id>.jsonl, task.json} inside the
// checkpoint tree at basePath. Iterates unconditionally — an empty Tasks
// slice (every session before subagent-work durability landed, and every
// session with no subagent work) is a no-op — replacing the old
// opts.IsTask/opts.ToolUseID single-task-per-checkpoint route, which no
// producer ever set (#2058's "dead writer": the whole path was unreachable).
// Transcript content is expected pre-redacted by the caller (the condensation
// materializer runs the same sanitize -> externalize -> redact pipeline the
// session transcript gets), so this writer does not redact it again. The one
// thing it does redact is task.json's free-text task_description, which the
// record carries verbatim — see writeTaskRecordEntry.
func (s *treeWriter) writeTaskRecordEntries(tasks []TaskPayload, basePath string, entries map[string]object.TreeEntry) error {
	for _, task := range tasks {
		if err := validation.ValidateToolUseID(task.ToolUseID); err != nil {
			return fmt.Errorf("invalid task payload: %w", err)
		}
		if err := validation.ValidateAgentID(task.AgentID); err != nil {
			return fmt.Errorf("invalid task payload: %w", err)
		}
		if err := s.writeTaskRecordEntry(task, basePath, entries); err != nil {
			return err
		}
	}
	return nil
}

// writeTaskRecordEntry writes one TaskPayload's agent-<agent-id>.jsonl (when
// its transcript is available) and task.json into entries.
func (s *treeWriter) writeTaskRecordEntry(task TaskPayload, basePath string, entries map[string]object.TreeEntry) error {
	taskDir := checkpointSubtreePath(basePath, taskRecordsDirName, task.ToolUseID)

	if task.Transcript.Len() > 0 {
		agentBlobHash, err := CreateBlobFromContent(s.repo, task.Transcript.Bytes())
		if err != nil {
			return fmt.Errorf("failed to create task transcript blob: %w", err)
		}
		agentPath := checkpointSubtreePath(taskDir, taskTranscriptFileName(task.AgentID))
		entries[agentPath] = object.TreeEntry{
			Name: agentPath,
			Mode: filemode.Regular,
			Hash: agentBlobHash,
		}
	}

	// The description is the agent's free text for the Task call (it can carry
	// whatever the prompt carried), and task.json is pushed with the checkpoint,
	// so it goes through the same redactor as the summary fields — see
	// RedactSummary. The transcript beside it arrives pre-redacted.
	metadata := TaskRecord{
		ToolUseID:                   task.ToolUseID,
		AgentID:                     task.AgentID,
		SubagentType:                task.SubagentType,
		TaskDescription:             redact.String(task.TaskDescription),
		Files:                       task.Files,
		TokenUsage:                  task.TokenUsage,
		StartedAt:                   task.StartedAt,
		CompletedAt:                 task.CompletedAt,
		TranscriptUnavailableReason: task.TranscriptUnavailableReason,
	}
	metadataJSON, err := jsonutil.MarshalIndentWithNewline(metadata, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal task metadata: %w", err)
	}
	blobHash, err := CreateBlobFromContent(s.repo, metadataJSON)
	if err != nil {
		return fmt.Errorf("failed to create task metadata blob: %w", err)
	}
	taskFile := checkpointSubtreePath(taskDir, taskRecordFileName)
	entries[taskFile] = object.TreeEntry{
		Name: taskFile,
		Mode: filemode.Regular,
		Hash: blobHash,
	}
	return nil
}

// checkpointLsTreeCommand returns the `git ls-tree` invocation that shows
// checkpointID's tree: its ref in the refs store (empty basePath), or its
// sharded directory on the v1 branch. In the refs store it names the ref that
// holds the checkpoint, which after a rename to the lowercase shard is not
// RefName.
func (s *treeWriter) checkpointLsTreeCommand(checkpointID id.CheckpointID, basePath string) string {
	if basePath == "" {
		if refName, err := RefName(checkpointID); err == nil {
			if s.repo != nil {
				if stored, _, err := StoredRef(s.repo, nil, refName); err == nil {
					refName = stored
				}
			}
			return "git ls-tree " + refName.String()
		}
	}
	return fmt.Sprintf("git ls-tree %s %s/", paths.MetadataBranchName, checkpointID.Path())
}

// writeStandardCheckpointEntries writes session files to numbered subdirectories and
// maintains a CheckpointSummary at the root level with aggregated statistics.
//
// Structure:
//
//	basePath/
//	├── metadata.json         # CheckpointSummary (aggregated stats)
//	├── 1/                    # First session
//	│   ├── metadata.json     # Metadata (session-specific)
//	│   ├── full.jsonl        # Raw agent transcript (CLI resume/explain)
//	│   ├── transcript.jsonl  # Compact transcript scoped to this checkpoint (pushed; not yet referenced by metadata.json)
//	│   ├── prompt.txt
//	│   └── content_hash.txt
//	├── 2/                    # Second session
//	└── ...
func (s *treeWriter) writeStandardCheckpointEntries(ctx context.Context, opts WriteOptions, basePath string, entries map[string]object.TreeEntry) error {
	// Read existing summary to get current session count
	var existingSummary *CheckpointSummary
	metadataPath := checkpointSubtreePath(basePath, paths.MetadataFileName)
	if entry, exists := entries[metadataPath]; exists {
		existing, err := s.readSummaryFromBlob(entry.Hash)
		if err == nil {
			existingSummary = existing
		} else {
			logging.Debug(ctx, "writeStandardCheckpointEntries: readSummaryFromBlob failed",
				slog.String("metadata_path", metadataPath),
				slog.String("error", err.Error()))
		}
	}

	// Determine session slot: reuse the existing one if session ID matches, otherwise append
	sessionIndex, folder, err := s.findSessionSlot(ctx, basePath, existingSummary, entries, opts.SessionID)
	if err != nil {
		return err
	}
	sessionDir := checkpointSubtreePath(basePath, folder)

	// Refuse if the target folder already holds metadata for a DIFFERENT
	// session ID. findSessionSlot reuses a folder only for a matching ID and
	// appends to a folder that does not exist yet, so this happens only when
	// existingSummary is nil (fresh write) but the tree holds session data: a
	// corruption / stale-summary shape. Writing through it would overwrite data
	// we don't know about. Bail instead of silently clobbering.
	//
	// We read and capture BEFORE writeSessionToSubdirectory clears the subtree,
	// otherwise we'd only ever see our own write.
	if entry, exists := entries[checkpointSubtreePath(sessionDir, paths.MetadataFileName)]; exists {
		if existingMeta, readErr := s.readMetadataFromBlob(entry.Hash); readErr == nil && existingMeta.SessionID != opts.SessionID {
			logging.Error(ctx, "refusing checkpoint write: session folder holds a different sessionID",
				slog.String("checkpoint_id", opts.CheckpointID.String()),
				slog.Int("session_index", sessionIndex),
				slog.String("session_folder", folder),
				slog.String("existing_session_id", existingMeta.SessionID),
				slog.String("write_session_id", opts.SessionID),
				slog.Bool("existing_summary_nil", existingSummary == nil))
			return fmt.Errorf(
				"refusing to overwrite session %d (folder %s) of checkpoint %s: existing session ID %q differs from write session ID %q. The checkpoint tree is inconsistent (the folder belongs to a different session than this write claims). No automated repair exists for this shape — please report it along with the output of `%s`",
				sessionIndex, folder, opts.CheckpointID, existingMeta.SessionID, opts.SessionID, s.checkpointLsTreeCommand(opts.CheckpointID, basePath),
			)
		}
	}

	// Write session files to the session's subdirectory
	sessionFilePaths, err := s.writeSessionToSubdirectory(ctx, opts, sessionDir, entries)
	if err != nil {
		return err
	}

	// Copy additional metadata files from directory if specified (to session subdirectory)
	if opts.MetadataDir != "" {
		if err := s.copyEntireMetadataDir(ctx, opts.MetadataDir, sessionDir, entries); err != nil {
			return fmt.Errorf("failed to copy metadata directory: %w", err)
		}
	}

	// Build the sessions array
	var sessions []SessionFilePaths
	if existingSummary != nil {
		sessions = make([]SessionFilePaths, max(len(existingSummary.Sessions), sessionIndex+1))
		copy(sessions, existingSummary.Sessions)
	} else {
		sessions = make([]SessionFilePaths, 1)
	}
	sessions[sessionIndex] = sessionFilePaths

	// Update root metadata.json with CheckpointSummary
	return s.writeCheckpointSummary(opts, basePath, entries, sessions)
}

// writeSessionToSubdirectory writes a single session's files to a numbered subdirectory.
// Returns the absolute file paths from the git tree root for the sessions map.
func (s *treeWriter) writeSessionToSubdirectory(ctx context.Context, opts WriteOptions, sessionDir string, entries map[string]object.TreeEntry) (SessionFilePaths, error) {
	filePaths := SessionFilePaths{}

	// An overwrite of an existing session slot keeps the line attribution an
	// older CLI recorded for it (opaque, never recomputed); see
	// Metadata.LegacyInitialAttribution.
	// It also keeps a recorded previous checkpoint: the session's checkpoint
	// list can only have grown since, so its last entry no longer names what
	// came before this one.
	var legacyInitialAttribution, legacyPromptAttributions json.RawMessage
	previousCheckpointID := opts.PreviousCheckpointID
	if entry, ok := entries[checkpointSubtreePath(sessionDir, paths.MetadataFileName)]; ok {
		if existing, readErr := s.readMetadataFromBlob(entry.Hash); readErr == nil {
			legacyInitialAttribution = existing.LegacyInitialAttribution
			legacyPromptAttributions = existing.LegacyPromptAttributions
			previousCheckpointID = KeepPreviousCheckpointID(existing.PreviousCheckpointID, opts.PreviousCheckpointID)
		}
	}

	// Clear any existing entries under this session dir so stale files from a
	// previous write (e.g. prompt.txt) don't persist on overwrite. Match on the
	// dir plus "/" so a sibling session (e.g. "10") isn't caught by "1".
	for key := range entries {
		if strings.HasPrefix(key, sessionDir+"/") {
			delete(entries, key)
		}
	}

	// Write transcript. Transcript points at full.jsonl (CLI
	// resume/explain read it by filename); the compact transcript.jsonl,
	// when written, is also pushed and pointed at by CompactTranscript.
	wroteTranscript, compactTranscriptStart, redaction, err := s.writeTranscript(ctx, opts, sessionDir, entries)
	if err != nil {
		return filePaths, err
	}
	if wroteTranscript {
		filePaths.Transcript = "/" + checkpointSubtreePath(sessionDir, paths.TranscriptFileName)
		filePaths.ContentHash = "/" + checkpointSubtreePath(sessionDir, paths.ContentHashFileName)
		// Point at the compact transcript only when it was actually written
		// (best-effort), deriving from the tree entry so the path can't dangle.
		if _, ok := entries[checkpointSubtreePath(sessionDir, paths.CompactTranscriptFileName)]; ok {
			filePaths.CompactTranscript = "/" + checkpointSubtreePath(sessionDir, paths.CompactTranscriptFileName)
		}
	}

	// Write externalized image assets (raw binary blobs + manifest), when present.
	manifestPath, err := s.writeAssets(opts.Assets, sessionDir, entries)
	if err != nil {
		return filePaths, err
	}
	filePaths.AssetsManifest = manifestPath

	// Write prompts via the regex-only pipeline. OPF runs only in the
	// pre-push rewrite path (manual_commit_opf_rewrite.go).
	if len(opts.Prompts) > 0 {
		promptContent := RedactedJoinedPrompts(opts.Prompts)
		blobHash, err := CreateBlobFromContent(s.repo, []byte(promptContent))
		if err != nil {
			return filePaths, err
		}
		promptPath := checkpointSubtreePath(sessionDir, paths.PromptFileName)
		entries[promptPath] = object.TreeEntry{
			Name: promptPath,
			Mode: filemode.Regular,
			Hash: blobHash,
		}
		filePaths.Prompt = "/" + promptPath
	}

	// The write boundary dedupes as a last line of defense, but duplicates
	// reaching it mean an upstream producer skipped mergeFilesTouched — warn
	// so that producer can be found rather than silently masked.
	filesTouched := NormalizeFilesTouched(opts.FilesTouched)
	if len(filesTouched) < len(opts.FilesTouched) {
		logging.Warn(logging.WithComponent(ctx, "checkpoint"),
			"files_touched reached the write boundary with duplicates",
			slog.String("session_id", opts.SessionID),
			slog.Int("reported", len(opts.FilesTouched)),
			slog.Int("unique", len(filesTouched)),
		)
	}

	// Write session-level metadata.json (Metadata with all fields)
	sessionMetadata := Metadata{
		CheckpointID:                opts.CheckpointID,
		SessionID:                   opts.SessionID,
		Strategy:                    opts.Strategy,
		CreatedAt:                   checkpointCreatedAt(opts),
		Branch:                      opts.Branch,
		CommitSHA:                   opts.CommitSHA,
		CheckpointsCount:            opts.CheckpointsCount,
		SaveStepCount:               opts.SaveStepCount,
		FilesTouched:                filesTouched,
		Agent:                       opts.Agent,
		Model:                       opts.Model,
		TurnID:                      opts.TurnID,
		PreviousCheckpointID:        previousCheckpointID,
		CrossRepo:                   opts.CrossRepo,
		TranscriptIdentifierAtStart: opts.TranscriptIdentifierAtStart,
		CheckpointTranscriptStart:   opts.CheckpointTranscriptStart,
		TranscriptLinesAtStart:      opts.CheckpointTranscriptStart, //nolint:staticcheck // deliberate: written so older CLIs can still read the metadata
		CompactTranscriptStart:      compactTranscriptStart,
		TokenUsage:                  opts.TokenUsage,
		SessionTokenUsage:           opts.SessionTokenUsage,
		Redaction:                   redaction,
		SkillEventsVersion:          skillEventsVersion(opts.SkillEvents),
		SkillEvents:                 opts.SkillEvents,
		SessionMetrics:              opts.SessionMetrics,
		Summary:                     RedactSummary(opts.Summary),
		CLIVersion:                  versioninfo.Version,
		Kind:                        opts.Kind,
		ReviewSkills:                opts.ReviewSkills,
		ReviewPrompt:                redact.String(opts.ReviewPrompt),
		InvestigateRunID:            opts.InvestigateRunID,
		InvestigateTopic:            redact.String(opts.InvestigateTopic),
		LegacyInitialAttribution:    legacyInitialAttribution,
		LegacyPromptAttributions:    legacyPromptAttributions,
	}

	metadataJSON, err := jsonutil.MarshalIndentWithNewline(sessionMetadata, "", "  ")
	if err != nil {
		return filePaths, fmt.Errorf("failed to marshal session metadata: %w", err)
	}
	metadataHash, err := CreateBlobFromContent(s.repo, metadataJSON)
	if err != nil {
		return filePaths, err
	}
	sessionMetadataPath := checkpointSubtreePath(sessionDir, paths.MetadataFileName)
	entries[sessionMetadataPath] = object.TreeEntry{
		Name: sessionMetadataPath,
		Mode: filemode.Regular,
		Hash: metadataHash,
	}
	filePaths.Metadata = "/" + sessionMetadataPath

	return filePaths, nil
}

// writeCheckpointSummary writes the root-level CheckpointSummary with aggregated statistics.
// sessions is the complete sessions array (already built by the caller).
func (s *treeWriter) writeCheckpointSummary(opts WriteOptions, basePath string, entries map[string]object.TreeEntry, sessions []SessionFilePaths) error {
	folders, err := requireSessionFolders(&CheckpointSummary{Sessions: sessions})
	if err != nil {
		return err
	}
	checkpointsCount, filesTouched, tokenUsage, redaction, err := s.reaggregateFromEntries(basePath, folders, entries)
	if err != nil {
		return fmt.Errorf("failed to aggregate session stats: %w", err)
	}

	hasReview := opts.HasReview
	hasInvestigation := opts.HasInvestigation
	// imported is the umbrella flag: true when any session in this checkpoint
	// was imported (Kind == "imported"). Compared as a literal because the
	// session package imports checkpoint, so we can't reference its constant.
	imported := opts.Kind == "imported"
	commitSHA := opts.CommitSHA
	linkedCommits := opts.LinkedCommits
	writtenByCommits := unionCommitSHAs(nil, opts.WrittenByCommits)
	var legacyCombinedAttribution json.RawMessage
	rootMetadataPath := checkpointSubtreePath(basePath, paths.MetadataFileName)
	if entry, exists := entries[rootMetadataPath]; exists {
		existingSummary, readErr := s.readSummaryFromBlob(entry.Hash)
		if readErr == nil {
			// Opaque; see CheckpointSummary.LegacyCombinedAttribution.
			legacyCombinedAttribution = existingSummary.LegacyCombinedAttribution
			if !hasReview {
				hasReview = existingSummary.HasReview
			}
			if !hasInvestigation {
				hasInvestigation = existingSummary.HasInvestigation
			}
			if !imported {
				imported = existingSummary.Imported
			}
			// A later write to the same checkpoint (e.g. a review session
			// attached to it) carries no CommitSHA; the imported anchor
			// must survive that rewrite rather than be cleared.
			if commitSHA == "" {
				commitSHA = existingSummary.CommitSHA
			}
			linkedCommits = unionLinkedCommits(existingSummary.LinkedCommits, linkedCommits)
			// A later commit writing the same checkpoint (an amend that keeps
			// the trailer) adds itself; the earlier commits stay recorded.
			writtenByCommits = unionCommitSHAs(existingSummary.WrittenByCommits, opts.WrittenByCommits)
		}
	}

	summary := CheckpointSummary{
		CheckpointID:     opts.CheckpointID,
		CLIVersion:       versioninfo.Version,
		Strategy:         opts.Strategy,
		Branch:           opts.Branch,
		CommitSHA:        commitSHA,
		LinkedCommits:    linkedCommits,
		WrittenByCommits: writtenByCommits,
		CheckpointsCount: checkpointsCount,
		FilesTouched:     filesTouched,
		Sessions:         sessions,
		TokenUsage:       tokenUsage,
		Redaction:        redaction,
		HasReview:        hasReview,
		HasInvestigation: hasInvestigation,
		Imported:         imported,

		LegacyCombinedAttribution: legacyCombinedAttribution,
	}

	metadataJSON, err := jsonutil.MarshalIndentWithNewline(summary, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal checkpoint summary: %w", err)
	}
	metadataHash, err := CreateBlobFromContent(s.repo, metadataJSON)
	if err != nil {
		return err
	}
	entries[rootMetadataPath] = object.TreeEntry{
		Name: rootMetadataPath,
		Mode: filemode.Regular,
		Hash: metadataHash,
	}
	return nil
}

// findSessionSlot returns the position and folder of an existing session with
// the given ID, or the next position and a new folder if not found. This
// prevents duplicate session entries. Folders can have gaps (0, 2, 3), so
// existing ones come from sessions[], and a new session gets the folder after
// the highest numbered one in the tree rather than its position, which may
// already be taken.
func (s *treeWriter) findSessionSlot(ctx context.Context, basePath string, existingSummary *CheckpointSummary, entries map[string]object.TreeEntry, sessionID string) (int, string, error) {
	if existingSummary == nil {
		return 0, "0", nil
	}
	folders, err := requireSessionFolders(existingSummary)
	if err != nil {
		return 0, "", err
	}
	for i, folder := range folders {
		path := checkpointSubtreePath(basePath, folder, paths.MetadataFileName)
		entry, exists := entries[path]
		if !exists {
			continue
		}
		meta, err := s.readMetadataFromBlob(entry.Hash)
		if err != nil {
			logging.Warn(ctx, "failed to read session metadata during dedup check",
				slog.Int("session_index", i),
				slog.String("session_folder", folder),
				slog.String("session_id", sessionID),
				slog.String("error", err.Error()),
			)
			continue
		}
		if meta.SessionID == sessionID {
			return i, folder, nil
		}
	}
	return len(folders), nextSessionFolder(basePath, entries), nil
}

// nextSessionFolder names the folder after the highest numbered session folder
// under basePath, so an appended session never lands in an existing folder,
// including one that sessions[] does not list.
func nextSessionFolder(basePath string, entries map[string]object.TreeEntry) string {
	prefix := checkpointSubtreePath(basePath)
	if prefix != "" {
		prefix += "/"
	}
	next := 0
	for entryPath := range entries {
		rest, ok := strings.CutPrefix(entryPath, prefix)
		if !ok {
			continue
		}
		folder, _, isDir := strings.Cut(rest, "/")
		if !isDir {
			continue
		}
		if n, err := strconv.Atoi(folder); err == nil && n >= next && strconv.Itoa(n) == folder {
			next = n + 1
		}
	}
	return strconv.Itoa(next)
}

// requireSessionFolders resolves every sessions[] entry of summary to its
// folder, and fails on an entry whose metadata path names no folder. Writers
// use it because they must not guess: a guessed folder can hold another
// session. Readers use SessionFolders, which marks such an entry "" so the
// other sessions can still be read.
func requireSessionFolders(summary *CheckpointSummary) ([]string, error) {
	folders := make([]string, len(summary.Sessions))
	for i := range summary.Sessions {
		folder, err := sessionFolder(summary, i)
		if err != nil {
			return nil, err
		}
		folders[i] = folder
	}
	return folders, nil
}

// reaggregateFromEntries reads all session metadata from the entries map and
// reaggregates CheckpointsCount, FilesTouched, TokenUsage, and redaction
// counts.
//
// The redaction total is nil when a session stored a transcript without
// counts (an older CLI wrote it), since a partial sum would understate it. A
// session that stored no transcript has nothing to count and adds nothing.
func (s *treeWriter) reaggregateFromEntries(basePath string, folders []string, entries map[string]object.TreeEntry) (int, []string, *agent.TokenUsage, *redact.Counts, error) {
	var totalCount int
	var allFiles []string
	var totalTokens *agent.TokenUsage
	var totalRedaction *redact.Counts
	redactionKnown := true

	for i, folder := range folders {
		sessionDir := checkpointSubtreePath(basePath, folder)
		path := checkpointSubtreePath(sessionDir, paths.MetadataFileName)
		entry, exists := entries[path]
		if !exists {
			return 0, nil, nil, nil, fmt.Errorf("session %d metadata not found at %s", i, path)
		}
		meta, err := s.readMetadataFromBlob(entry.Hash)
		if err != nil {
			return 0, nil, nil, nil, fmt.Errorf("failed to read session %d metadata: %w", i, err)
		}
		totalCount += meta.CheckpointsCount
		allFiles = mergeFilesTouched(allFiles, meta.FilesTouched)
		totalTokens = types.AddTokenUsage(totalTokens, meta.TokenUsage)
		switch {
		case meta.Redaction == nil:
			if _, stored := entries[checkpointSubtreePath(sessionDir, paths.TranscriptFileName)]; stored {
				redactionKnown = false
			}
		case totalRedaction == nil:
			totalRedaction = meta.Redaction
		default:
			totalRedaction = totalRedaction.Add(meta.Redaction)
		}
	}
	if !redactionKnown {
		totalRedaction = nil
	}

	return totalCount, allFiles, totalTokens, totalRedaction, nil
}

func checkpointCreatedAt(opts WriteOptions) time.Time {
	if opts.CreatedAt.IsZero() {
		return time.Now().UTC()
	}
	return opts.CreatedAt.UTC()
}

func skillEventsVersion(events []agent.SkillEvent) int {
	if len(events) == 0 {
		return 0
	}
	return 1
}

// readJSONFromBlob reads JSON from a blob hash and decodes it to the given type.
func readJSONFromBlob[T any](repo *git.Repository, hash plumbing.Hash) (*T, error) {
	blob, err := repo.BlobObject(hash)
	if err != nil {
		return nil, fmt.Errorf("failed to get blob: %w", err)
	}

	reader, err := blob.Reader()
	if err != nil {
		return nil, fmt.Errorf("failed to get blob reader: %w", err)
	}
	defer reader.Close()

	var result T
	if err := json.NewDecoder(reader).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode: %w", err)
	}

	return &result, nil
}

// readSummaryFromBlob reads CheckpointSummary from a blob hash.
func (s *treeWriter) readSummaryFromBlob(hash plumbing.Hash) (*CheckpointSummary, error) {
	return readJSONFromBlob[CheckpointSummary](s.repo, hash)
}

// SanitizeTranscriptForAgentType strips what Entire must not keep from a transcript
// about to be stored (see agent.TranscriptSanitizer). It exists for callers that work
// from a types.AgentType rather than a live agent.Agent: the store itself, as a
// last-resort safety net, and `entire import`, which reads raw third-party rollouts
// and calls this before its own redaction pass so the sanitize-before-redact order
// holds there too.
//
// It dispatches on agent type explicitly rather than resolving via
// agent.GetByAgentType: the registry is populated by package init, so that lookup
// only succeeds when something else in the binary happens to import agent/codex, and
// when it doesn't, sanitization silently degrades to a no-op — reintroducing the bug
// this guards against with no signal. A compile-time dependency cannot fail that way.
func SanitizeTranscriptForAgentType(agentType types.AgentType, data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	switch agentType {
	case agent.AgentTypeCodex:
		return codex.SanitizePortableTranscript(data)
	case agent.AgentTypeClaudeCode:
		return claudecode.SanitizeStoredTranscript(data)
	case agent.AgentTypePi:
		return pi.SanitizeStoredTranscript(data)
	case agent.AgentTypeGrok:
		return grok.SanitizeStoredTranscript(data)
	}
	return data
}

// writeTranscript writes the transcript, compact transcript, and content hash
// to the checkpoint entries. The compact transcript.jsonl (the full compacted
// session) is written into the tree and pushed alongside full.jsonl. Returns
// (wrote, compactStart, redaction): wrote is true when a transcript was written
// (false when empty, nothing written); compactStart is the line offset of this
// checkpoint's slice within the compact transcript, to record as
// CompactTranscriptStart, or nil when no compact transcript was produced;
// redaction is what redacting the written transcript replaced, nil when unknown.
func (s *treeWriter) writeTranscript(ctx context.Context, opts WriteOptions, sessionDir string, entries map[string]object.TreeEntry) (bool, *int, *redact.Counts, error) {
	logCtx := logging.WithComponent(ctx, "checkpoint")
	transcriptBytes := opts.Transcript.Bytes()
	redaction := opts.Transcript.Counts()

	// TranscriptPath fallback: data read from disk is an untrusted source,
	// so we redact it here. The in-memory path (opts.Transcript) is already
	// pre-redacted by the caller — enforced by the RedactedBytes type.
	if len(transcriptBytes) == 0 && opts.TranscriptPath != "" {
		rawData, readErr := agent.ReadTranscriptFile(opts.TranscriptPath)
		if readErr != nil {
			// Non-fatal: transcript may not exist yet
			rawData = nil
		}
		if len(rawData) > 0 {
			// Sanitize BEFORE redacting, matching the pipeline order everywhere else:
			// redaction must not scan ciphertext that sanitization is about to
			// discard. This is the one path that reaches the store with raw bytes.
			redacted, redactErr := redact.JSONLBytes(DropImagesIfEnabled(ctx, SanitizeTranscriptForAgentType(opts.Agent, rawData)))
			if redactErr != nil {
				return false, nil, nil, fmt.Errorf("failed to redact transcript from file: %w", redactErr)
			}
			transcriptBytes, redaction = redacted.Bytes(), redacted.Counts()
		}
	}
	if len(transcriptBytes) == 0 {
		return false, nil, nil, nil
	}

	// Safety net for in-memory callers that reached the store without sanitizing
	// (notably `entire import`, which writes raw third-party rollouts). Idempotent,
	// so it is a no-op for the paths that already did it — including the fallback
	// above.
	transcriptBytes = SanitizeTranscriptForAgentType(opts.Agent, transcriptBytes)

	// Chunk the transcript if it's too large
	chunkStart := time.Now()
	chunkCtx, chunkTranscriptSpan := perf.Start(ctx, "chunk_transcript")
	chunks, err := agent.ChunkTranscript(chunkCtx, transcriptBytes, opts.Agent)
	if err != nil {
		chunkTranscriptSpan.RecordError(err)
		chunkTranscriptSpan.End()
		return false, nil, nil, fmt.Errorf("failed to chunk transcript: %w", err)
	}
	chunkTranscriptSpan.End()
	chunkDuration := time.Since(chunkStart)

	// Write chunk files
	blobStart := time.Now()
	blobCtx, writeTranscriptBlobsSpan := perf.Start(chunkCtx, "write_transcript_blobs")
	for i, chunk := range chunks {
		chunkPath := checkpointSubtreePath(sessionDir, agent.ChunkFileName(paths.TranscriptFileName, i))
		blobHash, err := CreateBlobFromContent(s.repo, chunk)
		if err != nil {
			writeTranscriptBlobsSpan.RecordError(err)
			writeTranscriptBlobsSpan.End()
			return false, nil, nil, err
		}
		entries[chunkPath] = object.TreeEntry{
			Name: chunkPath,
			Mode: filemode.Regular,
			Hash: blobHash,
		}
	}
	writeTranscriptBlobsSpan.End()
	blobDuration := time.Since(blobStart)

	// Content hash for deduplication (hash of full transcript)
	contentHashStart := time.Now()
	_, contentHashSpan := perf.Start(blobCtx, "write_transcript_content_hash")
	contentHash := fmt.Sprintf("sha256:%x", sha256.Sum256(transcriptBytes))
	hashBlob, err := CreateBlobFromContent(s.repo, []byte(contentHash))
	if err != nil {
		contentHashSpan.RecordError(err)
		contentHashSpan.End()
		return false, nil, nil, err
	}
	contentHashPath := checkpointSubtreePath(sessionDir, paths.ContentHashFileName)
	entries[contentHashPath] = object.TreeEntry{
		Name: contentHashPath,
		Mode: filemode.Regular,
		Hash: hashBlob,
	}
	contentHashSpan.End()

	// Write the full compact transcript (transcript.jsonl) into the tree so it
	// is pushed alongside full.jsonl. The metadata pointer (filePaths) stays on
	// full.jsonl, which the CLI read paths resolve by filename. compactStart is
	// the line offset of this checkpoint's slice within the full compact output,
	// recorded into session metadata so downstream readers can segment it.
	compactStart := s.writeCompactTranscript(logCtx, opts.Agent, opts.CheckpointTranscriptStart, transcriptBytes, sessionDir, entries)

	logging.Debug(logCtx, "write transcript timings",
		slog.String("session_id", opts.SessionID),
		slog.String("checkpoint_id", opts.CheckpointID.String()),
		slog.String("agent", string(opts.Agent)),
		slog.Int64("chunk_transcript_ms", chunkDuration.Milliseconds()),
		slog.Int64("write_transcript_blobs_ms", blobDuration.Milliseconds()),
		slog.Int64("write_transcript_content_hash_ms", time.Since(contentHashStart).Milliseconds()),
		slog.Int("transcript_bytes", len(transcriptBytes)),
		slog.Int("chunk_count", len(chunks)),
	)
	return true, compactStart, redaction, nil
}

// compactAgentName resolves the agent slug used in compact transcript lines
// (e.g. "claude-code"). Falls back to the raw agent type string when the
// agent type is not registered.
func compactAgentName(agentType types.AgentType) string {
	if ag, err := agent.GetByAgentType(agentType); err == nil {
		return string(ag.Name())
	}
	return string(agentType)
}

// writeCompactTranscript converts the pre-redacted full transcript into the
// compact transcript.jsonl format and records it under sessionDir in the tree.
// The whole session is compacted (so each checkpoint is self-contained); the
// returned offset is the line in the compact output at which this checkpoint's
// data begins (derived from startLine), to be stored as
// Metadata.CompactTranscriptStart so readers can segment the slice.
//
// Best-effort: the compact transcript is derived data, so failures are logged
// and never fail the checkpoint write, in which case a nil offset is returned
// (no transcript.jsonl written, no marker to record). transcriptBytes must
// already be sanitized for the agent (e.g. Codex portable-transcript
// sanitization); callers sanitize before calling so the expensive pass runs
// exactly once.
func (s *treeWriter) writeCompactTranscript(ctx context.Context, agentType types.AgentType, startLine int, transcriptBytes []byte, sessionDir string, entries map[string]object.TreeEntry) *int {
	compactCtx, compactSpan := perf.Start(ctx, "write_compact_transcript")
	defer compactSpan.End()

	compacted, boundary, usedAgent := compactWithAgent(compactCtx, agentType, startLine, transcriptBytes)
	var err error
	if !usedAgent {
		compacted, boundary, err = transcriptcompact.FullWithBoundary(redact.AlreadyRedacted(transcriptBytes), transcriptcompact.MetadataFields{
			Agent:      compactAgentName(agentType),
			CLIVersion: versioninfo.Version,
			StartLine:  startLine,
		})
	}
	if err == nil && !usedAgent {
		compacted, err = redactSessionIntents(compacted)
	}
	if err != nil {
		compactSpan.RecordError(err)
		logging.Warn(compactCtx, "compact transcript generation failed, skipping transcript.jsonl",
			slog.String("agent", string(agentType)),
			slog.String("error", err.Error()),
		)
		return nil
	}
	if len(bytes.TrimSpace(compacted)) == 0 {
		logging.Debug(compactCtx, "compact transcript empty, skipping transcript.jsonl",
			slog.String("agent", string(agentType)),
		)
		return nil
	}
	if len(compacted) > agent.MaxChunkSize {
		logging.Warn(compactCtx, "compact transcript exceeds max blob size, skipping transcript.jsonl",
			slog.String("agent", string(agentType)),
			slog.Int("compact_bytes", len(compacted)),
		)
		return nil
	}

	blobHash, err := CreateBlobFromContent(s.repo, compacted)
	if err != nil {
		compactSpan.RecordError(err)
		logging.Warn(compactCtx, "failed to create compact transcript blob, skipping transcript.jsonl",
			slog.String("error", err.Error()),
		)
		return nil
	}
	compactPath := checkpointSubtreePath(sessionDir, paths.CompactTranscriptFileName)
	entries[compactPath] = object.TreeEntry{
		Name: compactPath,
		Mode: filemode.Regular,
		Hash: blobHash,
	}
	return &boundary
}

// redactSessionIntents redacts the lines of a compact transcript that can
// hold a session intent block, which the compactor adds only to a line with
// the marker. It builds an intent from a command's text with runs of
// whitespace collapsed, so text the redactor saw apart ("ACME  1234") can come
// back joined after the transcript was redacted. Every other line is left as
// it was redacted before compaction.
func redactSessionIntents(compacted []byte) ([]byte, error) {
	marker := []byte(transcriptlib.SessionIntentMarker)
	if !bytes.Contains(compacted, marker) {
		return compacted, nil
	}
	lines := bytes.SplitAfter(compacted, []byte("\n"))
	for i, line := range lines {
		if !bytes.Contains(line, marker) {
			continue
		}
		redacted, err := redact.JSONLBytes(line)
		if err != nil {
			return nil, fmt.Errorf("redact session intents: %w", err)
		}
		lines[i] = redacted.Bytes()
	}
	return bytes.Join(lines, nil), nil
}

// NormalizeFilesTouched returns files deduplicated, sorted, and normalized to
// forward slashes, for writing into persistent checkpoint records. It
// preserves the nil-versus-empty distinction of its input: files_touched is
// marshaled without omitempty, so nil-in stays nil (JSON null, as before) and
// a non-nil empty input stays non-nil (JSON []), keeping the wire format
// unchanged for callers that send an empty list. Exported so alternate
// persistent backends enforce the same write-boundary invariant.
func NormalizeFilesTouched(files []string) []string {
	merged := mergeFilesTouched(files, nil)
	if merged == nil && files != nil {
		return []string{}
	}
	return merged
}

// mergeFilesTouched combines two file lists, removing duplicates.
// All paths are normalized to forward slashes for platform-agnostic storage.
func mergeFilesTouched(existing, additional []string) []string {
	seen := make(map[string]bool)
	var result []string

	for _, f := range existing {
		f = filepath.ToSlash(f)
		if !seen[f] {
			seen[f] = true
			result = append(result, f)
		}
	}
	for _, f := range additional {
		f = filepath.ToSlash(f)
		if !seen[f] {
			seen[f] = true
			result = append(result, f)
		}
	}

	sort.Strings(result)
	return result
}

// RedactSummary returns a copy of the summary with text fields redacted.
// Structural fields (Path, Line, EndLine) are preserved. Exported so alternate
// persistent backends redact summaries the same way the git store does.
// NOTE: When adding new text fields to Summary, LearningsSummary, or CodeLearning,
// update this function to include them in redaction.
func RedactSummary(s *Summary) *Summary {
	if s == nil {
		return nil
	}
	return &Summary{
		Intent:    redact.String(s.Intent),
		Outcome:   redact.String(s.Outcome),
		Friction:  redactStringSlice(s.Friction),
		OpenItems: redactStringSlice(s.OpenItems),
		Learnings: LearningsSummary{
			Repo:     redactStringSlice(s.Learnings.Repo),
			Workflow: redactStringSlice(s.Learnings.Workflow),
			Code:     redactCodeLearnings(s.Learnings.Code),
		},
	}
}

// redactStringSlice applies redact.String to each element.
func redactStringSlice(ss []string) []string {
	if ss == nil {
		return nil
	}
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = redact.String(s)
	}
	return out
}

// redactCodeLearnings redacts only the Finding field, preserving Path/Line/EndLine.
func redactCodeLearnings(cls []CodeLearning) []CodeLearning {
	if cls == nil {
		return nil
	}
	out := make([]CodeLearning, len(cls))
	for i, cl := range cls {
		out[i] = CodeLearning{
			Path:    cl.Path,
			Line:    cl.Line,
			EndLine: cl.EndLine,
			Finding: redact.String(cl.Finding),
		}
	}
	return out
}

// readMetadataFromBlob reads Metadata from a blob hash.
func (s *treeWriter) readMetadataFromBlob(hash plumbing.Hash) (*Metadata, error) {
	return readJSONFromBlob[Metadata](s.repo, hash)
}

// buildCommitMessage constructs the commit message with proper trailers.
// The commit subject is always "Checkpoint: <id>" for consistency.
// If CommitSubject is provided, it's included in the body.
//
// No task-metadata trailer is written here: the old single-task-per-checkpoint
// route (Entire-Metadata-Task) fed it from the now-deleted IsTask/ToolUseID
// fields, which no producer ever set — this trailer was always absent on real
// checkpoints.
// opts.Tasks can now name several tasks in one checkpoint, so there is no
// single path to trailer-point at even in principle.
func (s *treeWriter) buildCommitMessage(opts WriteOptions) string {
	var commitMsg strings.Builder

	// Subject line is always the checkpoint ID for consistent formatting
	fmt.Fprintf(&commitMsg, "Checkpoint: %s\n\n", opts.CheckpointID)

	// Include custom description in body if provided
	if opts.CommitSubject != "" {
		commitMsg.WriteString(opts.CommitSubject + "\n\n")
	}
	fmt.Fprintf(&commitMsg, "%s: %s\n", trailers.SessionTrailerKey, opts.SessionID)
	fmt.Fprintf(&commitMsg, "%s: %s\n", trailers.StrategyTrailerKey, opts.Strategy)
	if opts.Agent != "" {
		fmt.Fprintf(&commitMsg, "%s: %s\n", trailers.AgentTrailerKey, opts.Agent)
	}

	return commitMsg.String()
}

// Read reads a committed checkpoint's summary by ID from the entire/checkpoints/v1 branch.
// Returns only the CheckpointSummary (paths + aggregated stats), not actual content.
// Use ReadSessionContent to read actual transcript/prompts/context.
// Returns nil, nil if the checkpoint doesn't exist.
//
// The storage format uses numbered subdirectories for each session (0-based):
//
//	<checkpoint-id>/
//	├── metadata.json      # CheckpointSummary with sessions map
//	├── 0/                 # First session
//	│   ├── metadata.json  # Session-specific metadata
//	│   ├── full.jsonl     # Raw agent transcript
//	│   └── transcript.jsonl  # Compact transcript (referenced by metadata.json)
//	├── 1/                 # Second session
//	└── ...
func (s *GitStore) Read(ctx context.Context, checkpointID id.CheckpointID) (*CheckpointSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err //nolint:wrapcheck // Propagating context cancellation
	}

	checkpointTree, err := s.getCheckpointFetchingTree(ctx, checkpointID)
	if err != nil {
		return nil, nil //nolint:nilnil,nilerr // Checkpoint directory not found
	}

	return readSummaryFromCheckpointTree(checkpointTree)
}

// readSummaryFromCheckpointTree reads the root CheckpointSummary from a checkpoint
// tree (the tree holding metadata.json plus the numbered session dirs). It is
// shared by the git-branch store (which descends to <shard>/<id>) and the
// git-refs store (whose ref tree is the checkpoint tree directly).
//
// It returns (nil, nil) only when metadata.json is absent from the tree, so
// callers normalize a missing checkpoint to ErrCheckpointNotFound via the
// contract. A metadata.json that is listed but cannot be read (its blob could
// not be fetched) is an error: the checkpoint exists, and reporting it absent
// sends the user after the wrong cause, while a session lookup would fall back
// to position and, on gapped session folders, read the wrong session.
func readSummaryFromCheckpointTree(checkpointTree *FetchingTree) (*CheckpointSummary, error) {
	if _, err := checkpointTree.inner.FindEntry(paths.MetadataFileName); err != nil {
		if errors.Is(err, object.ErrEntryNotFound) {
			return nil, nil //nolint:nilnil // metadata.json absent
		}
		return nil, fmt.Errorf("failed to look up %s: %w", paths.MetadataFileName, err)
	}
	metadataFile, err := checkpointTree.File(paths.MetadataFileName)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", paths.MetadataFileName, err)
	}
	return parseSummaryFile(metadataFile)
}

func parseSummaryFile(metadataFile *object.File) (*CheckpointSummary, error) {
	content, err := metadataFile.Contents()
	if err != nil {
		return nil, fmt.Errorf("failed to read metadata.json: %w", err)
	}

	var summary CheckpointSummary
	if err := json.Unmarshal([]byte(content), &summary); err != nil {
		return nil, fmt.Errorf("failed to parse metadata.json: %w", err)
	}

	return &summary, nil
}

// getSessionTree resolves the FetchingTree for a single session within a
// checkpoint. It returns ErrCheckpointNotFound when the checkpoint or session
// is missing; all session-level reads share this navigation.
func (s *GitStore) getSessionTree(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*FetchingTree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err //nolint:wrapcheck // Propagating context cancellation
	}

	checkpointTree, err := s.getCheckpointFetchingTree(ctx, checkpointID)
	if err != nil {
		return nil, ErrCheckpointNotFound
	}
	return sessionTreeAt(checkpointTree, sessionIndex)
}

// sessionTreeAt resolves the session at position sessionIndex of the
// checkpoint's sessions list. Shared by both persistent backends.
func sessionTreeAt(checkpointTree *FetchingTree, sessionIndex int) (*FetchingTree, error) {
	summary, err := readSummaryFromCheckpointTree(checkpointTree)
	if err != nil {
		return nil, err
	}
	return sessionTreeIn(checkpointTree, summary, sessionIndex)
}

// sessionTreeIn is sessionTreeAt for a caller that already parsed the summary.
func sessionTreeIn(checkpointTree *FetchingTree, summary *CheckpointSummary, sessionIndex int) (*FetchingTree, error) {
	folder, err := sessionFolder(summary, sessionIndex)
	if err != nil {
		return nil, err
	}
	sessionTree, err := checkpointTree.Tree(folder)
	if err != nil {
		return nil, fmt.Errorf("%w: session %d (folder %s) not found: %w", ErrCheckpointNotFound, sessionIndex, folder, err)
	}
	return sessionTree, nil
}

// sessionFolder names the folder that holds the session at position
// sessionIndex. Folders can have gaps (some older checkpoints hold 0, 2, 3), so
// the folder comes from the sessions[] entry's metadata path, not the position.
// A missing summary or an entry without a metadata path has nothing to follow
// and falls back to the position.
func sessionFolder(summary *CheckpointSummary, sessionIndex int) (string, error) {
	if summary == nil {
		return strconv.Itoa(sessionIndex), nil
	}
	if sessionIndex < 0 || sessionIndex >= len(summary.Sessions) {
		return "", fmt.Errorf("%w: session %d not found: checkpoint lists %d session(s)", ErrCheckpointNotFound, sessionIndex, len(summary.Sessions))
	}
	metadataPath := summary.Sessions[sessionIndex].Metadata
	if metadataPath == "" {
		return strconv.Itoa(sessionIndex), nil
	}
	folder := path.Base(path.Dir(metadataPath))
	if path.Base(metadataPath) != paths.MetadataFileName || folder == "." || folder == ".." || folder == "/" {
		return "", fmt.Errorf("%w: session %d has an invalid metadata path %q", ErrCheckpointNotFound, sessionIndex, metadataPath)
	}
	return folder, nil
}

// SessionFolders names the folder of each session in a committed checkpoint
// tree, in sessions[] order. An entry whose metadata path is invalid gets "".
// It returns (nil, nil) when the tree has no metadata.json, and an error when
// metadata.json exists but cannot be read, so callers never guess folders from
// positions on a checkpoint that may have gaps.
func SessionFolders(checkpointTree *object.Tree) ([]string, error) {
	metadataFile, err := checkpointTree.File(paths.MetadataFileName)
	if errors.Is(err, object.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", paths.MetadataFileName, err)
	}
	summary, err := parseSummaryFile(metadataFile)
	if err != nil {
		return nil, err
	}
	folders := make([]string, len(summary.Sessions))
	for i := range summary.Sessions {
		if folder, folderErr := sessionFolder(summary, i); folderErr == nil {
			folders[i] = folder
		}
	}
	return folders, nil
}

// ReadSessionsMetadata reads the metadata of every session in a checkpoint, in
// sessions[] order. It parses the checkpoint summary once, where calling
// ReadSessionMetadata per session parses it again for each.
func (s *GitStore) ReadSessionsMetadata(ctx context.Context, checkpointID id.CheckpointID) ([]SessionMetadataResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err //nolint:wrapcheck // Propagating context cancellation
	}
	checkpointTree, err := s.getCheckpointFetchingTree(ctx, checkpointID)
	if err != nil {
		return nil, ErrCheckpointNotFound
	}
	return readSessionsMetadataFromTree(ctx, checkpointTree)
}

// readSessionsMetadataFromTree is ReadSessionsMetadata for both persistent
// backends. A session that cannot be read carries its error in its result so
// the others are still returned.
func readSessionsMetadataFromTree(ctx context.Context, checkpointTree *FetchingTree) ([]SessionMetadataResult, error) {
	summary, err := readSummaryFromCheckpointTree(checkpointTree)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		return nil, ErrCheckpointNotFound
	}
	results := make([]SessionMetadataResult, len(summary.Sessions))
	for i := range summary.Sessions {
		if err := ctx.Err(); err != nil {
			return nil, err //nolint:wrapcheck // Propagating context cancellation
		}
		sessionTree, err := sessionTreeIn(checkpointTree, summary, i)
		if err != nil {
			results[i].Err = err
			continue
		}
		results[i].Metadata, results[i].Err = readSessionMetadataFromTree(sessionTree, i)
	}
	return results, nil
}

// ReadSessionMetadata reads only the metadata.json for a specific session within a checkpoint.
// This is a lightweight read that avoids fetching transcript/prompt blobs.
// sessionIndex is 0-based.
func (s *GitStore) ReadSessionMetadata(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*Metadata, error) {
	sessionTree, err := s.getSessionTree(ctx, checkpointID, sessionIndex)
	if err != nil {
		return nil, err
	}
	return readSessionMetadataFromTree(sessionTree, sessionIndex)
}

// readSessionMetadataFromTree parses metadata.json from a session tree. Shared by
// both persistent backends, which differ only in how they navigate to the tree.
func readSessionMetadataFromTree(sessionTree *FetchingTree, sessionIndex int) (*Metadata, error) {
	metadataFile, err := sessionTree.File(paths.MetadataFileName)
	if err != nil {
		return nil, fmt.Errorf("metadata.json not found for session %d: %w", sessionIndex, err)
	}

	content, err := metadataFile.Contents()
	if err != nil {
		return nil, fmt.Errorf("failed to read session metadata: %w", err)
	}

	var metadata Metadata
	if err := json.Unmarshal([]byte(content), &metadata); err != nil {
		return nil, fmt.Errorf("failed to parse session metadata: %w", err)
	}

	return &metadata, nil
}

// ReadSessionMetadataAndPrompts reads session metadata and prompt text without
// requiring the raw transcript blob.
func (s *GitStore) ReadSessionMetadataAndPrompts(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*Metadata, string, error) {
	sessionTree, err := s.getSessionTree(ctx, checkpointID, sessionIndex)
	if err != nil {
		return nil, "", err
	}
	return readSessionMetadataAndPromptsFromTree(sessionTree, sessionIndex)
}

func readSessionMetadataAndPromptsFromTree(sessionTree *FetchingTree, sessionIndex int) (*Metadata, string, error) {
	metadata, err := readSessionMetadataFromTree(sessionTree, sessionIndex)
	if err != nil {
		return nil, "", err
	}

	var prompts string
	if file, fileErr := sessionTree.File(paths.PromptFileName); fileErr == nil {
		if content, contentErr := file.Contents(); contentErr == nil {
			prompts = content
		}
	}

	return metadata, prompts, nil
}

func (s *GitStore) ReadSessionPrompts(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (string, error) {
	sessionTree, err := s.getSessionTree(ctx, checkpointID, sessionIndex)
	if err != nil {
		return "", err
	}
	return readSessionPromptsFromTree(sessionTree)
}

func readSessionPromptsFromTree(sessionTree *FetchingTree) (string, error) {
	file, err := sessionTree.File(paths.PromptFileName)
	if err != nil {
		return "", nil //nolint:nilerr // Missing prompt.txt means no recorded prompts.
	}
	content, err := file.Contents()
	if err != nil {
		return "", nil //nolint:nilerr // Keep committed prompt reads best-effort.
	}
	return content, nil
}

// ReadSessionContent reads the actual content for a specific session within a checkpoint.
// sessionIndex is 0-based (0 for first session, 1 for second, etc.).
// Returns the session's metadata, transcript, prompts, and context.
// Returns ErrCheckpointNotFound if the checkpoint or session doesn't exist.
// Returns ErrNoTranscript if the session exists but has no transcript.
func (s *GitStore) ReadSessionContent(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*SessionContent, error) {
	sessionTree, err := s.getSessionTree(ctx, checkpointID, sessionIndex)
	if err != nil {
		return nil, err
	}
	return readSessionContentFromTree(ctx, sessionTree)
}

func readSessionContentFromTree(ctx context.Context, sessionTree *FetchingTree) (*SessionContent, error) {
	result := &SessionContent{}

	// Read session-specific metadata (auto-fetches blob if needed)
	var agentType types.AgentType
	if metadataFile, fileErr := sessionTree.File(paths.MetadataFileName); fileErr == nil {
		if content, contentErr := metadataFile.Contents(); contentErr == nil {
			if jsonErr := json.Unmarshal([]byte(content), &result.Metadata); jsonErr == nil {
				agentType = result.Metadata.Agent
			}
		}
	}

	// Read transcript (auto-fetches blobs if needed)
	if transcript, transcriptErr := readTranscriptFromTree(ctx, sessionTree, agentType); transcriptErr == nil && transcript != nil {
		result.Transcript = reinjectAssets(sessionTree, agentType, transcript)
		result.TranscriptBlobHashes = transcriptBlobHashesFromTreeEntries(sessionTree.RawEntries())
	}

	// Read prompts (auto-fetches blob if needed)
	if file, fileErr := sessionTree.File(paths.PromptFileName); fileErr == nil {
		if content, contentErr := file.Contents(); contentErr == nil {
			result.Prompts = content
		}
	}

	if len(result.Transcript) == 0 {
		return nil, ErrNoTranscript
	}

	return result, nil
}

// ReadLatestSessionContent is a convenience method that reads the latest session's content.
// This is equivalent to ReadSessionContent(ctx, checkpointID, len(summary.Sessions)-1).
func (s *GitStore) ReadLatestSessionContent(ctx context.Context, checkpointID id.CheckpointID) (*SessionContent, error) {
	summary, err := s.Read(ctx, checkpointID)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		return nil, ErrCheckpointNotFound
	}
	if len(summary.Sessions) == 0 {
		return nil, fmt.Errorf("checkpoint has no sessions: %s", checkpointID)
	}

	latestIndex := len(summary.Sessions) - 1
	return s.ReadSessionContent(ctx, checkpointID, latestIndex)
}

// List lists all committed checkpoints from the entire/checkpoints/v1 branch.
// Scans sharded paths: <id[:2]>/<id[2:]>/ directories containing metadata.json.
//

func (s *GitStore) List(ctx context.Context) ([]CheckpointInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err //nolint:wrapcheck // Propagating context cancellation
	}

	trees, err := s.getSessionsBranchTrees(ctx)
	if err != nil {
		return []CheckpointInfo{}, nil //nolint:nilerr // No sessions branch means empty list
	}

	var checkpoints []CheckpointInfo
	seen := make(map[id.CheckpointID]struct{})

	// Scan sharded structure: <2-char-prefix>/<remaining-id>/metadata.json
	for _, entry := range trees {
		before := len(checkpoints)
		_ = WalkCheckpointShards(ctx, s.repo, entry.tree, func(checkpointID id.CheckpointID, cpTreeHash plumbing.Hash) error { //nolint:errcheck // callback never returns errors
			if _, ok := seen[checkpointID]; ok {
				return nil
			}
			checkpointTree, cpTreeErr := s.repo.TreeObject(cpTreeHash)
			if cpTreeErr != nil {
				return nil //nolint:nilerr // skip unreadable entries, continue walking
			}

			seen[checkpointID] = struct{}{}
			checkpoints = append(checkpoints, readCommittedInfoFromCheckpointTree(checkpointID, checkpointTree))
			return nil
		})
		if contributed := len(checkpoints) - before; contributed > 0 && !entry.local(s.refs.Read) {
			// Tier observability: checkpoints visible only through a
			// remote-tracking tier are expected for legacy data, but must be
			// diagnosable when they are a symptom (stale local branch,
			// mis-elected remote).
			logging.Debug(ctx, "checkpoint list: remote-tracking tier contributed checkpoints",
				slog.String("ref", entry.ref.String()),
				slog.Int("contributed", contributed))
		}
	}

	sortCheckpointInfosByRecency(checkpoints) // most recent first

	return checkpoints, nil
}

func readCommittedInfoFromCheckpointTree(checkpointID id.CheckpointID, checkpointTree *object.Tree) CheckpointInfo {
	info := CheckpointInfo{
		CheckpointID: checkpointID,
	}

	metadataFile, fileErr := checkpointTree.File(paths.MetadataFileName)
	if fileErr != nil {
		return info
	}
	content, contentErr := metadataFile.Contents()
	if contentErr != nil {
		return info
	}
	var summary CheckpointSummary
	if err := json.Unmarshal([]byte(content), &summary); err != nil {
		return info
	}

	info.CheckpointsCount = summary.CheckpointsCount
	info.FilesTouched = summary.FilesTouched
	info.SessionCount = len(summary.Sessions)
	info.Imported = summary.Imported
	info.LinkedCommits = summary.LinkedCommits

	for i := range summary.Sessions {
		folder, folderErr := sessionFolder(&summary, i)
		if folderErr != nil {
			continue
		}
		sessionMetadata, ok := readCommittedMetadataFromCheckpointTree(checkpointTree, folder)
		if !ok {
			continue
		}
		if sessionMetadata.SessionID != "" {
			info.SessionIDs = append(info.SessionIDs, sessionMetadata.SessionID)
		}
		if i == len(summary.Sessions)-1 {
			info.Agent = sessionMetadata.Agent
			info.SessionID = sessionMetadata.SessionID
			info.CreatedAt = sessionMetadata.CreatedAt
			info.IsTask = sessionMetadata.IsTask
			info.ToolUseID = sessionMetadata.ToolUseID
		}
	}

	return info
}

func readCommittedMetadataFromCheckpointTree(checkpointTree *object.Tree, sessionFolder string) (Metadata, bool) {
	sessionTree, treeErr := checkpointTree.Tree(sessionFolder)
	if treeErr != nil {
		return Metadata{}, false
	}
	sessionMetadataFile, fileErr := sessionTree.File(paths.MetadataFileName)
	if fileErr != nil {
		return Metadata{}, false
	}
	sessionContent, contentErr := sessionMetadataFile.Contents()
	if contentErr != nil {
		return Metadata{}, false
	}
	var sessionMetadata Metadata
	if err := json.Unmarshal([]byte(sessionContent), &sessionMetadata); err != nil {
		return Metadata{}, false
	}
	return sessionMetadata, true
}

// backfillSummary updates the summary field in the latest session's metadata.
// Returns ErrCheckpointNotFound if the checkpoint doesn't exist.
func (s *GitStore) backfillSummary(ctx context.Context, checkpointID id.CheckpointID, summary *Summary) error {
	if err := ctx.Err(); err != nil {
		return err //nolint:wrapcheck // Propagating context cancellation
	}

	// Backfills require the branch to exist; a miss must not create it.
	if err := s.requireSessionsBranch(); err != nil {
		return err
	}

	return s.updatePrimaryRef(ctx, func(parentHash, rootTreeHash plumbing.Hash) (plumbing.Hash, error) {
		existing, err := s.subtreeObjAt(rootTreeHash, checkpointID.Path())
		if err != nil {
			return plumbing.ZeroHash, err
		}
		checkpointSubtree, sessionID, err := s.applySummaryBackfill(ctx, existing, checkpointID.Path()+"/", summary)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		newTreeHash, err := s.spliceCheckpointSubtree(rootTreeHash, checkpointID, checkpointSubtree)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		authorName, authorEmail := GetGitAuthorFromRepo(s.repo)
		commitMsg := fmt.Sprintf("Update summary for checkpoint %s (session: %s)", checkpointID, sessionID)
		return CreateCommit(ctx, s.repo, newTreeHash, parentHash, commitMsg, authorName, authorEmail)
	})
}

// backfillTasks adds subagent task records to an existing checkpoint.
// Returns ErrCheckpointNotFound if the checkpoint doesn't exist.
func (s *GitStore) backfillTasks(ctx context.Context, req Tasks) error {
	return s.backfill(ctx, req.CheckpointID, fmt.Sprintf("Add tasks to checkpoint %s", req.CheckpointID),
		func(existing *object.Tree, basePath string) (plumbing.Hash, error) {
			return s.applyTasksBackfill(ctx, existing, basePath, req.Tasks)
		})
}

// backfillLateUsage adds token usage to a session of an existing checkpoint.
// Returns ErrCheckpointNotFound if the checkpoint doesn't exist.
func (s *GitStore) backfillLateUsage(ctx context.Context, req SessionLateUsage) error {
	return s.backfill(ctx, req.CheckpointID, fmt.Sprintf("Add token usage to checkpoint %s", req.CheckpointID),
		func(existing *object.Tree, basePath string) (plumbing.Hash, error) {
			return s.applyLateUsage(ctx, existing, basePath, req)
		})
}

// backfill commits what apply makes of an existing checkpoint's subtree.
func (s *GitStore) backfill(ctx context.Context, checkpointID id.CheckpointID, commitMsg string, apply func(existing *object.Tree, basePath string) (plumbing.Hash, error)) error {
	if err := ctx.Err(); err != nil {
		return err //nolint:wrapcheck // Propagating context cancellation
	}

	// Backfills require the branch to exist; a miss must not create it.
	if err := s.requireSessionsBranch(); err != nil {
		return err
	}

	return s.updatePrimaryRef(ctx, func(parentHash, rootTreeHash plumbing.Hash) (plumbing.Hash, error) {
		existing, err := s.subtreeObjAt(rootTreeHash, checkpointID.Path())
		if err != nil {
			return plumbing.ZeroHash, err
		}
		checkpointSubtree, err := apply(existing, checkpointID.Path()+"/")
		if err != nil {
			return plumbing.ZeroHash, err
		}

		newTreeHash, err := s.spliceCheckpointSubtree(rootTreeHash, checkpointID, checkpointSubtree)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		authorName, authorEmail := GetGitAuthorFromRepo(s.repo)
		return CreateCommit(ctx, s.repo, newTreeHash, parentHash, commitMsg, authorName, authorEmail)
	})
}

// backfillTranscript replaces the transcript, prompts, and context for an existing
// committed checkpoint. Uses replace semantics: the full session transcript is
// written, replacing whatever was stored at initial condensation time.
//
// This is called at stop time to finalize all checkpoints from the current turn
// with the complete session transcript (from prompt to stop event).
//
// Returns ErrCheckpointNotFound if the checkpoint doesn't exist.
func (s *GitStore) backfillTranscript(ctx context.Context, opts UpdateOptions) error {
	if err := ctx.Err(); err != nil {
		return err //nolint:wrapcheck // Propagating context cancellation
	}
	if opts.CheckpointID.IsEmpty() {
		return errors.New("invalid update options: checkpoint ID is required")
	}

	// Backfills require the branch to exist; a miss must not create it.
	if err := s.requireSessionsBranch(); err != nil {
		return err
	}

	return s.updatePrimaryRef(ctx, func(parentHash, rootTreeHash plumbing.Hash) (plumbing.Hash, error) {
		existing, err := s.subtreeObjAt(rootTreeHash, opts.CheckpointID.Path())
		if err != nil {
			return plumbing.ZeroHash, err
		}
		checkpointSubtree, err := s.applyTranscriptBackfill(ctx, opts, existing, opts.CheckpointID.Path()+"/")
		if err != nil {
			return plumbing.ZeroHash, err
		}

		newTreeHash, err := s.spliceCheckpointSubtree(rootTreeHash, opts.CheckpointID, checkpointSubtree)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		newTreeHash, err = s.maybeMergeVercelConfig(ctx, newTreeHash)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		authorName, authorEmail := GetGitAuthorFromRepo(s.repo)
		commitMsg := fmt.Sprintf("Finalize transcript for Checkpoint: %s", opts.CheckpointID)
		return CreateCommit(ctx, s.repo, newTreeHash, parentHash, commitMsg, authorName, authorEmail)
	})
}

// updateSessionMetadata reads the session metadata blob from entries, applies
// mutate, and rewrites the blob. Reading from the blob (rather than an in-memory
// copy) keeps it correct when several finalize-path steps mutate the same
// metadata in sequence — each sees the prior step's changes.
func (s *treeWriter) updateSessionMetadata(sessionDir string, entries map[string]object.TreeEntry, mutate func(*Metadata)) error {
	metadataPath := checkpointSubtreePath(sessionDir, paths.MetadataFileName)
	entry, exists := entries[metadataPath]
	if !exists {
		return fmt.Errorf("session metadata not found at %s", metadataPath)
	}

	metadata, err := s.readMetadataFromBlob(entry.Hash)
	if err != nil {
		return fmt.Errorf("read session metadata: %w", err)
	}
	mutate(metadata)

	metadataJSON, err := jsonutil.MarshalIndentWithNewline(metadata, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session metadata: %w", err)
	}
	metadataHash, err := CreateBlobFromContent(s.repo, metadataJSON)
	if err != nil {
		return err
	}
	entries[metadataPath] = object.TreeEntry{
		Name: metadataPath,
		Mode: filemode.Regular,
		Hash: metadataHash,
	}
	return nil
}

func (s *treeWriter) replaceSkillEvents(skillEvents []agent.SkillEvent, sessionPath string, entries map[string]object.TreeEntry) error {
	return s.updateSessionMetadata(sessionPath, entries, func(metadata *Metadata) {
		metadata.SkillEventsVersion = skillEventsVersion(skillEvents)
		metadata.SkillEvents = skillEvents
	})
}

// setCompactTranscriptStart records CompactTranscriptStart in the session
// metadata, or clears it when start is nil (no compact transcript present).
// Used by the OPF rewrite path so the finalized session metadata reflects the
// regenerated compact transcript.
func (s *treeWriter) setCompactTranscriptStart(sessionPath string, start *int, entries map[string]object.TreeEntry) error {
	return s.updateSessionMetadata(sessionPath, entries, func(metadata *Metadata) {
		metadata.CompactTranscriptStart = start
	})
}

// replaceTranscript writes the full transcript content, replacing any existing
// transcript, and regenerates the compact transcript.jsonl scoped at startLine
// (the checkpoint's transcript start). Also removes any chunk files from a
// previous write and updates the content hash.
//
// Short-circuits when the existing content_hash.txt already matches the new
// transcript's sha256 — in that case the chunk entries are preserved as-is and
// no chunking/zlib happens. Use precomputed (non-nil) to reuse blob hashes
// computed once across multiple checkpoints. The compact transcript cannot
// reuse precomputed blobs: each checkpoint in a turn shares the full
// transcript but has its own start offset, so the compact content differs per
// checkpoint.
// assetManifestEntry describes one externalized asset in assets/manifest.json.
// Size and SHA256 are descriptive metadata for external tooling and audits; they
// are not used on reinject (git content-addresses the blobs, which already
// guarantees their integrity on read).
type assetManifestEntry struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type,omitempty"`
	Size      int    `json:"size"`
	SHA256    string `json:"sha256"`
}

// writeAssetsForBackfill writes the update's assets, but preserves any
// already-stored assets when the update carries none AND the update opts into
// preservation (UpdateOptions.PreserveAssetsWhenEmpty). This guards a best-effort
// sidecar capture (e.g. Cursor's sqlite3 store read) that transiently yields
// nothing at finalize from wiping images a prior CondenseSession successfully
// stored: leaving the existing assets/ subtree untouched is strictly safer than
// clearing it. Returns the (possibly pre-existing) manifest path.
func (s *treeWriter) writeAssetsForBackfill(opts UpdateOptions, sessionDir string, entries map[string]object.TreeEntry) (string, error) {
	if len(opts.Assets) == 0 && opts.PreserveAssetsWhenEmpty {
		manifestKey := checkpointSubtreePath(sessionDir, paths.AssetsManifestFile)
		if _, ok := entries[manifestKey]; ok {
			return "/" + manifestKey, nil
		}
		return "", nil
	}
	return s.writeAssets(opts.Assets, sessionDir, entries)
}

// writeAssets stores each externalized transcript asset as a raw binary blob
// under the session's assets/ folder, plus an assets/manifest.json index, in the
// same tree. Returns the manifest path ("" when there are no assets). git
// content-addresses the blobs, so identical images dedupe across checkpoints.
//
// It first clears any assets already present under the session's assets/ folder,
// so a re-write (backfill/finalize) replaces rather than accumulates, and an
// empty asset set leaves no orphaned blobs behind a now-inline transcript.
func (s *treeWriter) writeAssets(assets []TranscriptAsset, sessionDir string, entries map[string]object.TreeEntry) (string, error) {
	assetsPrefix := checkpointSubtreePath(sessionDir, paths.AssetsDirName) + "/"
	for key := range entries {
		if strings.HasPrefix(key, assetsPrefix) {
			delete(entries, key)
		}
	}
	if len(assets) == 0 {
		return "", nil
	}
	manifest := struct {
		Version int                  `json:"version"`
		Assets  []assetManifestEntry `json:"assets"`
	}{Version: 1}
	for _, a := range assets {
		blobHash, err := CreateBlobFromContent(s.repo, a.Data)
		if err != nil {
			return "", err
		}
		p := checkpointSubtreePath(sessionDir, paths.AssetsDirName, a.Name)
		entries[p] = object.TreeEntry{Name: p, Mode: filemode.Regular, Hash: blobHash}
		sum := sha256.Sum256(a.Data)
		manifest.Assets = append(manifest.Assets, assetManifestEntry{
			Name: a.Name, MediaType: a.MediaType, Size: len(a.Data), SHA256: hex.EncodeToString(sum[:]),
		})
	}
	manifestJSON, err := jsonutil.MarshalIndentWithNewline(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal assets manifest: %w", err)
	}
	manifestHash, err := CreateBlobFromContent(s.repo, manifestJSON)
	if err != nil {
		return "", err
	}
	mp := checkpointSubtreePath(sessionDir, paths.AssetsManifestFile)
	entries[mp] = object.TreeEntry{Name: mp, Mode: filemode.Regular, Hash: manifestHash}
	return "/" + mp, nil
}

// reinjectAssets restores externalized images into a transcript on read, so the
// returned bytes match what was stored. Best-effort and gated on placeholder
// presence, not on any config flag: an asset it can't load is left as a
// placeholder rather than failing the read.
func reinjectAssets(sessionTree *FetchingTree, agentType types.AgentType, transcript []byte) []byte {
	if !imageextract.HasPlaceholders(transcript) {
		return transcript
	}
	codec := imageextract.CodecFor(agentType)
	if codec == nil {
		return transcript
	}
	// No blob-integrity check is needed here: git content-addresses every asset
	// blob, so a corrupt/truncated fetch fails object verification and Contents()
	// errors out (leaving the placeholder). The manifest's sha256 is external
	// metadata, not a second integrity gate — and since writeAssets derives both
	// the blob and the sha256 from the same bytes, they can never disagree.
	out, err := codec.ReinjectImages(transcript, func(name string) (agent.CompactedTranscriptAsset, bool) {
		f, ferr := sessionTree.File(paths.AssetsDir + name)
		if ferr != nil {
			return agent.CompactedTranscriptAsset{}, false
		}
		content, cerr := f.Contents()
		if cerr != nil {
			return agent.CompactedTranscriptAsset{}, false
		}
		return agent.CompactedTranscriptAsset{Name: name, Data: []byte(content)}, true
	})
	if err != nil {
		return transcript
	}
	return out
}

// replaceTranscript rewrites the session transcript (full.jsonl chunks +
// content_hash + compact) in entries. It reports whether it actually rewrote:
// false means the content-hash matched and everything was left as-is (the
// caller must then leave coupled artifacts like assets untouched too, so they
// stay consistent with the unchanged transcript).
func (s *treeWriter) replaceTranscript(ctx context.Context, transcript redact.RedactedBytes, agentType types.AgentType, startLine int, precomputed *PrecomputedTranscriptBlobs, sessionDir string, entries map[string]object.TreeEntry) (bool, error) {
	// Ignore precompute if invariants are violated — fall back to fresh chunking.
	if precomputed != nil && !precomputed.IsUsable() {
		precomputed = nil
	}

	// Compute the new content-hash string (cheap — SHA-256 over transcript bytes).
	var newContentHash string
	if precomputed != nil {
		newContentHash = precomputed.ContentHash
	} else {
		newContentHash = fmt.Sprintf("sha256:%x", sha256.Sum256(transcript.Bytes()))
	}

	// Short-circuit: if the existing content_hash.txt already matches, the
	// chunk entries currently in `entries` represent the same content. Leave
	// everything as-is and skip chunking + zlib.
	hashPath := checkpointSubtreePath(sessionDir, paths.ContentHashFileName)
	if existing, ok := entries[hashPath]; ok {
		if blob, err := s.repo.BlobObject(existing.Hash); err == nil {
			if rdr, rerr := blob.Reader(); rerr == nil {
				existingHash, readErr := io.ReadAll(rdr)
				_ = rdr.Close()
				if readErr == nil && string(existingHash) == newContentHash {
					return false, nil
				}
			}
		}
	}

	// Remove existing transcript files (base + any chunks)
	transcriptBase := checkpointSubtreePath(sessionDir, paths.TranscriptFileName)
	for key := range entries {
		if key == transcriptBase || strings.HasPrefix(key, transcriptBase+".") {
			delete(entries, key)
		}
	}

	// Resolve chunk hashes from precompute, or chunk + blob-write now.
	var chunkHashes []plumbing.Hash
	if precomputed != nil {
		chunkHashes = precomputed.ChunkHashes
	} else {
		chunks, err := chunkTranscript(ctx, transcript.Bytes(), agentType)
		if err != nil {
			return false, fmt.Errorf("failed to chunk transcript: %w", err)
		}
		chunkHashes = make([]plumbing.Hash, len(chunks))
		for i, chunk := range chunks {
			blobHash, err := CreateBlobFromContent(s.repo, chunk)
			if err != nil {
				return false, fmt.Errorf("failed to create transcript blob: %w", err)
			}
			chunkHashes[i] = blobHash
		}
	}

	// Record chunk files in the tree at v1 (full.jsonl) naming.
	for i, blobHash := range chunkHashes {
		chunkPath := checkpointSubtreePath(sessionDir, agent.ChunkFileName(paths.TranscriptFileName, i))
		entries[chunkPath] = object.TreeEntry{
			Name: chunkPath,
			Mode: filemode.Regular,
			Hash: blobHash,
		}
	}

	// Content-hash blob.
	var hashBlob plumbing.Hash
	if precomputed != nil {
		hashBlob = precomputed.ContentHashBlob
	} else {
		h, err := CreateBlobFromContent(s.repo, []byte(newContentHash))
		if err != nil {
			return false, fmt.Errorf("failed to create content hash blob: %w", err)
		}
		hashBlob = h
	}
	entries[hashPath] = object.TreeEntry{
		Name: hashPath,
		Mode: filemode.Regular,
		Hash: hashBlob,
	}

	// Regenerate the compact transcript from the new content so the pushed
	// transcript.jsonl stays current. Sanitized first to match the initial-write
	// path (writeTranscript), which sanitizes before compaction; this finalize path
	// otherwise passes raw bytes.
	compactBytes := SanitizeTranscriptForAgentType(agentType, transcript.Bytes())
	compactStart := s.writeCompactTranscript(ctx, agentType, startLine, compactBytes, sessionDir, entries)

	// If regeneration produced no compact transcript (failure, empty, or
	// oversized), drop any stale transcript.jsonl carried over from the prior
	// write rather than shipping it. In the OPF rewrite path the stale file is a
	// less-redacted compact (it predates the 8th-layer re-redaction), and its
	// CompactTranscriptStart would point at content that no longer matches the
	// re-redacted full transcript. The caller re-derives the root summary's
	// compact_transcript pointer from the (now absent) tree entry.
	if compactStart == nil {
		delete(entries, checkpointSubtreePath(sessionDir, paths.CompactTranscriptFileName))
	}

	// Keep the session metadata's marker consistent with the regenerated
	// transcript.jsonl: record the new boundary when one was produced, or clear
	// it (nil) when the compact transcript was dropped above.
	if err := s.setCompactTranscriptStart(sessionDir, compactStart, entries); err != nil {
		return false, fmt.Errorf("failed to update compact transcript start: %w", err)
	}

	return true, nil
}

// PrecomputeTranscriptBlobs chunks the given transcript and writes each chunk
// plus the content-hash blob to the object store once, returning the resulting
// hashes for reuse across multiple backfillTranscript calls that share the same
// transcript content.
func PrecomputeTranscriptBlobs(ctx context.Context, repo *git.Repository, transcript redact.RedactedBytes, agentType types.AgentType) (*PrecomputedTranscriptBlobs, error) {
	raw := transcript.Bytes()

	chunks, err := chunkTranscript(ctx, raw, agentType)
	if err != nil {
		return nil, fmt.Errorf("failed to chunk transcript: %w", err)
	}

	chunkHashes := make([]plumbing.Hash, len(chunks))
	for i, chunk := range chunks {
		h, err := CreateBlobFromContent(repo, chunk)
		if err != nil {
			return nil, fmt.Errorf("failed to create transcript blob: %w", err)
		}
		chunkHashes[i] = h
	}

	contentHash := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	hashBlob, err := CreateBlobFromContent(repo, []byte(contentHash))
	if err != nil {
		return nil, fmt.Errorf("failed to create content hash blob: %w", err)
	}

	return &PrecomputedTranscriptBlobs{
		ChunkHashes:     chunkHashes,
		ContentHashBlob: hashBlob,
		ContentHash:     contentHash,
	}, nil
}

// requireSessionsBranch reports ErrCheckpointNotFound when the primary
// metadata ref does not exist. Backfills use this instead of
// ensureSessionsBranch: they target an existing checkpoint, and a missing
// branch trivially implies the checkpoint is absent — creating an orphan
// branch as a side effect of that probe would leave a live v1 branch (List
// union, pre-push) in a repo that never used the git-branch backend.
func (s *GitStore) requireSessionsBranch() error {
	_, err := s.repo.Reference(s.refs.Primary, true)
	if err == nil {
		return nil
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return ErrCheckpointNotFound
	}
	return fmt.Errorf("failed to check sessions branch: %w", err)
}

// ensureSessionsBranch ensures the primary metadata ref exists.
func (s *GitStore) ensureSessionsBranch(ctx context.Context) error {
	_, err := s.repo.Reference(s.refs.Primary, true)
	if err == nil {
		return nil // Branch exists
	}
	if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return fmt.Errorf("failed to check sessions branch: %w", err)
	}

	return updatePersistentRef(ctx, s.repo, s.refs.Primary, func() (plumbing.Hash, plumbing.Hash, error) {
		// Another process may have initialized the branch before this callback
		// acquired the ref lock or between CAS retries.
		if ref, refErr := s.repo.Reference(s.refs.Primary, true); refErr == nil {
			return ref.Hash(), ref.Hash(), nil
		} else if !errors.Is(refErr, plumbing.ErrReferenceNotFound) {
			return plumbing.ZeroHash, plumbing.ZeroHash,
				fmt.Errorf("failed to check sessions branch: %w", refErr)
		}

		emptyTreeHash, buildErr := BuildTreeFromEntries(ctx, s.repo, make(map[string]object.TreeEntry))
		if buildErr != nil {
			return plumbing.ZeroHash, plumbing.ZeroHash, buildErr
		}
		emptyTreeHash, buildErr = s.maybeMergeVercelConfig(ctx, emptyTreeHash)
		if buildErr != nil {
			return plumbing.ZeroHash, plumbing.ZeroHash, buildErr
		}

		authorName, authorEmail := GetGitAuthorFromRepo(s.repo)
		commitHash, buildErr := CreateCommit(ctx, s.repo, emptyTreeHash, plumbing.ZeroHash, "Initialize sessions branch", authorName, authorEmail)
		if buildErr != nil {
			return plumbing.ZeroHash, plumbing.ZeroHash, buildErr
		}
		return commitHash, plumbing.ZeroHash, nil
	})
}

func (s *GitStore) maybeMergeVercelConfig(ctx context.Context, rootTreeHash plumbing.Hash) (plumbing.Hash, error) {
	if err := vercelconfig.InitSettings(ctx); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("initialize vercel settings: %w", err)
	}
	mergedTreeHash, err := vercelconfig.MaybeMergeMetadataBranchConfig(s.repo, rootTreeHash)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("merge vercel metadata branch config: %w", err)
	}
	return mergedTreeHash, nil
}

// getCheckpointFetchingTree resolves a checkpoint against each available
// metadata tree in precedence order. Selecting by checkpoint path—not merely
// by ref existence—lets a local orphan or partial elected-remote history fall
// through to a legacy remote that still contains the requested checkpoint.
func (s *GitStore) getCheckpointFetchingTree(ctx context.Context, checkpointID id.CheckpointID) (*FetchingTree, error) {
	trees, err := s.getSessionsBranchTrees(ctx)
	if err != nil {
		return nil, err
	}
	for _, entry := range trees {
		fetchingTree := NewFetchingTree(ctx, entry.tree, s.repo.Storer, s.blobFetcher)
		checkpointTree, treeErr := fetchingTree.Tree(checkpointID.Path())
		if treeErr == nil {
			if !entry.local(s.refs.Read) {
				// The wrong-tier hazard made observable: a read served by a
				// remote-tracking tier instead of the local primary is
				// legitimate (legacy data, stale local branch) but must be
				// diagnosable when it is not.
				logging.Debug(ctx, "checkpoint read served from a remote-tracking tier",
					slog.String("checkpoint_id", checkpointID.String()),
					slog.String("ref", entry.ref.String()))
			}
			return checkpointTree, nil
		}
	}
	return nil, ErrCheckpointNotFound
}

// ErrLegacyCheckpointDiverged reports that the local v1 branch and a
// remote-tracking copy of it both changed a checkpoint since they split, so
// neither copy can be taken as the checkpoint's current state.
var ErrLegacyCheckpointDiverged = errors.New("the checkpoint changed on both the local and a remote-tracking " +
	paths.MetadataBranchName + " branch since they split, so it is not copied into its own ref; " +
	"either copy would hide the other's sessions")

// LegacyCheckpointDivergedError is ErrLegacyCheckpointDiverged for one
// checkpoint, naming the two v1 refs whose copies both changed it, in read
// precedence.
type LegacyCheckpointDivergedError struct {
	CheckpointID id.CheckpointID
	Refs         [2]plumbing.ReferenceName
}

func (e *LegacyCheckpointDivergedError) Error() string {
	return fmt.Sprintf("checkpoint %s on %s and %s: %v", e.CheckpointID, e.Refs[0], e.Refs[1], ErrLegacyCheckpointDiverged)
}

func (e *LegacyCheckpointDivergedError) Unwrap() error { return ErrLegacyCheckpointDiverged }

// checkpointSubtreeHash returns the hash of checkpointID's subtree as a copy
// from v1 into its own ref takes it. It considers the same tiers as reads (see
// getSessionsBranchTrees), but where reads stop at the first tier holding the
// checkpoint, this takes the tier that changed it last. Under git-refs nothing
// advances the local branch while a plain git fetch still advances its
// remote-tracking copy, and a stale copy, once pushed as the checkpoint's ref,
// hides newer sessions from every clone that reads refs first. When two tiers
// both changed the checkpoint since their merge base, it returns
// ErrLegacyCheckpointDiverged.
func (s *GitStore) checkpointSubtreeHash(ctx context.Context, checkpointID id.CheckpointID) (plumbing.Hash, error) {
	trees, err := s.getSessionsBranchTrees(ctx)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	picked, _, err := s.pickCheckpointCopy(ctx, trees, checkpointID, mergeBases)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return picked.subtree, nil
}

// pickCheckpointCopy is checkpointSubtreeHash over trees already resolved, so a
// caller visiting many checkpoints resolves the tiers once. When two tiers both
// changed the checkpoint it returns ErrLegacyCheckpointDiverged together with
// those two copies, in read precedence.
func (s *GitStore) pickCheckpointCopy(ctx context.Context, trees []metadataTree, checkpointID id.CheckpointID, bases mergeBaseFunc) (picked *checkpointCopy, diverged [2]*checkpointCopy, err error) {
	for _, entry := range trees {
		subtree, ok := s.subtreeIn(ctx, entry.tree, checkpointID)
		if !ok {
			continue
		}
		candidate := &checkpointCopy{ref: entry.ref, commit: entry.commit, subtree: subtree}
		if picked == nil {
			picked = candidate
			continue
		}
		if picked.subtree == candidate.subtree {
			continue
		}
		later, err := s.laterCheckpointCopy(ctx, checkpointID, picked, candidate, bases)
		if errors.Is(err, ErrLegacyCheckpointDiverged) {
			return nil, [2]*checkpointCopy{picked, candidate}, err
		}
		if err != nil {
			return nil, diverged, err
		}
		picked = later
	}
	if picked == nil {
		return nil, diverged, ErrCheckpointNotFound
	}
	return picked, diverged, nil
}

// mergeBaseFunc returns the merge bases of two v1 tips. A caller comparing
// many checkpoints passes a cached one, since every checkpoint compares the
// same tips.
type mergeBaseFunc func(a, b *object.Commit) ([]*object.Commit, error)

func mergeBases(a, b *object.Commit) ([]*object.Commit, error) {
	return a.MergeBase(b) //nolint:wrapcheck // the caller wraps it with both refs
}

// checkpointCopy is one v1 tier's copy of a checkpoint.
type checkpointCopy struct {
	ref     plumbing.ReferenceName
	commit  *object.Commit
	subtree plumbing.Hash
}

// laterCheckpointCopy returns whichever of a and b holds the checkpoint as last
// changed: the other must still hold it as it was at every merge base of the
// two commits. Otherwise both changed it, and it returns
// ErrLegacyCheckpointDiverged.
func (s *GitStore) laterCheckpointCopy(ctx context.Context, checkpointID id.CheckpointID, a, b *checkpointCopy, mergeBase mergeBaseFunc) (*checkpointCopy, error) {
	bases, err := mergeBase(a.commit, b.commit)
	if err != nil {
		return nil, fmt.Errorf("merge base of %s and %s: %w", a.ref, b.ref, err)
	}
	aUnchanged, bUnchanged := len(bases) > 0, len(bases) > 0
	for _, base := range bases {
		tree, err := base.Tree()
		if err != nil {
			return nil, fmt.Errorf("read %s tree at merge base %s: %w", paths.MetadataBranchName, base.Hash, err)
		}
		atBase, ok := s.subtreeIn(ctx, tree, checkpointID)
		if !ok {
			atBase = plumbing.ZeroHash
		}
		aUnchanged = aUnchanged && a.subtree == atBase
		bUnchanged = bUnchanged && b.subtree == atBase
	}
	switch {
	case aUnchanged:
		return b, nil
	case bUnchanged:
		return a, nil
	default:
		return nil, &LegacyCheckpointDivergedError{CheckpointID: checkpointID, Refs: [2]plumbing.ReferenceName{a.ref, b.ref}}
	}
}

// subtreeIn returns checkpointID's subtree hash in a metadata branch root tree,
// resolved like reads (see getCheckpointFetchingTree).
func (s *GitStore) subtreeIn(ctx context.Context, root *object.Tree, checkpointID id.CheckpointID) (plumbing.Hash, bool) {
	subtree, err := NewFetchingTree(ctx, root, s.repo.Storer, s.blobFetcher).Tree(checkpointID.Path())
	if err != nil {
		return plumbing.ZeroHash, false
	}
	return subtree.Hash(), true
}

// getSessionsBranchTree returns the first available committed metadata tree. See
// getSessionsBranchTrees for the precedence and recovery it delegates to.
func (s *GitStore) getSessionsBranchTree(ctx context.Context) (*object.Tree, error) {
	trees, err := s.getSessionsBranchTrees(ctx)
	if err != nil {
		return nil, err
	}
	return trees[0].tree, nil
}

// getSessionsBranchTrees returns every available committed metadata tree in read
// precedence: refs.Read first, then each checkpoint read candidate's
// remote-tracking ref for Primary when ReadBootstrappableFromRemote is true
// (legacy origin-only when no chain was injected). Trees pointing at the same
// commit are deduplicated. Resolving several — and selecting by requested
// checkpoint downstream — lets a local orphan or a partial elected-remote history
// fall through to a candidate that still holds the checkpoint. The candidate reads
// are pure: the chain never seeds or advances local refs.
//
// When no candidate carries checkpoint data and a metadata-branch fetcher is
// wired, the branch is fetched once from the configured checkpoint remote and the
// candidates are resolved again. That tier matters for a fresh clone of a repo
// whose checkpoints live on a dedicated checkpoint_remote: the branch is absent
// locally and origin never received it, so without the fetch every committed
// checkpoint reads as "not found" with no way to recover.
//
// The trigger is "no candidate holds data", not merely "no candidate resolved": a
// local orphan carrying nothing but initialization artifacts is, to a reader,
// indistinguishable from no branch at all, but it makes a ref resolve and would
// otherwise mask the miss and leave the real checkpoints permanently unreachable.
//
// Ordering is local-then-network by construction — candidates are free ref reads,
// the fetch is not — and tryFetchMetadataBranch latches one attempt per store, so
// N candidates across repeated entries still pay at most one fetch.
func (s *GitStore) getSessionsBranchTrees(ctx context.Context) ([]metadataTree, error) {
	trees, firstErr := s.resolveSessionsBranchTrees()
	if anyTreeHasCheckpointData(trees) {
		return trees, nil
	}
	if s.tryFetchMetadataBranch(ctx) {
		fetched, fetchedErr := s.resolveSessionsBranchTrees()
		if len(fetched) > 0 {
			return fetched, nil
		}
		if firstErr == nil {
			firstErr = fetchedErr
		}
	}
	if len(trees) == 0 {
		if !s.refs.ReadBootstrappableFromRemote() {
			return nil, fmt.Errorf("sessions ref %s not found: %w", s.refs.Read, firstErr)
		}
		return nil, fmt.Errorf("sessions branch not found: %w", firstErr)
	}
	// Unrecovered but resolvable: return what is there rather than firstErr.
	// Callers such as List treat a data-free tree as an empty result, so
	// surfacing a transport error here would turn an offline read into a hard
	// failure.
	return trees, nil
}

// anyTreeHasCheckpointData reports whether any candidate tree holds checkpoint
// data, generalizing treeHasCheckpointData's single-tree question to the
// candidate chain.
func anyTreeHasCheckpointData(trees []metadataTree) bool {
	for _, entry := range trees {
		if treeHasCheckpointData(entry.tree) {
			return true
		}
	}
	return false
}

// resolveSessionsBranchTrees resolves each read candidate's ref and loads its root
// tree, deduplicated by commit. Purely local: no network. The returned error is
// advisory — the first resolution failure — and is only fatal to the caller when
// no tree resolved at all.
// metadataTree is one resolved read-candidate tree together with the ref it
// came from, so consumers can report WHICH tier served a read — the risk the
// chain carries is a wrong-tier read going unnoticed, and "silently" is the
// part observability removes.
type metadataTree struct {
	tree   *object.Tree
	commit *object.Commit
	ref    plumbing.ReferenceName
}

// local reports whether this tree came from the local read ref rather than a
// remote-tracking tier.
func (m metadataTree) local(readRef plumbing.ReferenceName) bool {
	return m.ref == readRef
}

func (s *GitStore) resolveSessionsBranchTrees() ([]metadataTree, error) {
	refNames := []plumbing.ReferenceName{s.refs.Read}
	if s.refs.ReadBootstrappableFromRemote() {
		remotes := s.readRemotes
		if len(remotes) == 0 {
			remotes = []string{"origin"}
		}
		for _, remoteName := range remotes {
			refNames = append(refNames, plumbing.NewRemoteReferenceName(remoteName, s.refs.Primary.Short()))
		}
	}

	trees := make([]metadataTree, 0, len(refNames))
	kept := make([]*object.Commit, 0, len(refNames))
	seen := make(map[plumbing.Hash]struct{}, len(refNames))
	var firstErr error
	for _, refName := range refNames {
		ref, err := s.repo.Reference(refName, true)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if _, ok := seen[ref.Hash()]; ok {
			continue
		}
		commit, err := s.repo.CommitObject(ref.Hash())
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("failed to get commit object for %s: %w", refName, err)
			}
			continue
		}
		// A candidate whose commit is an ancestor of an already-kept tree
		// contributes nothing: every checkpoint in it is in the descendant.
		// This is the common shape — the local branch ahead of a tracking
		// ref — and skipping it saves consumers a full duplicate shard walk
		// on every List. Best-effort: an ancestry-check error keeps the tree
		// (a duplicate walk is cheaper than a missed checkpoint).
		if treeIsAncestorOfKept(commit, kept) {
			continue
		}
		tree, err := commit.Tree()
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("failed to get commit tree for %s: %w", refName, err)
			}
			continue
		}
		seen[ref.Hash()] = struct{}{}
		kept = append(kept, commit)
		trees = append(trees, metadataTree{tree: tree, commit: commit, ref: refName})
	}
	return trees, firstErr
}

// treeIsAncestorOfKept reports whether commit is an ancestor of (or equal to)
// any already-kept candidate commit. Errors read as false — keep the tree.
func treeIsAncestorOfKept(commit *object.Commit, kept []*object.Commit) bool {
	for _, k := range kept {
		if ancestor, err := commit.IsAncestor(k); err == nil && ancestor {
			return true
		}
	}
	return false
}

// treeHasCheckpointData reports whether a metadata branch root tree holds
// anything beyond orphan-initialization artifacts. It mirrors
// strategy.metadataBranchHasData, which decides the same question when healing
// an un-initialized orphan; the two must agree on what "un-initialized" means or
// enable and read disagree about whether a branch is worth recovering.
func treeHasCheckpointData(tree *object.Tree) bool {
	if tree == nil {
		return false
	}
	for _, entry := range tree.Entries {
		if entry.Name != vercelconfig.FileName {
			return true
		}
	}
	return false
}

// tryFetchMetadataBranch runs the injected metadata-branch fetcher at most once
// per store, reporting whether it succeeded. The once-per-store latch matters:
// a single command re-enters getSessionsBranchTree several times (List, then
// getFetchingTree for each read), so without it a repo the fetch cannot recover
// — remote has no v1, is unreachable, or refuses auth — would re-pay the whole
// fetch budget on every entry.
func (s *GitStore) tryFetchMetadataBranch(ctx context.Context) bool {
	if s.metadataBranchFetcher == nil || s.metadataBranchFetchTried {
		return false
	}
	s.metadataBranchFetchTried = true
	if err := s.metadataBranchFetcher(ctx); err != nil {
		logging.Debug(ctx, "sessions branch: checkpoint remote fetch failed",
			slog.String("ref", s.refs.Read.String()),
			slog.String("error", err.Error()),
		)
		return false
	}
	return true
}

// CreateBlobFromContent creates a blob object from in-memory content.
// Exported for use by strategy package (session_test.go)
func CreateBlobFromContent(repo *git.Repository, content []byte) (plumbing.Hash, error) {
	obj := repo.Storer.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	obj.SetSize(int64(len(content)))

	writer, err := obj.Writer()
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to get object writer: %w", err)
	}

	_, err = writer.Write(content)
	if err != nil {
		_ = writer.Close()
		return plumbing.ZeroHash, fmt.Errorf("failed to write blob content: %w", err)
	}
	if err := writer.Close(); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to close blob writer: %w", err)
	}

	hash, err := repo.Storer.SetEncodedObject(obj)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to store blob object: %w", err)
	}
	return hash, nil
}

// copyEntireMetadataDir copies a session's metadata directory under .entire to
// the checkpoint path. metadataDir is the repo-relative path
// (.entire/metadata/<session>); the walk goes through the shared .entire root,
// so a symlink planted under it cannot redirect a read outside .entire.
func (s *treeWriter) copyEntireMetadataDir(ctx context.Context, metadataDir, sessionDir string, entries map[string]object.TreeEntry) error {
	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", paths.EntireDir, err)
	}
	dirName, err := entiredir.Name(metadataDir)
	if err != nil {
		return fmt.Errorf("failed to resolve metadata directory: %w", err)
	}
	return s.copyMetadataDir(ctx, root, dirName, sessionDir, entries)
}

// copyMetadataDir copies all files from dirName within root to the checkpoint
// path. Used to include additional metadata files like task checkpoints,
// subagent transcripts, etc.
func (s *treeWriter) copyMetadataDir(ctx context.Context, root *os.Root, dirName, sessionDir string, entries map[string]object.TreeEntry) error {
	// WalkDirNoSymlinks, not fs.WalkDir: it refuses a symlink at the walk root
	// as well as beneath it. fs.WalkDir stats its root (following a link) and
	// only lstats what is below, so a callback symlink guard never covers
	// dirName itself — a symlinked metadata directory would be descended into
	// and its target's contents redacted, committed, and pushed.
	err := osroot.WalkDirNoSymlinks(root, dirName, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			return nil
		}

		// Skip the residue of an interrupted atomic write: jsonutil.CreateTempIn
		// places its temp file beside its target, and an orphan left by a hook
		// killed mid-write would otherwise be redacted, committed, and pushed.
		if jsonutil.IsTempName(d.Name()) {
			return nil
		}

		// Get relative path within metadata dir
		relPath, err := filepath.Rel(dirName, name)
		if err != nil {
			return fmt.Errorf("failed to get relative path for %s: %w", name, err)
		}

		// Prevent path traversal via unexpected relative paths outside the metadata dir.
		if paths.IsRelativeTraversal(relPath) {
			return fmt.Errorf("path traversal detected: %s", relPath)
		}

		// Create blob from file with regex-only secrets redaction (the
		// eight always-on/opt-in layers).
		// Post-commit emits regex-only blobs; the pre-push rewrite
		// (strategy/manual_commit_opf_rewrite.go) walks the resulting
		// tree, re-redacts these blobs with OPF when enabled, and
		// rewrites entire/checkpoints/v1 into OPF-applied (9-layer)
		// commits before they leave the local machine.
		// No prefix cache here: this path is unreachable in production (no
		// production WriteOptions sets MetadataDir) and relPath is not
		// session-scoped, so it would key every session to one slot.
		blobHash, mode, err := createRedactedBlobFromFile(ctx, s.repo, root, name, relPath)
		if err != nil {
			return fmt.Errorf("failed to create blob for %s: %w", name, err)
		}

		// Store at checkpoint path (use forward slashes for git tree compatibility on Windows)
		fullPath := checkpointSubtreePath(sessionDir, filepath.ToSlash(relPath))
		entries[fullPath] = object.TreeEntry{
			Name: fullPath,
			Mode: mode,
			Hash: blobHash,
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to walk metadata directory: %w", err)
	}
	return nil
}

// createRedactedBlobFromFile reads a file, applies the regex-only redaction
// pipeline (the eight always-on/opt-in layers), and creates a git blob. Used
// by committed-checkpoint writes at post-commit time. The OpenAI Privacy
// Filter is intentionally NOT run here — OPF lives in the pre-push rewrite
// path (strategy/manual_commit_opf_rewrite.go), which re-redacts the
// regex-only blobs into OPF-applied (9-layer) commits before they leave the
// local machine.
// JSONL files get JSONL-aware redaction; all other files get plain byte redaction.
func createRedactedBlobFromFile(ctx context.Context, repo *git.Repository, root *os.Root, name, treePath string) (plumbing.Hash, filemode.FileMode, error) {
	info, err := osroot.LstatNoSymlinks(root, name)
	if err != nil {
		return plumbing.ZeroHash, 0, fmt.Errorf("failed to stat file: %w", err)
	}

	mode := filemode.Regular
	if info.Mode()&0o111 != 0 {
		mode = filemode.Executable
	}

	content, err := entiredir.ReadFile(root, name)
	if err != nil {
		return plumbing.ZeroHash, 0, fmt.Errorf("failed to read file: %w", err)
	}

	// Skip redaction for binary files — they can't contain text secrets and
	// running string replacement on them would corrupt the data.
	if isBin, binErr := binary.IsBinary(bytes.NewReader(content)); binErr == nil && !isBin {
		content, err = RedactBlobBytes(ctx, content, treePath, false)
		if err != nil {
			return plumbing.ZeroHash, 0, err
		}
	}

	hash, err := CreateBlobFromContent(repo, content)
	if err != nil {
		return plumbing.ZeroHash, 0, fmt.Errorf("failed to create blob: %w", err)
	}
	return hash, mode, nil
}

// RedactBlobBytes redacts a single blob's content given its tree path.
// JSON-shaped files (.jsonl or .json) get JSON-aware redaction (falling
// back to plain bytes on parse failure so regex/credential layers
// still apply); other files get plain byte redaction. When
// usePrivacyFilter is true the full 9-layer pipeline (the eight regex
// layers plus OPF) runs; otherwise just the eight regex layers.
//
// Returns an error wrapping redact.ErrScannerDegraded (content nil) when
// the sole configured scanner degraded on a JSON-shaped blob — callers
// must match it with errors.Is and fail the write rather than fall back
// to under-scanned plain redaction.
//
// .json is handled alongside .jsonl because checkpoint metadata files
// (metadata.json, per-session metadata.json) carry free-form fields
// like Summary.Intent / Summary.Outcome / ReviewPrompt that can
// contain PII the regex layers miss. The JSON-aware redactor extracts
// string leaves and applies OPF only to those, preserving the JSON
// structure.
//
// Post-commit condensation uses false (fast path). The pre-push
// rewrite does NOT come through here — it batches all blobs through
// redact.BatchBytesWithPrivacyFilter, which fails closed on an
// enabled-but-no-categories OPF config; the true path below silently
// falls back to regex-only in that state, so it must not be wired
// into any flow that stamps the Entire-OPF-Applied trailer.
func RedactBlobBytes(ctx context.Context, content []byte, treePath string, usePrivacyFilter bool) ([]byte, error) {
	if strings.HasSuffix(treePath, ".jsonl") || strings.HasSuffix(treePath, ".json") {
		var (
			redacted redact.RedactedBytes
			err      error
		)
		if usePrivacyFilter {
			redacted, err = redact.JSONLBytesWithPrivacyFilter(ctx, content)
		} else {
			redacted, err = redact.JSONLBytes(content)
		}
		if err == nil {
			return redacted.Bytes(), nil
		}
		// ErrRedactionIncomplete is not a parse failure: the content parsed and
		// redaction flagged a leaf it could not rewrite, so the plain-bytes
		// fallback would ship exactly that leaf. Fail the write instead.
		if errors.Is(err, redact.ErrScannerDegraded) || errors.Is(err, redact.ErrRedactionIncomplete) {
			return nil, fmt.Errorf("redact %s: %w", treePath, err)
		}
		// JSONL parse failed — fall through to plain bytes.
	}
	if usePrivacyFilter {
		return redact.BytesWithPrivacyFilter(ctx, content), nil
	}
	return redact.Bytes(content), nil
}

// GetGitAuthorFromRepo retrieves the git user.name and user.email,
// checking both the repository-local config and the global ~/.gitconfig.
func GetGitAuthorFromRepo(repo *git.Repository) (name, email string) {
	// ConfigScoped merges local + global (local wins), matching git's own resolution.
	// Uses the ConfigLoader plugin registered in configloader.go (a symlink-following
	// Auto loader; importing go-git/v6/x/plugin registers go-git's default, which we
	// override there so global config behind a symlinked ~/.config is still read).
	if cfg, err := repo.ConfigScoped(config.GlobalScope); err == nil {
		name = cfg.User.Name
		email = cfg.User.Email
	}

	// If not found in local config, try global config
	if name == "" || email == "" {
		//nolint:staticcheck // the v6 is not yet released, revisit once it is.
		globalCfg, err := config.LoadConfig(config.GlobalScope)
		if err == nil {
			if name == "" {
				name = globalCfg.User.Name
			}
			if email == "" {
				email = globalCfg.User.Email
			}
		}
	}

	// Provide sensible defaults if git user is not configured
	if name == "" {
		name = "Unknown"
	}
	if email == "" {
		email = "unknown@local"
	}

	return name, email
}

// CreateCommit creates a git commit object with the given tree, parent, message, and author.
// If parentHash is ZeroHash, the commit is created without a parent (orphan commit).
func CreateCommit(ctx context.Context, repo *git.Repository, treeHash, parentHash plumbing.Hash, message, authorName, authorEmail string) (plumbing.Hash, error) {
	now := time.Now()
	sig := object.Signature{
		Name:  authorName,
		Email: authorEmail,
		When:  now,
	}

	commit := &object.Commit{
		TreeHash:  treeHash,
		Author:    sig,
		Committer: sig,
		Message:   message,
	}

	if parentHash != plumbing.ZeroHash {
		commit.ParentHashes = []plumbing.Hash{parentHash}
	}

	SignCommitBestEffort(ctx, commit)

	obj := repo.Storer.NewEncodedObject()
	if err := commit.Encode(obj); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to encode commit: %w", err)
	}

	hash, err := repo.Storer.SetEncodedObject(obj)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to store commit: %w", err)
	}

	return hash, nil
}

// SignCommitBestEffort signs the commit using an on-demand object signer.
// If signing is disabled, no signer can be created, or signing fails, the commit
// is left unsigned and the error is logged.
func SignCommitBestEffort(ctx context.Context, commit *object.Commit) {
	if !settings.IsSignCheckpointCommitsEnabled(ctx) {
		return
	}

	signer, ok := objectSignerLoader(ctx)
	if !ok {
		return
	}

	if signer == nil {
		return
	}

	encoded := &plumbing.MemoryObject{}
	var err error
	if err = commit.EncodeWithoutSignature(encoded); err != nil {
		logging.Warn(ctx, "failed to encode commit for signing", slog.String("error", err.Error()))
		return
	}

	r, err := encoded.Reader()
	if err != nil {
		logging.Warn(ctx, "failed to read encoded commit", slog.String("error", err.Error()))
		return
	}
	defer r.Close()

	sig, err := signer.Sign(ctx, r)
	if err != nil {
		logging.Warn(ctx, "failed to sign commit", slog.String("error", err.Error()))
		return
	}

	commit.Signature = string(sig)
}

// readTranscriptFromTree reads a transcript from a git tree, handling both chunked and non-chunked formats.
// It checks for chunk files first (.001, .002, etc.), then falls back to the base file.
// The agentType is used for reassembling chunks in the correct format.
func readTranscriptFromTree(ctx context.Context, tree *FetchingTree, agentType types.AgentType) ([]byte, error) {
	// Collect all transcript-related files
	var chunkFiles []string
	var hasBaseFile bool

	for _, entry := range tree.RawEntries() {
		if entry.Name == paths.TranscriptFileName || entry.Name == paths.TranscriptFileNameLegacy {
			hasBaseFile = true
		}
		// Check for chunk files (full.jsonl.001, full.jsonl.002, etc.)
		if strings.HasPrefix(entry.Name, paths.TranscriptFileName+".") {
			idx := agent.ParseChunkIndex(entry.Name, paths.TranscriptFileName)
			if idx > 0 {
				chunkFiles = append(chunkFiles, entry.Name)
			}
		}
	}

	// If we have chunk files, read and reassemble them
	if len(chunkFiles) > 0 {
		// Sort chunk files by index
		chunkFiles = agent.SortChunkFiles(chunkFiles, paths.TranscriptFileName)

		// Check if base file should be included as chunk 0.
		// NOTE: This assumes the chunking convention where the unsuffixed file
		// (full.jsonl) is chunk 0, and numbered files (.001, .002) are chunks 1+.
		if hasBaseFile {
			chunkFiles = append([]string{paths.TranscriptFileName}, chunkFiles...)
		}

		chunks := make([][]byte, 0, len(chunkFiles))
		for _, chunkFile := range chunkFiles {
			file, err := tree.File(chunkFile)
			if err != nil {
				logging.Warn(ctx, "failed to read transcript chunk file from tree",
					slog.String("chunk_file", chunkFile),
					slog.String("error", err.Error()),
				)
				continue
			}
			content, err := readTranscriptFile(file)
			if err != nil {
				logging.Warn(ctx, "failed to read transcript chunk contents",
					slog.String("chunk_file", chunkFile),
					slog.String("error", err.Error()),
				)
				continue
			}
			chunks = append(chunks, content)
		}

		if len(chunks) > 0 {
			result, err := agent.ReassembleTranscript(chunks, agentType)
			if err != nil {
				return nil, fmt.Errorf("failed to reassemble transcript: %w", err)
			}
			return result, nil
		}
	}

	// Fall back to reading base file (non-chunked or backwards compatibility)
	if file, err := tree.File(paths.TranscriptFileName); err == nil {
		if content, err := readTranscriptFile(file); err == nil {
			return content, nil
		}
	}

	// Try legacy filename
	if file, err := tree.File(paths.TranscriptFileNameLegacy); err == nil {
		if content, err := readTranscriptFile(file); err == nil {
			return content, nil
		}
	}

	return nil, nil
}

// readTranscriptFile keeps large transcript blobs as bytes throughout the read.
// File.Contents grows a buffer and copies it to a string, which callers then
// copy back to bytes. Reserve the known blob size plus ReadFrom's minimum
// spare capacity so its final EOF probe does not double the whole buffer.
func readTranscriptFile(file *object.File) (content []byte, err error) {
	reader, err := file.Reader()
	if err != nil {
		return nil, fmt.Errorf("open transcript blob: %w", err)
	}
	defer func() {
		if closeErr := reader.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close transcript blob: %w", closeErr)
		}
	}()

	var buf bytes.Buffer
	// Transcripts written by older CLIs can exceed MaxChunkSize without being chunked. Bound
	// only the upfront allocation hint at 1 GiB; larger blobs still grow incrementally.
	if file.Size >= 0 && file.Size <= 1<<30 {
		buf.Grow(int(file.Size) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(reader); err != nil {
		return nil, fmt.Errorf("read transcript blob: %w", err)
	}
	return buf.Bytes(), nil
}

func transcriptBlobHashesFromTreeEntries(entries []object.TreeEntry) []plumbing.Hash {
	hashesByName := make(map[string]plumbing.Hash)
	var chunkFiles []string
	var baseHash plumbing.Hash
	var legacyHash plumbing.Hash
	hasBaseFile := false
	hasLegacyFile := false

	for _, entry := range entries {
		if !entry.Mode.IsFile() {
			continue
		}
		switch {
		case entry.Name == paths.TranscriptFileName:
			hasBaseFile = true
			baseHash = entry.Hash
			hashesByName[entry.Name] = entry.Hash
		case entry.Name == paths.TranscriptFileNameLegacy:
			hasLegacyFile = true
			legacyHash = entry.Hash
		case strings.HasPrefix(entry.Name, paths.TranscriptFileName+"."):
			if idx := agent.ParseChunkIndex(entry.Name, paths.TranscriptFileName); idx > 0 {
				chunkFiles = append(chunkFiles, entry.Name)
				hashesByName[entry.Name] = entry.Hash
			}
		}
	}

	if len(chunkFiles) > 0 {
		chunkFiles = agent.SortChunkFiles(chunkFiles, paths.TranscriptFileName)
		hashes := make([]plumbing.Hash, 0, len(chunkFiles)+1)
		if hasBaseFile {
			hashes = append(hashes, baseHash)
		}
		for _, chunkFile := range chunkFiles {
			hashes = append(hashes, hashesByName[chunkFile])
		}
		return hashes
	}
	if hasBaseFile {
		return []plumbing.Hash{baseHash}
	}
	if hasLegacyFile {
		return []plumbing.Hash{legacyHash}
	}
	return nil
}

// Author contains author information for a checkpoint.
type Author struct {
	Name  string
	Email string
}

// AuthorReader provides optional checkpoint author lookup. It stays in the
// implementation package: GetCheckpointAuthor is a git-log operation and Author
// is an implementation type, not part of the storage contract.
type AuthorReader interface {
	GetCheckpointAuthor(ctx context.Context, checkpointID id.CheckpointID) (Author, error)
}

// GetCheckpointAuthor retrieves the author of a checkpoint from the configured
// committed-read ref history.
// Finds the commit whose subject matches "Checkpoint: <id>" and returns its author.
// Returns empty Author if the checkpoint is not found or the sessions branch doesn't exist.
// GetCheckpointAuthor consults the same read-candidate chain as content
// reads: the local read ref first, then the read remotes' tracking refs. A
// checkpoint whose commit exists only on a remote tier (a legacy checkpoint
// on origin, or one on the elected sync remote a stale local branch lacks)
// would otherwise show an empty author in explain while its content resolves
// fine through the chain.
func (s *GitStore) GetCheckpointAuthor(ctx context.Context, checkpointID id.CheckpointID) (Author, error) {
	refNames := []plumbing.ReferenceName{s.refs.Read}
	if s.refs.ReadBootstrappableFromRemote() {
		remotes := s.readRemotes
		if len(remotes) == 0 {
			remotes = []string{"origin"}
		}
		for _, remoteName := range remotes {
			refNames = append(refNames, plumbing.NewRemoteReferenceName(remoteName, s.refs.Primary.Short()))
		}
	}
	for _, refName := range refNames {
		author, err := getCheckpointAuthorFromRef(ctx, s.repo, refName, checkpointID)
		if err != nil {
			return Author{}, err
		}
		if author != (Author{}) {
			if refName != s.refs.Read {
				logging.Debug(ctx, "checkpoint author served from a remote-tracking tier",
					slog.String("checkpoint_id", checkpointID.String()),
					slog.String("ref", refName.String()))
			}
			return author, nil
		}
	}
	return Author{}, nil
}

func getCheckpointAuthorFromRef(ctx context.Context, repo *git.Repository, refName plumbing.ReferenceName, checkpointID id.CheckpointID) (Author, error) {
	if err := ctx.Err(); err != nil {
		return Author{}, err //nolint:wrapcheck // Propagating context cancellation
	}

	ref, err := repo.Reference(refName, true)
	if err != nil {
		return Author{}, nil
	}

	// Search for the commit whose subject matches "Checkpoint: <id>"
	targetSubject := "Checkpoint: " + checkpointID.String()

	iter, err := repo.Log(&git.LogOptions{
		From:  ref.Hash(),
		Order: git.LogOrderCommitterTime,
	})
	if err != nil {
		return Author{}, nil
	}
	defer iter.Close()

	var author Author
	err = iter.ForEach(func(c *object.Commit) error {
		if err := ctx.Err(); err != nil {
			return err //nolint:wrapcheck // Propagating context cancellation
		}
		subject := strings.SplitN(c.Message, "\n", 2)[0]
		if subject == targetSubject {
			author = Author{
				Name:  c.Author.Name,
				Email: c.Author.Email,
			}
			return errStopIteration
		}
		return nil
	})

	if err != nil && !errors.Is(err, errStopIteration) {
		return Author{}, nil
	}

	return author, nil
}

// unionLinkedCommits returns existing followed by the entries of added whose
// commit it does not already hold, so rewriting a checkpoint never drops a
// link.
func unionLinkedCommits(existing, added []LinkedCommit) []LinkedCommit {
	out := slices.Clone(existing)
	for _, link := range added {
		if !slices.ContainsFunc(out, func(l LinkedCommit) bool { return l.SHA == link.SHA }) {
			out = append(out, link)
		}
	}
	return out
}

// KeepPreviousCheckpointID returns the previous checkpoint a rewrite of an
// existing session slot stores: the one already stored when it recorded one,
// otherwise the one the rewrite brings. See Metadata.PreviousCheckpointID.
func KeepPreviousCheckpointID(stored, written *id.CheckpointID) *id.CheckpointID {
	if stored != nil {
		return stored
	}
	return written
}

// unionCommitSHAs returns existing followed by the SHAs of added it does not
// already hold, lowercased and without empty entries, so rewriting a
// checkpoint never drops a recorded commit (WriteOptions.WrittenByCommits).
func unionCommitSHAs(existing, added []string) []string {
	out := slices.Clone(existing)
	for _, sha := range added {
		sha = strings.ToLower(strings.TrimSpace(sha))
		if sha != "" && !slices.Contains(out, sha) {
			out = append(out, sha)
		}
	}
	return out
}

// CheckpointsLinkedTo returns the IDs of the listed checkpoints whose
// trailer-less links (LinkedCommits) name commitSHA, in listing order (most
// recent first for List results). It is the reverse of an Entire-Checkpoint
// trailer for commits linked by `entire session attach --commit`; callers
// consult trailers first. WrittenByCommits is never consulted: it records
// where a checkpoint was written and links nothing.
func CheckpointsLinkedTo(infos []CheckpointInfo, commitSHA string) []id.CheckpointID {
	var ids []id.CheckpointID
	for _, info := range infos {
		if linksCommit(info.LinkedCommits, commitSHA) {
			ids = append(ids, info.CheckpointID)
		}
	}
	return ids
}

// linkedStubSkew is how far before a commit a checkpoint linking it may claim
// to have been minted, allowing for clock skew between machines.
const linkedStubSkew = 24 * time.Hour

// CheckpointsLinkedToWithStubs is CheckpointsLinkedTo for a listing that may
// hold names-only stubs (git-refs checkpoints discovered on a remote), whose
// links are unknown until read. A stub minted no earlier than committedAt
// (less linkedStubSkew) is read for its links; an older one predates the commit
// and can't link it. Reads share ListHydrationPassTimeout, and a stub that
// can't be read links nothing.
func CheckpointsLinkedToWithStubs(ctx context.Context, reader interface {
	Read(ctx context.Context, checkpointID id.CheckpointID) (*CheckpointSummary, error)
}, infos []CheckpointInfo, commitSHA string, committedAt time.Time) []id.CheckpointID {
	passCtx, cancel := context.WithTimeout(ctx, ListHydrationPassTimeout)
	defer cancel()
	since := committedAt.Add(-linkedStubSkew)
	// A checkpoint ID dated in the future can't be a real attach; its ID is
	// chosen by whoever pushed it, and as "most recent" it would always win.
	latest := time.Now().Add(linkedStubSkew)
	var ids []id.CheckpointID
	for _, info := range infos {
		if info.CreatedAt.After(latest) {
			continue
		}
		links := info.LinkedCommits
		if info.ListedStub && !info.CreatedAt.Before(since) && passCtx.Err() == nil {
			readCtx, readCancel := context.WithTimeout(passCtx, ListHydrationTimeout)
			if summary, err := reader.Read(readCtx, info.CheckpointID); err == nil && summary != nil {
				links = summary.LinkedCommits
			}
			readCancel()
		}
		if linksCommit(links, commitSHA) {
			ids = append(ids, info.CheckpointID)
		}
	}
	return ids
}

func linksCommit(links []LinkedCommit, commitSHA string) bool {
	return slices.ContainsFunc(links, func(l LinkedCommit) bool { return l.SHA == commitSHA })
}
