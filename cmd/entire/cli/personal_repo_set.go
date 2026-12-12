package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/coreapi"
)

func newPersonalRepoSetCmd() *cobra.Command {
	var allowShared, noBackfill bool
	cmd := &cobra.Command{
		Use:   "set et/<project>/<repo>",
		Short: "Upload the personal checkpoint store to this Entire repository",
		Long: "Set the private Entire repository the personal checkpoint store uploads to. " +
			"The repository must exist and you must be able to push to it. A repository others " +
			"can read (not private, in a project your account does not own, or with other members) " +
			"is refused unless --allow-shared is given.\n\n" +
			"Checkpoints already in the local store are queued for upload unless --no-backfill is given.",
		Example: "  entire personal-repo set et/my-project/sessions",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, repoName, err := parsePersonalRepoRef(args[0])
			if err != nil {
				cmd.SilenceUsage = true
				return err
			}
			return runCore(cmd, func(ctx context.Context, c *coreapi.Client) error {
				return runPersonalRepoSet(ctx, cmd.OutOrStdout(), c, project, repoName, allowShared, noBackfill, spawnPersonalRepoDrain)
			})
		},
	}
	cmd.Flags().BoolVar(&allowShared, "allow-shared", false, "allow a repository other people can read")
	cmd.Flags().BoolVar(&noBackfill, "no-backfill", false, "upload only checkpoints written from now on")
	return cmd
}

func runPersonalRepoSet(ctx context.Context, w io.Writer, c *coreapi.Client, project, repoName string, allowShared, noBackfill bool, startDrain func(context.Context) error) error {
	check, err := checkPersonalRepo(ctx, c, project, repoName)
	if err != nil {
		return err
	}
	ref := project + "/" + repoName
	switch {
	case check.SharingErr != nil && !allowShared:
		return fmt.Errorf("could not check who can read et/%s, so it is not used: %w; pass --allow-shared to use it anyway", ref, check.SharingErr)
	case check.SharingErr != nil:
		fmt.Fprintf(w, "Warning: could not check who can read et/%s: %v\n", ref, check.SharingErr)
	case len(check.Shared) > 0 && !allowShared:
		return fmt.Errorf("et/%s can be read by others (%s); choose a private repository in a project only you own, or pass --allow-shared",
			ref, strings.Join(check.Shared, "; "))
	case len(check.Shared) > 0:
		fmt.Fprintf(w, "Warning: et/%s can be read by others: %s\n", ref, strings.Join(check.Shared, "; "))
	}
	// Before the setting exists, so no upload it would start can send what
	// --no-backfill leaves local: checkpoints are queued when written.
	dropped := 0
	if noBackfill {
		if dropped, err = strategy.DropQueuedPersonalCheckpoints(ctx); err != nil {
			return fmt.Errorf("leave existing personal checkpoints local: %w", err)
		}
	}
	ps := settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: ref, RepoID: check.Repo.ID, AllowShared: allowShared}
	if err := settings.SavePersonalStore(ctx, ps); err != nil {
		return err //nolint:wrapcheck // settings names the block and file
	}
	fmt.Fprintf(w, "✓ Personal checkpoints upload to et/%s\n", ref)
	if dropped > 0 {
		fmt.Fprintf(w, "%d existing %s stay local only; new ones upload.\n", dropped, pluralize("checkpoint", dropped))
	}
	if !noBackfill {
		queued, err := strategy.QueuePersonalCheckpoints(ctx)
		if err != nil {
			return fmt.Errorf("queue existing personal checkpoints: %w", err)
		}
		if queued > 0 {
			fmt.Fprintf(w, "Queued %d existing %s for upload. Entire indexes checkpoints from the last %d days; older ones are stored but not shown.\n",
				queued, pluralize("checkpoint", queued), personalStoreBackfillWindowDays)
		}
	}
	if err := strategy.SetPersonalStoreUploadBlocked(""); err != nil {
		logging.Warn(ctx, "clear personal store upload hold", slog.String("error", err.Error()))
	}
	if err := startDrain(ctx); err != nil {
		fmt.Fprintf(w, "Could not start the upload (%v); checkpoints stay queued. Run `%s` to upload them.\n", err, personalRepoPushRemedy)
	}
	return nil
}

// errPersonalRepoNotSet is returned by the commands that need a personal
// repository when none is set.
var errPersonalRepoNotSet = errors.New("no personal repository is set; run `entire personal-repo set et/<project>/<repo>`")
