package cli

import (
	"context"
	"encoding/json"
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
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/cmd/entire/cli/worktreedir"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// PrePromptState stores the state captured before a user prompt
type PrePromptState struct {
	SessionID string `json:"session_id"`
	// Timestamp is when the snapshot was taken, or, for a prompt sent while
	// the last turn never ended, when that turn's was (interruptedTurnBaseline).
	// Turn end checks other sessions' turns for overlap from it (statusClaim).
	Timestamp      string   `json:"timestamp"`
	UntrackedFiles []string `json:"untracked_files"`

	// UntrackedScanSkipped records that the pre-prompt untracked scan failed
	// (e.g. the status walk breached its wall-clock budget). Turn-end must
	// then skip new-file detection entirely: with no baseline, every
	// untracked file in the worktree would be misreported as created by this
	// turn.
	UntrackedScanSkipped bool `json:"untracked_scan_skipped,omitempty"`

	// UntrackedFileStats records the size and modification time of each
	// regular file in UntrackedFiles. Turn-end compares them to find
	// pre-existing untracked files the turn changed: git status reports those
	// as untracked both before and after, and an edit made through a shell
	// command is never named in the transcript. Absent in state written by
	// older versions, which then detect no such changes.
	UntrackedFileStats map[string]UntrackedFileStat `json:"untracked_file_stats,omitempty"`

	// DirtyTrackedFileStats records the stat of each tracked file git status
	// reported as modified, added or deleted when the prompt started (the zero
	// stat for one absent from the worktree). git status keeps listing such a
	// file at turn end whether or not the turn touched it, so turn end leaves
	// it out while its stat still matches (#3011). Absent in state written by
	// older versions, and missing files the bounded stat pass left out; those
	// count as changed, as before.
	DirtyTrackedFileStats map[string]UntrackedFileStat `json:"dirty_tracked_file_stats,omitempty"`

	// TranscriptOffset is the unified transcript position when this state was captured.
	// For Claude Code (JSONL), this is the line count.
	// For Gemini CLI (JSON), this is the message count.
	// Zero means not set or session just started.
	TranscriptOffset int `json:"transcript_offset,omitempty"`

	// NamedFilesOffset is where turn end reads the files the transcript
	// names from, when that is not TranscriptOffset: a prompt sent while the
	// last turn never ended keeps that turn's position, so the files the
	// unfinished turn named still count as named (interruptedTurnBaseline).
	// Nil means TranscriptOffset.
	NamedFilesOffset *int `json:"named_files_offset,omitempty"`

	// LastTranscriptIdentifier is the agent-specific identifier at the transcript position.
	// UUID for Claude Code, message ID for Gemini CLI. Optional metadata.
	LastTranscriptIdentifier string `json:"last_transcript_identifier,omitempty"`

	// Deprecated: StartMessageIndex is the old Gemini-specific field.
	// Migrated to TranscriptOffset on load.
	StartMessageIndex int `json:"start_message_index,omitempty"`

	// Deprecated: StepTranscriptStart is the old Claude-specific field.
	// Migrated to TranscriptOffset on load.
	StepTranscriptStart int `json:"step_transcript_start,omitempty"`

	// Deprecated: LastTranscriptLineCount is the oldest name for transcript position.
	// Migrated to TranscriptOffset on load.
	LastTranscriptLineCount int `json:"last_transcript_line_count,omitempty"`

	// TokenBaseline is an opaque, agent-defined token position captured at turn
	// start for OutOfBandTokenSource agents (currently Antigravity). At TurnEnd
	// the lifecycle passes it back to CalculateTokenUsageSince to compute the
	// checkpoint-scoped token delta. Empty for agents with transcript-embedded
	// token data.
	TokenBaseline json.RawMessage `json:"token_baseline,omitempty"`
}

// PreUntrackedFiles returns the untracked files list, or nil if the receiver is nil.
// This nil-vs-empty distinction lets DetectFileChanges know whether to skip new-file detection.
// When the receiver is non-nil but UntrackedFiles is nil (e.g., old state files deserialized with
// "untracked_files": null), returns an empty non-nil slice so that all current untracked files
// are correctly treated as new.
func (s *PrePromptState) PreUntrackedFiles() []string {
	if s == nil {
		return nil
	}
	if s.UntrackedFiles == nil {
		return []string{}
	}
	return s.UntrackedFiles
}

// UntrackedFileStat is enough of a file's metadata to tell whether it changed,
// without hashing its content on every prompt: the stat fields git's index
// compares for the same purpose. Inode and ChangeTime are zero where the
// platform does not expose them (see fileChangeStamp). Recorded for untracked
// files and for tracked files that were already dirty.
type UntrackedFileStat struct {
	Size       int64  `json:"size"`
	ModTime    int64  `json:"mod_time_ns"`
	Inode      uint64 `json:"ino,omitempty"`
	ChangeTime int64  `json:"ctime_ns,omitempty"`
}

// Limits on each prompt-start stat pass (untracked files, dirty tracked
// files), which run inside UserPromptSubmit and so delay every prompt. Above
// maxUntrackedFileStats files no stats are recorded; past
// untrackedFileStatBudget a pass stops with what it has. Either way turn end
// falls back, for the files left out, to what it did before stats existed:
// it misses edits to such an untracked file, and counts such a tracked file
// as changed.
const (
	maxUntrackedFileStats   = 10_000
	untrackedFileStatBudget = 500 * time.Millisecond
)

// statUntrackedFiles records an UntrackedFileStat for each of files that is a
// regular file in the worktree. Fails open: a file it cannot stat is left out
// and simply never reports a change.
func statUntrackedFiles(ctx context.Context, files []string) map[string]UntrackedFileStat {
	return statFilesForState(ctx, "untracked", files, statWorktreeFile)
}

// statDirtyTrackedFiles records an UntrackedFileStat for each of files, the
// tracked files git status reported dirty, with statTrackedFile. A file it
// cannot stat is left out, and so counts as changed at turn end.
func statDirtyTrackedFiles(ctx context.Context, files []string) map[string]UntrackedFileStat {
	return statFilesForState(ctx, "dirty tracked", files, statTrackedFile)
}

// interruptedTurnBaseline is the dirty-file baseline for a prompt that
// arrives while the session's last turn never ended, as when the user
// interrupted it and the agent sent no Stop: that turn's own baseline, for the
// files git status still lists as dirty. A file the unfinished turn changed
// then reads as changed at the next turn end, which saves it, instead of as
// dirty before this prompt; a file dirty before that turn and unchanged since
// keeps its stat and stays out. Without an earlier snapshot, or one written
// before the baseline existed, every dirty file counts as changed, as before.
//
// The overlap check at the next turn end (statusClaim) starts from when that
// turn started: another session's turn that ran while the unfinished one did
// could have changed a file the carried baseline does not list. And the files
// the next turn end reads from the transcript as named start from that turn's
// position too (PrePromptState.NamedFilesOffset), or a file the unfinished
// turn wrote with its tool during such an overlap would count as one only git
// status shows, and be dropped.
//
// Untracked files do not carry over, as before: one the unfinished turn
// created through a shell command reads as present before this prompt, and
// is saved only if this turn changes it.
func interruptedTurnBaseline(ctx context.Context, sessionID string, dirty []string) interruptedTurn {
	previous, err := LoadPrePromptState(ctx, sessionID)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "state"), "no earlier dirty-file baseline to carry over",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
		return interruptedTurn{}
	}
	if previous == nil {
		return interruptedTurn{}
	}
	var carried interruptedTurn
	for _, file := range dirty {
		if stat, ok := previous.DirtyTrackedFileStats[file]; ok {
			if carried.dirtyTracked == nil {
				carried.dirtyTracked = make(map[string]UntrackedFileStat)
			}
			carried.dirtyTracked[file] = stat
		}
	}
	if !parseCaptureTime(previous.Timestamp).IsZero() {
		carried.since = previous.Timestamp
	}
	carried.namedFilesOffset = previous.NamedFilesOffset
	if carried.namedFilesOffset == nil {
		offset := previous.TranscriptOffset
		carried.namedFilesOffset = &offset
	}
	return carried
}

