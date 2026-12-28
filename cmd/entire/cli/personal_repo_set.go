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
	var noBackfill bool
	cmd := &cobra.Command{
		Use:   "set et/<project>/<repo>",
		Short: "Upload sessions started outside a repository to this Entire repository",
		Long: "Set the private Entire repository the personal store uploads to. " +
			"The repository must exist, you must be able to push to it, and nobody else may be able " +
			"to read it: it must be private, in a project your own account owns, with no other members, " +
			"collaborators or grants. Every upload checks this again and holds the sessions back if " +
			"someone else can read it.\n\n" +
			"Sessions already in the local store are queued for upload unless --no-backfill is given.",
		Example: "  entire personal-repo set et/my-project/sessions",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, repoName, err := parsePersonalRepoRef(args[0])
			if err != nil {
				cmd.SilenceUsage = true
				return err
			}
			clearPersonalRepoEnv()
			return runCore(cmd, func(ctx context.Context, c *coreapi.Client) error {
				return runPersonalRepoSet(ctx, cmd.OutOrStdout(), c, project, repoName, noBackfill, spawnPersonalRepoDrain)
			})
		},
	}
	cmd.Flags().BoolVar(&noBackfill, "no-backfill", false, "upload only sessions written from now on")
	return cmd
}

func runPersonalRepoSet(ctx context.Context, w io.Writer, c *coreapi.Client, project, repoName string, noBackfill bool, startDrain func(context.Context) error) error {
	check, err := checkPersonalRepo(ctx, c, project, repoName)
	if err != nil {
		return err
	}
	ref := project + "/" + repoName
	// Not wrapped: runCore would print only a wrapped API error's bare text.
	switch {
	case check.SharingErr != nil:
		known := ""
		if len(check.Shared) > 0 {
			known = fmt.Sprintf("; it can already be read by others (%s)", strings.Join(check.Shared, "; "))
		}
		return fmt.Errorf("could not check who can read et/%s, so it is not used (%s)%s; choose a private repository in a project only you own",
			ref, check.SharingErr.Error(), known)
	case len(check.Shared) > 0:
		return fmt.Errorf("et/%s can be read by others (%s); choose a private repository in a project only you own",
			ref, strings.Join(check.Shared, "; "))
	}
	if err := checkPersonalRepoObjectFormat(ctx, check.Repo, ref, true); err != nil {
		return err
	}
	ps := settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: ref, RepoID: check.Repo.ID}
	dropped, queued, err := savePersonalRepoSetting(ctx, w, ps, noBackfill)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "✓ Sessions started outside a repository upload to et/%s\n", ref)
	if dropped > 0 {
		fmt.Fprintf(w, "%d existing %s local only; new ones upload.\n", dropped, countStay("session", dropped))
	}
	if queued > 0 {
		fmt.Fprintf(w, "Queued %d existing %s for upload.\n", queued, pluralize("session", queued))
	}
	if err := startDrain(ctx); err != nil {
		fmt.Fprintf(w, "Could not start the upload (%v); sessions stay queued. Run `%s` to upload them.\n", err, personalRepoPushRemedy)
	}
	return nil
}

// savePersonalRepoSetting saves ps under the personal store lock, so no
// upload runs meanwhile, and then queues the session refs already written or,
// with noBackfill, removes them from the queue so they stay local only. Both
// queue changes are all or nothing. Refs written later are queued when
// written. If the queue cannot be changed, the setting is rolled back before
// the lock is released (rollbackPersonalRepoSetting). Returns how many refs
// were dropped and queued.
func savePersonalRepoSetting(ctx context.Context, w io.Writer, ps settings.PersonalStore, noBackfill bool) (dropped, queued int, err error) {
	lock, err := strategy.LockPersonalStore(ctx, strategy.PersonalStoreLockWait, func() { fmt.Fprintln(w, personalRepoLockWaitNote) })
	if err != nil {
		return 0, 0, err //nolint:wrapcheck // strategy names the store and lock
	}
	defer lock.Release()
	previous, prevErr := settings.LoadPersonalStore(ctx)
	if err := settings.SavePersonalStore(ctx, ps); err != nil {
		return 0, 0, err //nolint:wrapcheck // settings names the block and file
	}
	if noBackfill {
		if dropped, err = lock.DropQueued(ctx); err == nil {
			clearPersonalRepoHold(ctx)
			return dropped, 0, nil
		}
		err = fmt.Errorf("leave existing sessions local: %w", err)
	} else {
		if queued, err = lock.QueueAll(ctx); err == nil {
			clearPersonalRepoHold(ctx)
			return 0, queued, nil
		}
		err = fmt.Errorf("queue existing sessions: %w", err)
	}
	return 0, 0, errors.Join(err, rollbackPersonalRepoSetting(ctx, previous, prevErr))
}

// clearPersonalRepoHold drops the previous repository's hold-back reason. It
// runs under the lock that saved the new setting, so a reason an upload
// records afterwards, about the new repository, is kept.
func clearPersonalRepoHold(ctx context.Context) {
	if err := strategy.SetPersonalStoreUploadBlocked(""); err != nil {
		logging.Warn(ctx, "clear personal store upload hold", slog.String("error", err.Error()))
	}
}

// rollbackPersonalRepoSetting undoes a saved setting whose queue change
// failed, leaving the queue as it was. It restores the previous setting when
// that was read; otherwise, or when restoring fails, it removes the block, so
// no upload can send sessions the user meant to keep local.
func rollbackPersonalRepoSetting(ctx context.Context, previous *settings.PersonalStore, prevErr error) error {
	if previous != nil && prevErr == nil {
		restoreErr := settings.SavePersonalStore(ctx, *previous)
		if restoreErr == nil {
			return nil
		}
		prevErr = restoreErr
	}
	if err := settings.ClearPersonalStore(ctx); err != nil && !errors.Is(err, settings.ErrNoPersonalStore) {
		return fmt.Errorf("the personal repository setting could not be rolled back: %w", errors.Join(prevErr, err))
	}
	if prevErr != nil {
		return fmt.Errorf("the previous personal repository setting could not be restored (%w), so uploads are off; run `entire personal-repo set` again", prevErr)
	}
	return nil
}

// countStay is "1 session stays" / "2 sessions stay".
func countStay(noun string, n int) string {
	if n == 1 {
		return noun + " stays"
	}
	return pluralize(noun, n) + " stay"
}

// errPersonalRepoNotSet is returned by the commands that need a personal
// repository when none is set.
var errPersonalRepoNotSet = errors.New("no personal repository is set; run `entire personal-repo set et/<project>/<repo>`")
