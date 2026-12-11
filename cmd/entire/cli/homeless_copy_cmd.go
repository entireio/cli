package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

	"github.com/spf13/cobra"
)

// newHomelessCopyCmd is the hidden command post-commit starts, detached, to
// update the local transcript copy of a session started outside any
// repository (see strategy.WriteHomelessCopy). It is a separate process
// because the redact package holds one configuration per process: here it is
// configured with the built-ins and user_redaction.all only. It fails closed:
// with a repository selector set, its directory inside a repository, or any
// rule unloaded, it writes nothing. Errors go to the user cache log, since no
// one reads a detached child's output.
func newHomelessCopyCmd() *cobra.Command {
	var sessionID, agentType, transcript, checkpoint string
	cmd := &cobra.Command{
		Use:    homelessCopyCmdName,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			installLogger(cmd, newHomelessLogger)
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "cross-repo"), homelessCopyTimeout)
			defer cancel()
			err := runHomelessCopy(ctx, sessionID, types.AgentType(agentType), transcript, checkpoint)
			if err != nil {
				logging.Warn(ctx, "local transcript copy not written",
					slog.String("session_id", sessionID), slog.String("checkpoint_id", checkpoint),
					slog.String("error", strategy.HomelessCopyLogError(err)))
			}
			return err
		},
	}
	cmd.Flags().StringVar(&sessionID, "session", "", "session ID")
	cmd.Flags().StringVar(&agentType, "agent", "", "agent type")
	cmd.Flags().StringVar(&transcript, "transcript", "", "transcript path")
	cmd.Flags().StringVar(&checkpoint, "checkpoint", "", "marker checkpoint ID")
	return cmd
}

// homelessCopyCmdName names the hidden command.
const homelessCopyCmdName = "__homeless_copy"

// spawnHomelessCopy starts homelessCopyCmdName for req, detached, in the local
// copies' directory and without the hook's repository selectors. Post-commit
// registers it with strategy.SetHomelessCopySpawner.
func spawnHomelessCopy(_ context.Context, req strategy.HomelessCopyRequest) {
	execx.SpawnDetachedEnv(req.Dir, gitrepo.EnvWithoutRepoOverrides(), homelessCopyCmdName,
		"--session", req.SessionID, "--agent", string(req.Agent), "--transcript", req.TranscriptPath,
		"--checkpoint", req.CheckpointID.String())
}

// homelessCopyTimeout bounds the detached child's work.
const homelessCopyTimeout = time.Minute

func runHomelessCopy(ctx context.Context, sessionID string, agentType types.AgentType, transcript, checkpoint string) error {
	if err := strategy.HomelessCopiesRefusal(ctx); err != nil {
		return fmt.Errorf("refusing to copy: %w", err)
	}
	if _, err := paths.WorktreeRoot(ctx); err == nil {
		return errors.New("refusing to copy inside a repository: its redaction rules would apply")
	}
	cpID, err := id.NewCheckpointID(checkpoint)
	if err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if err := strategy.EnsureRedactionConfigured(ctx); err != nil {
		return fmt.Errorf("redaction: %w", err)
	}
	if err := strategy.RedactionRulesUnloaded(); err != nil {
		return fmt.Errorf("redaction rules not applied: %w", err)
	}
	return strategy.WriteHomelessCopy(ctx, sessionID, agentType, transcript, cpID) //nolint:wrapcheck // strategy names the step
}