// offsetBefore returns carried when it lies before current, the new prompt's
// own transcript position, and nil otherwise: the same position adds nothing,
// and a later one belongs to a transcript that has since been replaced.
func offsetBefore(carried *int, current int) *int {
	if carried == nil || *carried >= current {
		return nil
	}
	return carried
}

// namedFilesOffset returns where turn end reads the files the transcript
// names from, given transcriptOffset, the offset resolveTranscriptOffset
// settled on: the carried-over NamedFilesOffset when it lies before that, and
// transcriptOffset otherwise.
func (s *PrePromptState) namedFilesOffset(transcriptOffset int) int {
	if s == nil || s.NamedFilesOffset == nil {
		return transcriptOffset
	}
	return min(*s.NamedFilesOffset, transcriptOffset)
}

// interruptedTurn is what a prompt sent while the session's last turn never
// ended keeps from the snapshot that turn started from: its baseline for the
// files still dirty, when it started ("" if unknown), and where its
// transcript began (CapturePrePromptState keeps that only when it lies before
// the new prompt's own position: an agent that reports no position reads 0
// for both).
type interruptedTurn struct {
	dirtyTracked     map[string]UntrackedFileStat
	since            string
	namedFilesOffset *int
}

// statFilesForState runs one bounded prompt-start stat pass over files (see
// maxUntrackedFileStats). kind names the files in debug logs.
func statFilesForState(ctx context.Context, kind string, files []string, stat worktreeFileStat) map[string]UntrackedFileStat {
	if len(files) == 0 {
		return nil
	}
	logCtx := logging.WithComponent(ctx, "state")
	if len(files) > maxUntrackedFileStats {
		logging.Debug(logCtx, "skipping file stats: too many files",
			slog.String("kind", kind), slog.Int("files", len(files)), slog.Int("limit", maxUntrackedFileStats))
		return nil
	}
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		logging.Debug(logCtx, "skipping file stats: no worktree root",
			slog.String("kind", kind), slog.String("error", err.Error()))
		return nil
	}
	stats, complete := statFilesWithin(repoRoot, files, untrackedFileStatBudget, stat)
	if !complete {
		logging.Debug(logCtx, "file stats stopped at time budget",
			slog.String("kind", kind), slog.Int("files", len(files)), slog.Int("recorded", len(stats)))
	}
	return stats
}

