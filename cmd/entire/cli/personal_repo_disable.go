package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

func newPersonalRepoDisableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "disable",
		Short: "Stop uploading sessions started outside a repository",
		Long: "Unset the personal repository. Sessions already uploaded stay in it; local sessions " +
			"stay in the local store and are no longer uploaded.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return runPersonalRepoDisable(cmd.Context(), cmd.OutOrStdout())
		},
	}
}

// runPersonalRepoDisable clears the setting, even one that no longer loads.
// It runs under the personal store lock, after any running upload or set
// finishes, so no upload sends after it.
func runPersonalRepoDisable(ctx context.Context, w io.Writer) error {
	lock, err := strategy.LockPersonalStore(ctx, strategy.PersonalStoreLockWait, func() { fmt.Fprintln(w, personalRepoLockWaitNote) })
	if err != nil {
		return err //nolint:wrapcheck // strategy names the store and lock
	}
	defer lock.Release()
	ps, _ := settings.LoadPersonalStore(ctx) //nolint:errcheck // an unreadable block is cleared all the same
	if err := settings.ClearPersonalStore(ctx); err != nil {
		if errors.Is(err, settings.ErrNoPersonalStore) {
			fmt.Fprintln(w, "No personal repository is set.")
			return nil
		}
		return err //nolint:wrapcheck // settings names the block and file
	}
	fmt.Fprintln(w, "✓ Sessions started outside a repository are no longer uploaded.")
	if ps != nil {
		fmt.Fprintf(w, "  Uploaded sessions stay in et/%s.\n", ps.Repo)
	}
	if path, sessions, _, err := strategy.PersonalStoreUsage(ctx); err == nil && sessions > 0 {
		fmt.Fprintf(w, "  %d local %s at %s.\n", sessions, countStay("session", sessions), path)
	}
	return nil
}
