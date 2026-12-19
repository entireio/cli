package strategy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"

	"github.com/go-git/go-git/v6/plumbing"
)

// ErrNothingToCheckpoint reports that a session has no transcript or files to
// write, so no checkpoint was created.
var ErrNothingToCheckpoint = errors.New("session has nothing to checkpoint")

// ErrPendingFileChanges reports that a session has uncommitted file changes.
// Its work is checkpointed by the next commit, so a snapshot is refused.
var ErrPendingFileChanges = errors.New("session has uncommitted file changes")

// SnapshotOptions configures CreateSnapshotCheckpoint.
type SnapshotOptions struct {
	// LinkedCommit is the full SHA of an existing commit this snapshot
	// records. The checkpoint summary links it through LinkedCommits (the
	// same trailer-less link `entire session attach --commit` writes), and
	// the files that commit changed stop counting as pending, so a session
	// whose work was committed without Entire's git hooks can still be
	// checkpointed. Empty writes an unlinked snapshot, as before.
	LinkedCommit string
}

// CreateSnapshotCheckpoint writes a checkpoint from a session's current
// transcript and returns its ID. It exists for sessions that change no files —
// research, planning, review — which otherwise never get a checkpoint: turn end
// skips SaveStep when nothing changed, so session end finds no steps and writes
// nothing. A session with pending file changes is refused with
// ErrPendingFileChanges; the next commit checkpoints that work, and a
// snapshot would only duplicate it. "Pending" is what the
// transcript and file-touch hooks can see: an edit made through a shell
// command rather than an edit tool is only detected at turn end, so a snapshot
// in that same turn is not refused and overlaps the next commit's checkpoint.
//
// The checkpoint is written exactly as a condensation writes one — same
// extraction, redaction, and store write, so it is enqueued for push like any
// other. A redaction failure is an error here rather than a dropped transcript
// (see condenseOpts.failOnRedactionError).
//
// With SnapshotOptions.LinkedCommit it is also linked to that commit. This is
// the hook-free capture path: where git hooks do not run (a Jujutsu
// workspace), the commit happened without Entire seeing it, so the snapshot
// takes its changed files as committed and records the link the post-commit
// hook would otherwise have left in a trailer. Files touched by the session
// but not by that commit are still pending and still refuse the snapshot.
// Without it the checkpoint is not linked to any commit.
//
// It runs under the session's state lock, like every other condensation: an
// unlocked writer racing a commit's condensation over the per-session redaction
// prefix cache could delete the payload the other writer's entry names, costing
// the next checkpoint a full redaction.
// It is still a snapshot: the locked state is condensed in memory and never
// saved back (ErrMutationSkip), so the session's checkpoint window is
// untouched and repeated snapshots each cover the session from the same start.
// The crash-recovery reservation machinery therefore does not apply either — an
// interrupted write leaves at most an orphaned checkpoint, never a stuck session.
//
// Callers must configure redaction first (EnsureRedactionConfigured).
func (s *ManualCommitStrategy) CreateSnapshotCheckpoint(ctx context.Context, sessionID string, opts ...SnapshotOptions) (id.CheckpointID, error) {
	var o SnapshotOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")

	repo, err := OpenRepository(ctx)
	if err != nil {
		return id.EmptyCheckpointID, fmt.Errorf("failed to open repository: %w", err)
	}
	defer repo.Close()

	// Resolve the linked commit before taking the session lock: it is a pure
	// repository read, and a bad SHA must fail without touching session state.
	var committedFiles map[string]struct{}
	var linkedCommits []cpkg.LinkedCommit
	if o.LinkedCommit != "" {
		commit, commitErr := repo.CommitObject(plumbing.NewHash(o.LinkedCommit))
		if commitErr != nil {
			return id.EmptyCheckpointID, fmt.Errorf("linked commit %s is not in this repository: %w", o.LinkedCommit, commitErr)
		}
		worktreePath, rootErr := paths.WorktreeRoot(ctx)
		if rootErr != nil {
			return id.EmptyCheckpointID, fmt.Errorf("resolve worktree root: %w", rootErr)
		}
		headTree, parentTree := commitAndParentTrees(commit)
		committedFiles = filesChangedInCommit(ctx, worktreePath, commit, headTree, parentTree)
		linkedCommits = []cpkg.LinkedCommit{{SHA: commit.Hash.String()}}
	}

	checkpointID, err := GenerateCheckpointID(ctx)
	if err != nil {
		return id.EmptyCheckpointID, fmt.Errorf("generate checkpoint ID: %w", err)
	}

	var result *CondenseResult
	mutErr := MutateSessionState(ctx, sessionID, func(state *SessionState) error {
		// resolveFilesTouched, not state.FilesTouched alone: most agents report
		// no per-tool file events, so FilesTouched stays empty until SaveStep at
		// turn end, and an edit earlier in the current turn is only visible in
		// the live transcript. Paths outside the worktree (an agent's plan
		// files, say) are dropped there, so planning sessions are not refused.
		touched := s.resolveFilesTouched(ctx, state)
		// A linked snapshot is taken after the commit already happened (no
		// post-commit hook ran to clear these), so the commit's own files are
		// not pending: they are what the snapshot records.
		if len(committedFiles) > 0 {
			touched = slices.DeleteFunc(touched, func(f string) bool {
				_, committed := committedFiles[f]
				return committed
			})
		}
		if len(touched) > 0 {
			return ErrPendingFileChanges
		}
		var condErr error
		result, condErr = s.CondenseSession(ctx, repo, checkpointID, state, committedFiles, condenseOpts{
			failOnRedactionError: true,
			linkedCommits:        linkedCommits,
		})
		if condErr != nil {
			return fmt.Errorf("failed to create checkpoint: %w", condErr)
		}
		return ErrMutationSkip // a snapshot never saves the session back
	})
	if errors.Is(mutErr, ErrStateNotFound) {
		return id.EmptyCheckpointID, fmt.Errorf("session not found: %s", sessionID)
	}
	if mutErr != nil {
		return id.EmptyCheckpointID, mutErr
	}
	if result.Skipped {
		return id.EmptyCheckpointID, ErrNothingToCheckpoint
	}
	// No skill telemetry: the events are never marked persisted (state is not
	// saved), so emitting here would count them again on every snapshot.

	logging.Info(logCtx, "snapshot checkpoint created",
		slog.String("session_id", sessionID),
		slog.String("checkpoint_id", result.CheckpointID.String()),
	)
	return result.CheckpointID, nil
}