// worktreeFileStat stats file, a repo-relative path, under repoRoot. ok is
// false when it records nothing for the file.
type worktreeFileStat func(repoRoot, file string) (stat UntrackedFileStat, ok bool)

// statFilesWithin stats files until budget elapses. complete is false when it
// stopped early; the stats gathered so far are still returned.
func statFilesWithin(repoRoot string, files []string, budget time.Duration, stat worktreeFileStat) (stats map[string]UntrackedFileStat, complete bool) {
	deadline := time.Now().Add(budget)
	stats = make(map[string]UntrackedFileStat, len(files))
	for _, file := range files {
		if time.Now().After(deadline) {
			return stats, false
		}
		if s, ok := stat(repoRoot, file); ok {
			stats[file] = s
		}
	}
	return stats, true
}

// ChangedUntrackedFiles returns the files in UntrackedFileStats whose stat
// fields no longer match: pre-existing untracked files changed
// since the prompt started. A file that is gone or no longer a regular file is
// not reported; one that was committed since is reported, and turn-end's
// filterToUncommittedFiles drops it.
func (s *PrePromptState) ChangedUntrackedFiles(repoRoot string) []string {
	if s == nil || len(s.UntrackedFileStats) == 0 {
		return nil
	}
	var changed []string
	for file, before := range s.UntrackedFileStats {
		if now, ok := statWorktreeFile(repoRoot, file); ok && now != before {
			changed = append(changed, file)
		}
	}
	slices.Sort(changed)
	return changed
}

// statWorktreeFile stats file, a repo-relative path, through the worktree root
// without following a final symlink. ok is false unless it is a regular file.
func statWorktreeFile(repoRoot, file string) (UntrackedFileStat, bool) {
	info, err := lstatWorktreeFile(repoRoot, file)
	if err != nil || !info.Mode().IsRegular() {
		return UntrackedFileStat{}, false
	}
	return fileStatOf(info), true
}

// statTrackedFile is statWorktreeFile for a tracked file: a symlink counts too
// (its own stat, not its target's), and a path absent from the worktree, a
// deletion, gets the zero stat. ok is false when the path cannot be checked,
// and for a directory (a submodule), whose own stat does not change when the
// files in it do.
func statTrackedFile(repoRoot, file string) (UntrackedFileStat, bool) {
	info, err := lstatWorktreeFile(repoRoot, file)
	if errors.Is(err, fs.ErrNotExist) {
		return UntrackedFileStat{}, true
	}
	if err != nil || info.IsDir() {
		return UntrackedFileStat{}, false
	}
	return fileStatOf(info), true
}

// errWorktreeFileUnchecked reports that lstatWorktreeFile could not reach the
// file at all, as opposed to finding it absent.
var errWorktreeFileUnchecked = errors.New("worktree file cannot be checked")

// lstatWorktreeFile lstats file, a repo-relative path, through the worktree
// root. Only a missing file yields an error matching fs.ErrNotExist.
func lstatWorktreeFile(repoRoot, file string) (fs.FileInfo, error) {
	root, err := worktreedir.OpenAt(repoRoot)
	if err != nil {
		return nil, errWorktreeFileUnchecked
	}
	name, err := worktreedir.Name(repoRoot, file)
	if err != nil {
		return nil, errWorktreeFileUnchecked
	}
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err //nolint:wrapcheck // callers test for fs.ErrNotExist
	}
	return info, nil
}

func fileStatOf(info fs.FileInfo) UntrackedFileStat {
	inode, changeTime := fileChangeStamp(info)
	return UntrackedFileStat{Size: info.Size(), ModTime: info.ModTime().UnixNano(), Inode: inode, ChangeTime: changeTime}
}

// normalizePrePromptState migrates deprecated fields after loading from JSON.
func (s *PrePromptState) normalizePrePromptState() {
	// Migrate the oldest field to the intermediate field first
	if s.StepTranscriptStart == 0 && s.LastTranscriptLineCount > 0 {
		s.StepTranscriptStart = s.LastTranscriptLineCount
	}
	s.LastTranscriptLineCount = 0

	// Migrate all deprecated fields to the unified TranscriptOffset
	if s.TranscriptOffset == 0 {
		if s.StepTranscriptStart > 0 {
			s.TranscriptOffset = s.StepTranscriptStart
		} else if s.StartMessageIndex > 0 {
			s.TranscriptOffset = s.StartMessageIndex
		}
	}
	s.StepTranscriptStart = 0
	s.StartMessageIndex = 0
}

// unknownSessionID is the fallback session ID used when no session ID is provided.
const unknownSessionID = "unknown"

