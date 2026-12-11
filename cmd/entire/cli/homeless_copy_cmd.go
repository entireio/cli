package cli

import (
	"errors"
	"fmt"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

	"github.com/spf13/cobra"
)

// newHomelessCopyCmd is the hidden command post-commit runs to write the
// local transcript copy of a session started outside any repository (see
// strategy.WriteHomelessCopy). It runs outside any repository, so redaction
// is configured with the built-ins and user_redaction.all only, and it fails
// closed: inside a repository, or with any rule unloaded, it writes nothing.
func newHomelessCopyCmd() *cobra.Command {
	var sessionID, agentType, transcript, checkpoint string
	cmd := &cobra.Command{
		Use:    strategy.HomelessCopyCommand,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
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
			return strategy.WriteHomelessCopy(ctx, sessionID, types.AgentType(agentType), transcript, cpID)
		},
	}
	cmd.Flags().StringVar(&sessionID, "session", "", "session ID")
	cmd.Flags().StringVar(&agentType, "agent", "", "agent type")
	cmd.Flags().StringVar(&transcript, "transcript", "", "transcript path")
	cmd.Flags().StringVar(&checkpoint, "checkpoint", "", "marker checkpoint ID")
	return cmd
}
