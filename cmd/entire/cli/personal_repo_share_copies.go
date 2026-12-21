package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// newPersonalRepoShareCopiesCmd answers, without a push, the question a push
// asks once: may copies of sessions started outside a repository go to the
// repositories they commit in?
func newPersonalRepoShareCopiesCmd() *cobra.Command {
	var yes, off bool
	cmd := &cobra.Command{
		Use:   "share-copies",
		Short: "Share sessions started outside a repository with the repositories they commit in",
		Long: "A session started outside any repository that commits in a repository keeps a copy of its log " +
			"in that repository, from the turn it first committed there on, redacted with your rules and the " +
			"repository's. The copy includes every later turn of the session, also work in other folders and " +
			"repositories; turns whose working folder is in another repository are also redacted with that " +
			"repository's rules, or left out when they cannot be applied (work reached from another folder, by " +
			"path, gets only your rules and the copy's repository's). It is pushed with the repository's checkpoints, so its readers can see it, but " +
			"only after you agree once, for every repository: here, or when a push asks. --off keeps marker " +
			"checkpoints only and deletes the local copies on the next push.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return runPersonalRepoShareCopies(cmd.Context(), cmd.OutOrStdout(), yes, off)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "agree without asking")
	cmd.Flags().BoolVar(&off, "off", false, "stop copying; commits keep their marker checkpoints")
	cmd.MarkFlagsMutuallyExclusive("yes", "off")
	return cmd
}

func runPersonalRepoShareCopies(ctx context.Context, w io.Writer, yes, off bool) error {
	if off {
		if err := settings.SaveSessionCopies(ctx, false, time.Now()); err != nil {
			return err //nolint:wrapcheck // settings names the block and file
		}
		fmt.Fprintln(w, "✓ Session copies are off. Commits keep their marker checkpoints; local copies are deleted on the next push.")
		fmt.Fprintln(w, "  Copies already pushed stay on their remotes.")
		return nil
	}
	ok, err := confirmPluginAction(ctx, w, "Share sessions started outside a repository, including their later work in other folders, with the readers of every repository they commit in?", yes)
	if errors.Is(err, errConfirmNeedsTerminal) {
		return errors.New("confirmation needs a terminal; re-run with --yes")
	}
	if err != nil {
		return handleFormCancellation(w, "Share session copies", err)
	}
	if !ok {
		fmt.Fprintln(w, "Nothing changed.")
		return nil
	}
	if err := settings.SaveSessionCopies(ctx, true, time.Now()); err != nil {
		return err //nolint:wrapcheck // settings names the block and file
	}
	fmt.Fprintln(w, "✓ Session copies will be pushed with each repository's checkpoints.")
	fmt.Fprintln(w, "  Stop with: entire personal-repo share-copies --off")
	return nil
}