// CapturePrePromptState captures current untracked files and transcript position before a prompt
// and saves them to a state file.
//
// The agent parameter is used to determine the transcript position via TranscriptAnalyzer.
// If the agent does not implement TranscriptAnalyzer, the transcript offset will be 0.
// The sessionRef parameter is optional — if empty, transcript position won't be captured.
//
// turnRunning is true when the session's last turn never ended (see
// strategy.TurnStartHint): the dirty-file baseline, the time it was taken and
// where the turn's transcript began then carry over from the snapshot that
// turn started from (interruptedTurnBaseline).
//
// Works correctly from any subdirectory within the repository.
func CapturePrePromptState(ctx context.Context, ag agent.Agent, sessionID, sessionRef string, turnRunning bool) error {
	if sessionID == "" {
		sessionID = unknownSessionID
	}

	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID for pre-prompt state: %w", err)
	}

	// Open the shared .entire root and ensure tmp/ exists under it.
	root, err := openTmpDir(ctx)
	if err != nil {
		return err
	}

	// Take the time before the status walk: turn end treats another session
	// that interacted after it as overlapping, so a session whose turn ends
	// during the walk must not fall before it.
	capturedAt := time.Now().UTC()

	// Get list of untracked files (excluding .entire directory itself).
	// Fail open on error: hooks must never break the agent, and the rest of
	// the snapshot (transcript position) is still worth capturing. The
	// skipped-scan marker tells turn-end to disable new-file detection.
	untrackedFiles, dirtyTrackedFiles, scanSkipped := statusFilesOrSkip(ctx)
	timestamp := capturedAt.Format(time.RFC3339Nano)
	var dirtyTrackedStats map[string]UntrackedFileStat
	var namedFilesOffset *int
	if turnRunning {
		carried := interruptedTurnBaseline(ctx, sessionID, dirtyTrackedFiles)
		dirtyTrackedStats, namedFilesOffset = carried.dirtyTracked, carried.namedFilesOffset
		if carried.since != "" {
			timestamp = carried.since
		}
	} else {
		dirtyTrackedStats = statDirtyTrackedFiles(ctx, dirtyTrackedFiles)
	}

	// Get transcript position using TranscriptAnalyzer if available
	var transcriptOffset int
	if analyzer, ok := agent.AsTranscriptAnalyzer(ag); ok && sessionRef != "" {
		pos, posErr := analyzer.GetTranscriptPosition(sessionRef)
		if posErr != nil {
			logging.Warn(logging.WithComponent(ctx, "state"), "failed to get transcript position",
				slog.String("error", posErr.Error()))
		} else {
			transcriptOffset = pos
		}
	}

	// Create state file using os.Root for traversal-resistant write
	state := PrePromptState{
		SessionID:             sessionID,
		Timestamp:             timestamp,
		UntrackedFiles:        untrackedFiles,
		UntrackedScanSkipped:  scanSkipped,
		UntrackedFileStats:    statUntrackedFiles(ctx, untrackedFiles),
		DirtyTrackedFileStats: dirtyTrackedStats,
		TranscriptOffset:      transcriptOffset,
		NamedFilesOffset:      offsetBefore(namedFilesOffset, transcriptOffset),
	}

	// Out-of-band token baseline: agents whose token usage lives outside the
	// transcript (Antigravity, Factory AI Droid) snapshot their cumulative token position now so
	// TurnEnd can compute the per-checkpoint delta.
	if src, ok := agent.AsOutOfBandTokenSource(ag); ok {
		baseline, blErr := src.SnapshotTokenBaseline(ctx, sessionID, sessionRef)
		if blErr != nil {
			logging.Warn(logging.WithComponent(ctx, "state"), "failed to snapshot out-of-band token baseline", "error", blErr.Error())
		} else {
			state.TokenBaseline = baseline
		}
	}

	data, err := jsonutil.MarshalIndentWithNewline(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	if err := entiredir.WriteFile(root, tmpFile("pre-prompt-%s.json", sessionID), data, 0o600); err != nil {
		return fmt.Errorf("failed to write state file: %w", err)
	}

	logging.Debug(logging.WithComponent(ctx, "state"), "captured state before prompt",
		slog.Int("untracked_files", len(untrackedFiles)),
		slog.Int("transcript_offset", transcriptOffset))
	return nil
}

// LoadPrePromptState loads previously captured state.
// Returns nil if no state file exists.
func LoadPrePromptState(ctx context.Context, sessionID string) (*PrePromptState, error) {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return nil, fmt.Errorf("invalid session ID for pre-prompt state: %w", err)
	}

	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		// .entire doesn't exist yet — no state file
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil //nolint:nilnil // already present in codebase
		}
		return nil, fmt.Errorf("failed to open %s: %w", paths.EntireDir, err)
	}

	data, err := entiredir.ReadFile(root, tmpFile("pre-prompt-%s.json", sessionID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil //nolint:nilnil // already present in codebase
		}
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}

	var state PrePromptState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to unmarshal state: %w", err)
	}

	state.normalizePrePromptState()

	return &state, nil
}

