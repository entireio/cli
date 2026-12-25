package cli

import (
	"fmt"

	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

	"github.com/spf13/cobra"
)

// newPersonalRepoResetCmd is `entire personal-repo reset`: it removes the
// local personal store. Sessions still running write it again at their next
// turn end.
func newPersonalRepoResetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Remove the local store of sessions started outside a repository",
		Long: "Removes the local personal store and everything in it: the stored sessions, their " +
			"redaction cache and locks. The next turn of a session started outside a repository " +
			"creates it again, as a new copy: what was already uploaded to the personal repository " +
			"stays there. Asks for confirmation; pass --force to skip it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			w := cmd.OutOrStdout()
			dir, exists, err := strategy.PersonalStoreLocation()
			if err != nil {
				return err //nolint:wrapcheck // strategy names the directory
			}
			if !exists {
				fmt.Fprintf(w, "No personal store at %s; nothing to remove.\n", dir)
				return nil
			}
			_, sessions, size, err := strategy.PersonalStoreUsage(ctx)
			if err != nil {
				return err //nolint:wrapcheck // strategy names the step
			}
			label := fmt.Sprintf("the personal store %s (%d %s, %s)", dir, sessions, pluralize("session", sessions), humanizeBytes(int(size)))
			fmt.Fprintf(w, "This removes %s.\n", label)
			proceed, err := confirmControlPlaneDeletion(ctx, w, label, forceRequested(cmd), interactive.CanPromptInteractively())
			if err != nil || !proceed {
				return err
			}
			removed, err := strategy.ResetPersonalStore(ctx)
			if err != nil {
				return err //nolint:wrapcheck // strategy names the directory
			}
			fmt.Fprintf(w, "✓ Removed %s\n", removed)
			return nil
		},
	}
	addForceFlag(cmd)
	return cmd
}
