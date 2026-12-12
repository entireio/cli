package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// personalRepoPushTimeout bounds one upload.
const personalRepoPushTimeout = 10 * time.Minute

// newPersonalRepoPushCmd is the hidden upload of the personal checkpoint store
// to the personal repository. `personal-repo set` and each new personal
// checkpoint start it detached with --background, which logs to the user
// cache log instead of printing.
func newPersonalRepoPushCmd() *cobra.Command {
	var background bool
	cmd := &cobra.Command{
		Use:    cmdPush,
		Short:  "Upload the personal checkpoint store now",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if background {
				installLogger(cmd, newHomelessLogger)
			}
			// The upload names its repository explicitly in every git command;
			// drop any repository selector inherited from a hook so none can
			// redirect one.
			clearRepoOverrideEnv()
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "personal-repo"), personalRepoPushTimeout)
			defer cancel()
			err := runPersonalRepoPush(ctx, cmd.OutOrStdout())
			if err != nil && background {
				logging.Warn(ctx, "personal checkpoint upload failed", slog.String("error", err.Error()))
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&background, "background", false, "log instead of printing (used by the detached upload)")
	return cmd
}

func runPersonalRepoPush(ctx context.Context, w io.Writer) error {
	ps, err := requirePersonalStore(ctx)
	if errors.Is(err, errPersonalRepoNotSet) {
		return nil
	}
	if err != nil {
		return err
	}
	c, err := activeCoreClient(ctx)
	if err != nil {
		return fmt.Errorf("connect to Entire control plane: %w", err)
	}
	url, err := personalRepoURL(ctx, c, ps)
	if err != nil {
		return fmt.Errorf("checkpoints stay queued: %w", err)
	}
	res, err := strategy.PushPersonalStore(ctx, url, "et/"+ps.Repo)
	if errors.Is(err, strategy.ErrPersonalStoreDrainBusy) {
		return nil
	}
	logging.Info(ctx, "personal checkpoint upload", slog.Int("pushed", res.Pushed), slog.Int("failed", res.Failed))
	if err != nil {
		return fmt.Errorf("upload personal checkpoints: %w", err)
	}
	fmt.Fprintf(w, "Uploaded %d personal %s to et/%s", res.Pushed, pluralize("checkpoint", res.Pushed), ps.Repo)
	if res.Failed > 0 {
		fmt.Fprintf(w, "; %d stay queued", res.Failed)
	}
	fmt.Fprintln(w)
	return nil
}

// clearRepoOverrideEnv removes from this process's environment every variable
// gitrepo.EnvWithoutRepoOverrides drops. Only for a dedicated child process:
// it changes the environment every later subprocess inherits.
func clearRepoOverrideEnv() {
	keep := make(map[string]struct{})
	for _, kv := range gitrepo.EnvWithoutRepoOverrides() {
		name, _, _ := strings.Cut(kv, "=")
		keep[name] = struct{}{}
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := keep[name]; !ok {
			_ = os.Unsetenv(name) // a variable that cannot be unset stays; git commands pass explicit dirs
		}
	}
}