// CleanupPrePromptState removes the state file after use
func CleanupPrePromptState(ctx context.Context, sessionID string) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID for pre-prompt state cleanup: %w", err)
	}
	return cleanupTmpStateFile(ctx, fmt.Sprintf("pre-prompt-%s.json", sessionID))
}

// cleanupTmpStateFile removes one state file from .entire/tmp, treating a
// missing directory as already clean.
func cleanupTmpStateFile(ctx context.Context, fileName string) error {
	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // .entire doesn't exist, nothing to clean up
		}
		return fmt.Errorf("failed to open %s: %w", paths.EntireDir, err)
	}

	return osroot.RemoveNoSymlinks(root, entireTmpName+"/"+fileName) //nolint:wrapcheck // best-effort cleanup, caller adds context via wrapping function name
}

// FileChanges holds categorized file changes from git status.
type FileChanges struct {
	Modified []string // Modified or staged files
	New      []string // Untracked files (filtered if previouslyUntracked provided)
	Deleted  []string // Deleted files (staged or unstaged)
}

// shouldIgnoreSessionTrackingPath returns true for repo files that belong to
// Entire or the agent integration itself rather than user work.
func shouldIgnoreSessionTrackingPath(relPath string) bool {
	cleanPath := filepath.Clean(filepath.FromSlash(relPath))
	if paths.IsInfrastructurePath(cleanPath) {
		return true
	}

	for _, file := range agent.AllProtectedFiles() {
		if paths.Equal(cleanPath, file) {
			return true
		}
	}

	for _, dir := range agent.AllProtectedDirs() {
		cleanDir := filepath.Clean(filepath.FromSlash(dir))
		if paths.IsProtectedSubpath(cleanDir, cleanPath) {
			return true
		}
	}

	return false
}

// DetectFileChanges returns categorized file changes from the current git status.
//
// previouslyUntracked controls new-file detection:
//   - nil: all untracked files go into New
//   - non-nil: only untracked files NOT in the pre-existing set go into New
//
// Modified includes both worktree and staging modified/added files.
// Deleted includes both staged and unstaged deletions.
// All results exclude .entire/ directory.
//
// The status walk is budget-bounded (gitrepo.StatusWithBudget) because every
// caller but one is an agent-hook capture path. User-attended commands use
// detectFileChangesUnbounded instead.
func DetectFileChanges(ctx context.Context, previouslyUntracked []string) (*FileChanges, error) {
	return detectFileChanges(ctx, previouslyUntracked, gitrepo.StatusWithBudget)
}

// detectFileChangesUnbounded is DetectFileChanges without the status-walk
// budget, for user-attended commands (`entire session adopt`) where a
// slow-but-healthy repo (NFS, cold cache) should finish rather than error at
// the budget — the user is watching and can Ctrl-C, so there is no orphaned
// process to prevent. Hook paths must never use this.
func detectFileChangesUnbounded(ctx context.Context) (*FileChanges, error) {
	return detectFileChanges(ctx, nil, gitrepo.Status)
}

func detectFileChanges(ctx context.Context, previouslyUntracked []string, statusFn func(context.Context, *git.Repository) (git.Status, error)) (*FileChanges, error) {
	repo, err := openRepository(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to open repository: %w", err)
	}
	defer repo.Close()

	status, err := statusFn(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("failed to get status: %w", err)
	}

	// Build set of pre-existing untracked files for quick lookup
	var preExisting map[string]bool
	if previouslyUntracked != nil {
		preExisting = make(map[string]bool, len(previouslyUntracked))
		for _, f := range previouslyUntracked {
			preExisting[f] = true
		}
	}

	var changes FileChanges
	for file, st := range status {
		if shouldIgnoreSessionTrackingPath(file) {
			continue
		}

		switch {
		case st.Worktree == git.Untracked:
			if preExisting != nil {
				if !preExisting[file] {
					changes.New = append(changes.New, file)
				}
			} else {
				changes.New = append(changes.New, file)
			}
		case st.Worktree == git.Deleted || st.Staging == git.Deleted:
			changes.Deleted = append(changes.Deleted, file)
		case st.Worktree == git.Modified || st.Staging == git.Modified ||
			st.Worktree == git.Added || st.Staging == git.Added:
			changes.Modified = append(changes.Modified, file)
		}
	}

	return &changes, nil
}

