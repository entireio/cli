package strategy

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// checkpointBackendProbeTimeout bounds the one remote check a repository
// with no backend setting gets. It runs on a hook path, once per clone.
const checkpointBackendProbeTimeout = 3 * time.Second

// checkpointBackendProbe reports whether target has the legacy checkpoints
// branch. A variable so tests can stand in for the network.
var checkpointBackendProbe = lsRemoteHasV1Branch

// EnsureCheckpointBackendDecided settles, once per clone, which backend a
// repository with no backend setting writes to (see
// settings.LoadCheckpointsConfigWithSource). It is called before Entire first
// prepares a checkpoint: TurnStart's setup and every checkpoint ID mint, so
// the ID format and the store agree.
//
// A clone that already has the v1 branch locally keeps it, recorded without
// asking the remote. Otherwise the checkpoint remote is asked: the v1 branch
// there means a team already on the legacy backend, so this clone joins it;
// its absence means git-refs. Both answers are recorded in the git common
// directory. A failed check (offline, timeout, no remote) records nothing: the
// write uses git-refs, and the next one checks again.
func EnsureCheckpointBackendDecided(ctx context.Context) {
	_, source, err := settings.LoadCheckpointsConfigWithSource(ctx)
	if err != nil {
		return
	}
	switch source {
	case settings.CheckpointsSourceAutoV1Branch:
		recordCheckpointBackend(ctx, true)
	case settings.CheckpointsSourceAutoUndecided:
		decideCheckpointBackendFromRemote(ctx)
	case settings.CheckpointsSourceEnv, settings.CheckpointsSourceLocal, settings.CheckpointsSourceProject,
		settings.CheckpointsSourceUser, settings.CheckpointsSourceAuto, settings.CheckpointsSourceDefault:
		// Configured, already decided, or not a repository the auto decision covers.
	}
}

// GenerateCheckpointID mints a checkpoint ID after settling the backend, so
// a repository with no backend setting decides before its first checkpoint
// and the ID format matches the store it is written to.
func GenerateCheckpointID(ctx context.Context) (id.CheckpointID, error) {
	EnsureCheckpointBackendDecided(ctx)
	return checkpoint.GenerateCheckpointID(ctx) //nolint:wrapcheck // dispatcher
}

func decideCheckpointBackendFromRemote(ctx context.Context) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	target := remote.CheckpointFetchTarget(ctx)
	if target == "" {
		logging.Debug(ctx, "checkpoint backend: no remote to check; using git-refs for now")
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, checkpointBackendProbeTimeout)
	defer cancel()
	hasV1, err := checkpointBackendProbe(probeCtx, root, target)
	if err != nil {
		logging.Debug(ctx, "checkpoint backend: remote check failed; using git-refs for now",
			slog.String("error", err.Error()))
		return
	}
	recordCheckpointBackend(ctx, hasV1)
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

// lsRemoteHasV1Branch asks target for the legacy checkpoints branch. dir names
// the repository, so git's repo selectors a hook inherits are dropped; the
// command is detached from any terminal so it cannot prompt for credentials.
func lsRemoteHasV1Branch(ctx context.Context, dir, target string) (bool, error) {
	cmd := execx.NonInteractive(ctx, "git", "ls-remote", "--heads", "--", target, "refs/heads/"+paths.MetadataBranchName)
	cmd.Dir = dir
	cmd.Env = append(gitrepo.EnvWithoutRepoOverrides(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("git ls-remote %s: %w", remote.RedactURLOrPath(target), err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}
