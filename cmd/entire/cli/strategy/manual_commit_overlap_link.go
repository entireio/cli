package strategy

import (
	"context"
	"log/slog"
	"slices"

	"github.com/go-git/go-git/v6"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/logging"
)

// Git lets the next commit start once one is made, before its post-commit
// runs, so two commits' hooks can overlap in one worktree. Each prepare can
// then stamp a trailer of its own for the same pending session work, and
// whichever post-commit reaches the session first condenses that work into
// its checkpoint. The other finds nothing left to condense, and its trailer
// names a checkpoint that is never written. Rather than store the session's
// range a second time, that commit is recorded on the checkpoint that took
// the work, as a trailer-less link (LinkedCommits): explain and blame follow
// it for a trailer whose checkpoint does not exist, and the server links a
// checkpoint to each commit it names.

type stampedWorkKey struct{}

// withStampedWork marks states as the sessions prepare-commit-msg found work
// in for the trailer it stamps (filterSessionsWithNewContent), each with the
// checkpoint it last condensed into (LastCheckpointID, empty when none).
// Prepare records them with the trailer (recordStampedTrailer), so the
// commit's post-commit can tell a session another commit's post-commit
// condensed since (overlapLinks).
func withStampedWork(ctx context.Context, states []*SessionState) context.Context {
	if len(states) == 0 {
		return ctx
	}
	work := make(map[string]id.CheckpointID, len(states))
	for _, state := range states {
		work[state.SessionID] = state.LastCheckpointID
	}
	return context.WithValue(ctx, stampedWorkKey{}, work)
}

// stampedWork returns what withStampedWork marked on ctx.
func stampedWork(ctx context.Context) map[string]id.CheckpointID {
	if work, ok := ctx.Value(stampedWorkKey{}).(map[string]id.CheckpointID); ok {
		return work
	}
	return nil
}

// overlapLinks collects, in one post-commit, the checkpoints another commit's
// post-commit condensed this commit's stamped work into: a session prepare
// found work in for this commit's trailer whose last condensation, once this
// post-commit has processed it under its lock, is neither this commit's
// checkpoint nor the one prepare saw. The work prepare stamped on is then in
// that checkpoint, so this commit is linked to it (write).
//
// A session condensed into this commit's checkpoint links nothing, nor does
// one a turn start or a carry-forward has since cleared (an empty last
// checkpoint): it keeps pending work for a later commit. A trailer stamped by
// a binary that recorded no stamped work links nothing either, as before.
type overlapLinks struct {
	checkpointID id.CheckpointID
	stampedWork  map[string]id.CheckpointID
	takenBy      []id.CheckpointID
}

func newOverlapLinks(checkpointID id.CheckpointID, stamp stampedSessions) *overlapLinks {
	return &overlapLinks{checkpointID: checkpointID, stampedWork: stamp.StampedWork}
}

// note records the checkpoint state's stamped work went into, when another
// commit's condensation took it since prepare.
func (l *overlapLinks) note(state *SessionState) {
	before, stamped := l.stampedWork[state.SessionID]
	last := state.LastCheckpointID
	if !stamped || last.IsEmpty() || last == before || last == l.checkpointID || slices.Contains(l.takenBy, last) {
		return
	}
	l.takenBy = append(l.takenBy, last)
}

// write links commitSHA to each checkpoint note recorded. A link that fails
// is logged and left out: the commit then keeps a trailer for a checkpoint
// that is never written, as before. The trailer itself stays unwritten either
// way, so logUnclaimedCheckpointTrailer still reports it.
func (l *overlapLinks) write(ctx context.Context, s *ManualCommitStrategy, repo *git.Repository, commitSHA string) {
	if len(l.takenBy) == 0 {
		return
	}
	logCtx := logging.WithComponent(ctx, "checkpoint")
	store, err := s.getPersistentStore(ctx, repo)
	if err != nil {
		logging.Warn(logCtx, "post-commit: could not open the checkpoint store to link the commit",
			slog.String("checkpoint_id", l.checkpointID.String()),
			slog.String("error", err.Error()))
		return
	}
	for _, cpID := range l.takenBy {
		err := store.Write(ctx, checkpoint.CommitLinks{
			CheckpointID:  cpID,
			LinkedCommits: []checkpoint.LinkedCommit{{SHA: commitSHA}},
		})
		if err != nil {
			logging.Warn(logCtx, "post-commit: could not link the commit to the checkpoint that took its sessions' work",
				slog.String("checkpoint_id", l.checkpointID.String()),
				slog.String("linked_checkpoint_id", cpID.String()),
				slog.String("error", err.Error()))
			continue
		}
		logging.Info(logCtx, "post-commit: linked the commit to the checkpoint an overlapping commit condensed its sessions' work into",
			slog.String("checkpoint_id", l.checkpointID.String()),
			slog.String("linked_checkpoint_id", cpID.String()))
	}
}