// filterToUncommittedFiles removes files from the list that are already committed to HEAD
// with matching content. This prevents re-adding files that an agent committed mid-turn
// (already condensed by PostCommit) back to FilesTouched via SaveStep. Files not in
// HEAD or with different content in the working tree are kept. Fails open: if any git
// operation errors, returns the original list unchanged.
//
// "Same content" is decided by Git's own clean filters, via
// gitrepo.HashWorktreeFiles (git hash-object), not by comparing the working
// tree's raw bytes against the blob. Under core.autocrlf — the Git for Windows
// default, and what e2e/testutil/repo.go sets — the working tree holds CRLF
// while the blob holds LF, so a byte comparison reports every committed text
// file as still modified. That defeats the caller's "no changes, skip" gate and
// records a fresh turn-end step for files PostCommit already condensed; no
// commit ever claims them, so the session stays pending for nothing. The same reasoning applies to .gitattributes eol/text rules and to
// clean filters such as Git LFS, which a byte comparison also gets wrong.
func filterToUncommittedFiles(ctx context.Context, files []string, repoRoot string) []string {
	if len(files) == 0 {
		return files
	}

	// repoRoot's own HEAD: the turn's worktree may not be the hook's.
	repo, err := gitrepo.OpenPath(repoRoot)
	if err != nil {
		return files // fail open
	}
	defer repo.Close()

	head, err := repo.Head()
	if err != nil {
		return files // fail open (empty repo, detached HEAD, etc.)
	}

	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return files // fail open
	}

	headTree, err := commit.Tree()
	if err != nil {
		return files // fail open
	}

	logCtx := logging.WithComponent(ctx, "filter-uncommitted")

	// Pass 1: split into "not in HEAD" (uncommitted by definition) and
	// candidates that need a content comparison.
	type candidate struct {
		path     string
		headFile *object.File
	}
	var result []string
	var candidates []candidate
	for _, relPath := range files {
		headFile, err := headTree.File(relPath)
		if err != nil {
			// File not in HEAD — it's uncommitted
			logging.Debug(logCtx, "file not in HEAD tree, keeping",
				slog.String("file", relPath),
				slog.String("error", err.Error()))
			result = append(result, relPath)
			continue
		}
		candidates = append(candidates, candidate{path: relPath, headFile: headFile})
	}
	if len(candidates) == 0 {
		return result
	}

	// Hash the regular files through native Git so the comparison sees the
	// same clean-filtered bytes Git would have committed. HashableWorktreeEntry
	// withholds the paths hash-object would answer wrongly or block on — a
	// symlink on either side, a FIFO, a tracked file replaced by another type —
	// and those take the raw fallback below instead.
	hashPaths := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if !worktreedir.HashableEntry(repoRoot, c.path, c.headFile.Mode) {
			continue
		}
		hashPaths = append(hashPaths, c.path)
	}
	var worktreeHashes map[string]plumbing.Hash
	if len(hashPaths) > 0 {
		var hashErr error
		worktreeHashes, hashErr = gitrepo.HashWorktreeFiles(ctx, repoRoot, hashPaths)
		if hashErr != nil {
			// Partial results are still usable; only the paths Git could not
			// hash fall back to the raw comparison below.
			logging.Debug(logCtx, "native git could not hash every candidate; falling back to raw comparison for those paths",
				slog.String("error", hashErr.Error()))
		}
	}

	// Pass 2: decide each candidate, preserving the input order.
	for _, c := range candidates {
		if worktreeHash, ok := worktreeHashes[c.path]; ok {
			// Equal, not ==: plumbing.Hash carries an object-format field
			// alongside its bytes and == compares that field too, which the
			// tree decoder and FromHex do not always agree on.
			if !worktreeHash.Equal(c.headFile.Hash) {
				result = append(result, c.path)
			}
			continue
		}

		// Fallback for every path withheld above and for anything native Git
		// could not hash: compare the raw working-tree bytes. Filter-unaware,
		// so it can report a clean file as modified, which keeps a file rather
		// than dropping one — the same direction this function already fails.
		workingContent, ok := readWorktreeFileSafely(repoRoot, c.path)
		if !ok {
			// Can't read working tree file (deleted?) — keep it
			result = append(result, c.path)
			continue
		}

		headContent, err := c.headFile.Contents()
		if err != nil {
			result = append(result, c.path)
			continue
		}

		if string(workingContent) != headContent {
			// Working tree differs from HEAD — uncommitted changes
			result = append(result, c.path)
		}
		// else: content matches HEAD — already committed, skip
	}

	return result
}

// FilterAndNormalizePaths converts absolute paths to relative and filters out
// infrastructure paths and paths outside the repo.
func FilterAndNormalizePaths(files []string, cwd string) []string {
	var result []string
	for _, file := range files {
		relPath := paths.ToRelativePath(file, cwd)
		if relPath == "" {
			continue // outside repo
		}
		if shouldIgnoreSessionTrackingPath(relPath) {
			continue
		}
		result = append(result, filepath.ToSlash(relPath))
	}
	return result
}

// mergeUnique appends elements from extra into base, skipping duplicates already in base.
func mergeUnique(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base))
	for _, s := range base {
		seen[s] = true
	}
	for _, s := range extra {
		if !seen[s] {
			seen[s] = true
			base = append(base, s)
		}
	}
	return base
}

// entireTmpName is .entire/tmp expressed relative to the .entire root, which is
// the coordinate every read and write below uses.
var entireTmpName = entiredir.MustName(paths.EntireTmpDir)

// tmpFile formats a state file name relative to the .entire root. The format
// arguments are already-validated session and tool-use IDs; the root confines
// the resulting open regardless.
func tmpFile(format string, args ...any) string {
	return entireTmpName + "/" + fmt.Sprintf(format, args...)
}

