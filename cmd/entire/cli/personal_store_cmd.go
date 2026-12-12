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

// newPersonalCheckpointCmd is the hidden command post-commit starts, detached, to
// write the personal checkpoint of a session started outside any repository
// (see strategy.WritePersonalCheckpoint). It is a separate process
// because the redact package holds one configuration per process: here it is
// configured with the built-ins and user_redaction.all only. It fails closed:
// with a repository selector set, its directory inside a repository, or any
// rule unloaded, it writes nothing. Errors go to the user cache log, since no
// one reads a detached child's output.
func newPersonalCheckpointCmd() *cobra.Command {
	var sessionID, agentType, transcript, checkpoint string
	cmd := &cobra.Command{
		Use:    personalCheckpointCmdName,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			installLogger(cmd, newHomelessLogger)
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "cross-repo"), personalCheckpointTimeout)
			defer cancel()
			err := runPersonalCheckpoint(ctx, sessionID, types.AgentType(agentType), transcript, checkpoint, spawnPersonalRepoDrain)
			if err != nil {
				logging.Warn(ctx, "personal checkpoint not written",
					slog.String("session_id", sessionID), slog.String("checkpoint_id", checkpoint),
					slog.String("error", strategy.PersonalCheckpointLogError(err)))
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

// personalCheckpointCmdName names the hidden command.
const personalCheckpointCmdName = "__personal_checkpoint"

// spawnPersonalCheckpoint starts personalCheckpointCmdName for req, detached, in the
// personal store's directory and without the hook's repository selectors. Post-commit
// registers it with strategy.SetPersonalCheckpointSpawner.
func spawnPersonalCheckpoint(_ context.Context, req strategy.PersonalCheckpointRequest) {
	execx.SpawnDetachedEnv(req.Dir, gitrepo.EnvWithoutRepoOverrides(), personalCheckpointCmdName,
		"--session", req.SessionID, "--agent", string(req.Agent), "--transcript", req.TranscriptPath,
		"--checkpoint", req.CheckpointID.String())
}

// personalCheckpointTimeout bounds the detached child's work.
const personalCheckpointTimeout = time.Minute

// runPersonalCheckpoint writes the personal checkpoint, then calls startDrain
// to upload it when a personal repository is set.
func runPersonalCheckpoint(ctx context.Context, sessionID string, agentType types.AgentType, transcript, checkpoint string, startDrain func(context.Context) error) error {
	if err := strategy.PersonalStoreRefusal(ctx); err != nil {
		return fmt.Errorf("refusing to write a personal checkpoint: %w", err)
	}
	if _, err := paths.WorktreeRoot(ctx); err == nil {
		return errors.New("refusing to write a personal checkpoint inside a repository: its redaction rules would apply")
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
	if err := strategy.WritePersonalCheckpoint(ctx, sessionID, agentType, transcript, cpID); err != nil {
		return err //nolint:wrapcheck // strategy names the step
	}
	startPersonalRepoDrainIfSet(ctx, startDrain)
	return nil
}
