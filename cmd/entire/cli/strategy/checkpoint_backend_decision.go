package strategy

import (
	"context"
	"log/slog"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// EnsureCheckpointBackendDecided settles, once per clone, which backend a
// repository with no backend setting writes to (see
// settings.LoadCheckpointsConfigWithSource). It is called before Entire first
// prepares a checkpoint: TurnStart's setup and every checkpoint ID mint, so
// the ID format and the store agree.
//
// The answer comes from local refs only: the legacy branch when this clone has
// the v1 branch locally or as a remote-tracking ref, git-refs otherwise (so a
// fresh clone that has not fetched entire/checkpoints/v1 records git-refs, by
// design). When the ref lookup fails nothing is recorded. It is
// recorded in the git common directory and never changed afterwards; an
// explicit setting is how a user pins the backend instead.
func EnsureCheckpointBackendDecided(ctx context.Context) {
	cfg, source, err := settings.LoadCheckpointsConfigWithSource(ctx)
	if err != nil {
		return
	}
	switch source {
	case settings.CheckpointsSourceUser:
		// Record what the preference selected, so a settings file without a
		// checkpoints block that appears later keeps this clone where it is.
		recordUserPreferredBackend(ctx, cfg.Primary.Type)
	case settings.CheckpointsSourceAutoV1Branch:
		claimCheckpointBackend(ctx, true)
	case settings.CheckpointsSourceAutoUndecided:
		claimCheckpointBackend(ctx, false)
	case settings.CheckpointsSourceEnv, settings.CheckpointsSourceLocal, settings.CheckpointsSourceProject,
		settings.CheckpointsSourceAuto, settings.CheckpointsSourceAutoUnresolved, settings.CheckpointsSourceDefault:
		// Configured, already decided, not a repository the auto decision
		// covers, or the ref lookup failed (decide again next time).
	}
}

// GenerateCheckpointID mints a checkpoint ID after settling the backend, so
// a repository with no backend setting decides before its first checkpoint
// and the ID format matches the store it is written to.
func GenerateCheckpointID(ctx context.Context) (id.CheckpointID, error) {
	EnsureCheckpointBackendDecided(ctx)
	return checkpoint.GenerateCheckpointID(ctx) //nolint:wrapcheck // dispatcher
}

func recordCheckpointBackend(ctx context.Context, useV1Branch bool) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	if err := settings.RecordCheckpointBackendDecision(ctx, root, useV1Branch); err != nil {
		logging.Warn(ctx, "checkpoint backend: could not record the decision",
			slog.String("error", err.Error()))
		return
	}
	logging.Info(ctx, "checkpoint backend decided for this clone",
		slog.Bool("legacy_branch", useV1Branch))
}

// recordUserPreferredBackend records a git-branch or git-refs backend chosen
// by preferences.checkpoints, writing only when it differs from the recorded
// decision.
func recordUserPreferredBackend(ctx context.Context, primary string) {
	if primary != checkpoint.BackendTypeGitBranch && primary != checkpoint.BackendTypeGitRefs {
		return
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil || settings.RecordedCheckpointBackend(ctx, root) == primary {
		return
	}
	recordCheckpointBackend(ctx, primary == checkpoint.BackendTypeGitBranch)
}

// claimCheckpointBackend records an automatic decision unless another process
// recorded one first, in which case this process adopts that one.
func claimCheckpointBackend(ctx context.Context, useV1Branch bool) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	recorded, err := settings.ClaimCheckpointBackendDecision(ctx, root, useV1Branch)
	if err != nil {
		logging.Warn(ctx, "checkpoint backend: could not record the decision",
			slog.String("error", err.Error()))
		return
	}
	logging.Info(ctx, "checkpoint backend decided for this clone",
		slog.String("backend", recorded))
}