// sessionMetadataName returns a session's metadata directory relative to the
// .entire root. sessionID reaches here from agent hook input; callers validate
// it, and the root confines the open either way.
func sessionMetadataName(sessionID string) string {
	return entiredir.MustName(paths.SessionMetadataDirFromSessionID(sessionID))
}

// openTmpDir returns the shared .entire root with tmp/ created under it, for
// the capture paths that are about to write a state file.
func openTmpDir(ctx context.Context) (*os.Root, error) {
	root, err := entiredir.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s: %w", paths.EntireDir, err)
	}
	if err := osroot.MkdirAllNoSymlink(root, entireTmpName, 0o750); err != nil {
		return nil, fmt.Errorf("failed to create tmp directory: %w", err)
	}
	return root, nil
}

// statusFilesOrSkip runs the pre-prompt/pre-task untracked scan, degrading
// instead of failing. Deliberately wider than the status-budget feature that
// introduced it: EVERY scan error fails open — budget breach, repo-open
// failure, corrupted .git, anything — because these captures run inside
// TurnStart/SubagentStart hooks, and any error propagated from here used to
// fail the hook and break the agent's turn. That fail-hook behavior was the
// bug, not a safety property: the scan only feeds new-file detection, so the
// correct degrade is to warn, mark the scan skipped (the paired end-hook then
// disables new-file detection for the turn), and let capture proceed with
// transcript-derived data.
//
// The same walk lists the tracked files that are already dirty, the baseline
// turn end uses to leave out files the turn did not change (#3011). A failed
// scan records none, and turn end then counts every dirty tracked file, as
// before that baseline existed.
func statusFilesOrSkip(ctx context.Context) (untrackedFiles, dirtyTrackedFiles []string, scanSkipped bool) {
	untrackedFiles, dirtyTrackedFiles, err := statusFilesForState(ctx)
	if err != nil {
		logStatusDegrade(logging.WithComponent(ctx, "state"),
			"untracked-file scan failed; capture degraded: new-file detection disabled for this turn", err)
		return nil, nil, true
	}
	return untrackedFiles, dirtyTrackedFiles, false
}

// logStatusDegrade logs a status-derived degrade at the appropriate level:
// budget breaches were already warned about — with repo root, elapsed, and
// budget — by the gitrepo layer at the moment of the breach, so re-warning
// here would double-log the same event; they get Debug. Any other status
// error (repo-open failure, corrupted .git, …) has no other warning source
// and keeps Warn.
func logStatusDegrade(ctx context.Context, msg string, err error) {
	if errors.Is(err, gitrepo.ErrStatusBudgetExceeded) {
		logging.Debug(ctx, msg, slog.String("error", err.Error()))
		return
	}
	logging.Warn(ctx, msg, slog.String("error", err.Error()))
}

// statusFilesForState returns, from one git status walk, the untracked files
// and the tracked files with staged or unstaged changes, excluding the
// .entire directory and other paths sessions never track.
func statusFilesForState(ctx context.Context) (untrackedFiles, dirtyTrackedFiles []string, err error) {
	repo, err := openRepository(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer repo.Close()

	status, err := gitrepo.StatusWithBudget(ctx, repo)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // already present in codebase
	}

	untrackedFiles = []string{}
	for file, st := range status {
		if shouldIgnoreSessionTrackingPath(file) {
			continue
		}
		switch {
		case st.Worktree == git.Untracked:
			untrackedFiles = append(untrackedFiles, file)
		case st.Worktree != git.Unmodified || st.Staging != git.Unmodified:
			dirtyTrackedFiles = append(dirtyTrackedFiles, file)
		}
	}

	return untrackedFiles, dirtyTrackedFiles, nil
}

// PreTaskState stores the state captured before a task execution
type PreTaskState struct {
	ToolUseID      string   `json:"tool_use_id"`
	Timestamp      string   `json:"timestamp"`
	UntrackedFiles []string `json:"untracked_files"`

	// UntrackedScanSkipped mirrors PrePromptState.UntrackedScanSkipped for the
	// subagent path: when set, subagent-end must skip new-file detection.
	UntrackedScanSkipped bool `json:"untracked_scan_skipped,omitempty"`

	// DirtyTrackedFileStats mirrors PrePromptState.DirtyTrackedFileStats for
	// the subagent path, captured when the task launched.
	DirtyTrackedFileStats map[string]UntrackedFileStat `json:"dirty_tracked_file_stats,omitempty"`

	// TurnCheckpointIDs are the checkpoints the session's current turn had
	// already condensed when the task started, so subagent-end can tell which
	// ones were condensed while the task ran. nil means they were not captured.
	TurnCheckpointIDs []string `json:"turn_checkpoint_ids"`
}

// PreUntrackedFiles returns the untracked files list, or nil if the receiver is nil.
// See PrePromptState.PreUntrackedFiles for nil-vs-empty semantics.
func (s *PreTaskState) PreUntrackedFiles() []string {
	if s == nil {
		return nil
	}
	if s.UntrackedFiles == nil {
		return []string{}
	}
	return s.UntrackedFiles
}

