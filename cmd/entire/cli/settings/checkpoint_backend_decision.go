package settings

import (
	"context"
	"log/slog"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// EnsureCheckpointBackendDecided settles, once per clone, which backend a
// repository with no backend setting writes to (see
// LoadCheckpointsConfigWithSource). It is called before Entire first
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
	cfg, source, err := LoadCheckpointsConfigWithSource(ctx)
	if err != nil {
		return
	}
	switch source {
	case CheckpointsSourceUser:
		// Record what the preference selected, so a settings file without a
		// checkpoints block that appears later keeps this clone where it is.
		recordUserPreferredBackend(ctx, cfg.Primary.Type)
	case CheckpointsSourceAutoV1Branch:
		claimCheckpointBackend(ctx, true)
	case CheckpointsSourceAutoUndecided:
		claimCheckpointBackend(ctx, false)
	case CheckpointsSourceEnv, CheckpointsSourceLocal, CheckpointsSourceProject,
		CheckpointsSourceClaudeCloud, CheckpointsSourceAuto, CheckpointsSourceAutoUnresolved,
		CheckpointsSourceDefault:
		// Configured, already decided, not a repository the auto decision
		// covers, or the ref lookup failed (decide again next time). The
		// Claude Code cloud backend stands in for a settings file's block and
		// is never recorded.
	}
}

func recordCheckpointBackend(ctx context.Context, useV1Branch bool) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	if err := RecordCheckpointBackendDecision(ctx, root, useV1Branch); err != nil {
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
	if primary != autoBackendGitBranch && primary != autoBackendGitRefs {
		return
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil || RecordedCheckpointBackend(ctx, root) == primary {
		return
	}
	recordCheckpointBackend(ctx, primary == autoBackendGitBranch)
}

// claimCheckpointBackend records an automatic decision unless another process
// recorded one first, in which case this process adopts that one.
func claimCheckpointBackend(ctx context.Context, useV1Branch bool) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	recorded, err := ClaimCheckpointBackendDecision(ctx, root, useV1Branch)
	if err != nil {
		logging.Warn(ctx, "checkpoint backend: could not record the decision",
			slog.String("error", err.Error()))
		return
	}
	logging.Info(ctx, "checkpoint backend decided for this clone",
		slog.String("backend", recorded))
}

// ensureDecidedBeforeFirstSettingsFile records the checkpoint backend decision
// before the first settings file is written in a repository the user settings
// file turns on (global enable, or a repos entry or folder rule, claimed or
// not). Without it, a settings file with no checkpoints block would
// resolve to the legacy git-branch default and move the clone off git-refs.
// Repositories that already have a settings file are left alone: there a settings file without a checkpoints block
// means an older CLI set the repository up on git-branch. A failed record is
// logged and the write proceeds, as on the enable paths.
func ensureDecidedBeforeFirstSettingsFile(ctx context.Context) {
	base, local, err := checkpointsSettingsPaths(ctx)
	if err != nil {
		return
	}
	if _, exists := rawCheckpointsBlock(ctx, base); exists {
		return
	}
	if _, exists := rawCheckpointsBlock(ctx, local); exists {
		return
	}
	s, err := Load(ctx)
	if err != nil || !s.RepoRule().UserTierTurnsOn() {
		return
	}
	EnsureCheckpointBackendDecided(ctx)
}
