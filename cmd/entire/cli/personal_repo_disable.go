package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

func newPersonalRepoDisableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "disable",
		Short: "Stop uploading the personal checkpoint store",
		Long: "Unset the personal repository. Checkpoints already uploaded stay in it; " +
			"local checkpoints stay in the local store and are no longer uploaded.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			ctx := cmd.Context()
			if err := settings.ClearPersonalStore(ctx); err != nil {
				if errors.Is(err, settings.ErrNoPersonalStore) {
					fmt.Fprintln(cmd.OutOrStdout(), "No personal repository is set.")
					return nil
				}
				return err //nolint:wrapcheck // settings names the block and file
			}
			fmt.Fprintln(cmd.OutOrStdout(), "✓ Personal checkpoints are no longer uploaded.")
			if path, checkpoints, _, err := strategy.PersonalStoreUsage(ctx); err == nil && checkpoints > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "  %d local %s stay at %s.\n", checkpoints, pluralize("checkpoint", checkpoints), path)
			}
			return nil
		},
	}
}