// CapturePreTaskState captures current untracked files and the session's turn
// checkpoints before a Task execution and saves them to a state file.
// Works correctly from any subdirectory within the repository.
func CapturePreTaskState(ctx context.Context, sessionID, toolUseID string) error {
	if toolUseID == "" {
		return errors.New("tool_use_id is required")
	}

	if err := validation.ValidateToolUseID(toolUseID); err != nil {
		return fmt.Errorf("invalid tool use ID for pre-task state: %w", err)
	}

	// Open the shared .entire root and ensure tmp/ exists under it.
	root, err := openTmpDir(ctx)
	if err != nil {
		return err
	}

	// Take the time before the status walk, as CapturePrePromptState does, so
	// that a session whose turn ends during the walk still counts as
	// overlapping the task.
	capturedAt := time.Now().UTC()

	// Get list of untracked files (excluding .entire directory itself).
	// Fail open on error, same as CapturePrePromptState.
	untrackedFiles, dirtyTrackedFiles, scanSkipped := statusFilesOrSkip(ctx)

	// Create state file using os.Root for traversal-resistant write
	state := PreTaskState{
		ToolUseID:             toolUseID,
		Timestamp:             capturedAt.Format(time.RFC3339Nano),
		UntrackedFiles:        untrackedFiles,
		UntrackedScanSkipped:  scanSkipped,
		DirtyTrackedFileStats: statDirtyTrackedFiles(ctx, dirtyTrackedFiles),
		TurnCheckpointIDs:     turnCheckpointIDsAtTaskStart(ctx, sessionID),
	}

	data, err := jsonutil.MarshalIndentWithNewline(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	if err := entiredir.WriteFile(root, tmpFile("pre-task-%s.json", toolUseID), data, 0o600); err != nil {
		return fmt.Errorf("failed to write state file: %w", err)
	}

	logging.Debug(logging.WithComponent(ctx, "state"), "captured state before task",
		slog.Int("untracked_files", len(untrackedFiles)))
	return nil
}

// turnCheckpointIDsAtTaskStart returns the checkpoints sessionID's current turn
// has condensed: empty for a session with no state yet, nil when its state
// cannot be read.
func turnCheckpointIDsAtTaskStart(ctx context.Context, sessionID string) []string {
	state, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "state"), "turn checkpoints unavailable for pre-task state",
			slog.String("session_id", sessionID),
			slog.String("error", err.Error()))
		return nil
	}
	if state == nil {
		return []string{}
	}
	return append([]string{}, state.TurnCheckpointIDs...)
}

// LoadPreTaskState loads previously captured task state.
// Returns nil if no state file exists.
func LoadPreTaskState(ctx context.Context, toolUseID string) (*PreTaskState, error) {
	if err := validation.ValidateToolUseID(toolUseID); err != nil {
		return nil, fmt.Errorf("invalid tool use ID for pre-task state: %w", err)
	}

	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil //nolint:nilnil // already present in codebase
		}
		return nil, fmt.Errorf("failed to open %s: %w", paths.EntireDir, err)
	}

	data, err := entiredir.ReadFile(root, tmpFile("pre-task-%s.json", toolUseID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil //nolint:nilnil // already present in codebase
		}
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}

	var state PreTaskState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to unmarshal state: %w", err)
	}

	return &state, nil
}

// CleanupPreTaskState removes the task state file after use
func CleanupPreTaskState(ctx context.Context, toolUseID string) error {
	if err := validation.ValidateToolUseID(toolUseID); err != nil {
		return fmt.Errorf("invalid tool use ID for pre-task state cleanup: %w", err)
	}
	return cleanupTmpStateFile(ctx, fmt.Sprintf("pre-task-%s.json", toolUseID))
}

// preTaskFilePrefix is the prefix for pre-task state files
const preTaskFilePrefix = "pre-task-"

// FindActivePreTaskFile finds an active pre-task file in .entire/tmp/ and returns
// the parent Task's tool_use_id. Returns ("", false) if no pre-task file exists.
// When multiple pre-task files exist (nested subagents), returns the most recently
// modified one.
// Works correctly from any subdirectory within the repository.
func FindActivePreTaskFile(ctx context.Context) (taskToolUseID string, found bool) {
	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		return "", false
	}
	entries, err := osroot.ReadDirNoSymlinks(root, entireTmpName)
	if err != nil {
		return "", false
	}

	var latestFile string
	var latestTime time.Time

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, preTaskFilePrefix) || !strings.HasSuffix(name, ".json") {
			continue
		}

		// Check modification time for nested subagent handling
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if latestFile == "" || info.ModTime().After(latestTime) {
			latestFile = name
			latestTime = info.ModTime()
		}
	}

	if latestFile == "" {
		return "", false
	}

	// Extract tool_use_id from filename: pre-task-<tool_use_id>.json
	toolUseID := strings.TrimPrefix(latestFile, preTaskFilePrefix)
	toolUseID = strings.TrimSuffix(toolUseID, ".json")
	return toolUseID, true
}
