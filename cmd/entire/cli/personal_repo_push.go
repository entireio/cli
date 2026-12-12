package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/coreapi"
)

// personalRepoPushTimeout bounds one upload.
const personalRepoPushTimeout = 10 * time.Minute

// personalRepoPushRemedy is the command that uploads waiting checkpoints now.
const personalRepoPushRemedy = "entire personal-repo push"

// newPersonalRepoPushCmd uploads the personal checkpoint store to the
// personal repository. `personal-repo set` and each new personal checkpoint
// start it detached with --background, which logs to the user cache log
// instead of printing; run in the foreground it is the remedy for checkpoints
// left waiting.
func newPersonalRepoPushCmd() *cobra.Command {
	var background bool
	cmd := &cobra.Command{
		Use:   cmdPush,
		Short: "Upload waiting personal checkpoints now",
		Long: "Upload the checkpoints waiting in the personal checkpoint store to the personal repository. " +
			"Uploads normally start on their own after each checkpoint; use this when " +
			"`entire personal-repo status` shows checkpoints waiting.\n\n" +
			"Uploads use your `entire login`; ENTIRE_TOKEN and ENTIRE_CHECKPOINT_TOKEN are ignored.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if background {
				installLogger(cmd, newHomelessLogger)
			}
			clearPersonalRepoPushEnv()
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "personal-repo"), personalRepoPushTimeout)
			defer cancel()
			err := runPersonalRepoPush(ctx, cmd.OutOrStdout(), activeCoreClient)
			if err != nil && background {
				logging.Warn(ctx, "personal checkpoint upload failed", slog.String("error", err.Error()))
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&background, "background", false, "log instead of printing (used by the detached upload)")
	_ = cmd.Flags().MarkHidden("background") //nolint:errcheck // the flag is defined just above
	return cmd
}

// runPersonalRepoPush uploads the store when a personal repository is set.
// When the repository cannot be used (unresolvable, no push access, or now
// shared without the user's consent) the checkpoints stay queued and the
// reason is recorded for status and doctor.
func runPersonalRepoPush(ctx context.Context, w io.Writer, newClient func(context.Context) (*coreapi.Client, error)) error {
	ps, err := requirePersonalStore(ctx)
	if errors.Is(err, errPersonalRepoNotSet) {
		fmt.Fprintln(w, "No personal repository is set; checkpoints stay local.")
		return nil
	}
	if err != nil {
		return err
	}
	c, err := newClient(ctx)
	if err != nil {
		return fmt.Errorf("connect to Entire control plane: %w", err)
	}
	url, err := personalRepoTarget(ctx, c, ps)
	if err != nil {
		holdPersonalRepoUploads(ctx, err.Error())
		return fmt.Errorf("checkpoints stay queued: %w", err)
	}
	holdPersonalRepoUploads(ctx, "")
	res, err := strategy.PushPersonalStore(ctx, url, "et/"+ps.Repo)
	if errors.Is(err, strategy.ErrPersonalStoreDrainBusy) {
		fmt.Fprintln(w, "Another upload is running; it will send waiting checkpoints.")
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

// holdPersonalRepoUploads records why uploads are held back ("" clears it).
func holdPersonalRepoUploads(ctx context.Context, reason string) {
	if err := strategy.SetPersonalStoreUploadBlocked(reason); err != nil {
		logging.Warn(ctx, "record personal store upload hold", slog.String("error", err.Error()))
	}
}

// personalRepoPushClearedEnv are the variables the upload removes from its
// own environment: every git repository or object-store selector, so no git
// command it runs can be redirected away from the store's own directory, and
// the environment tokens, so the upload is made as the user's `entire login`
// and never as a CI or checkpoint-remote identity inherited from a hook.
func personalRepoPushClearedEnv() []string {
	vars := gitrepo.NativeReadSelectorEnvVars()
	vars = append(vars, "GIT_INDEX_FILE", auth.EnvTokenVar, remote.CheckpointTokenEnvVar)
	return vars
}

// clearPersonalRepoPushEnv removes personalRepoPushClearedEnv from this
// process's environment. Only for a dedicated process: it changes the
// environment every later subprocess inherits. Names compare
// case-insensitively, as Windows does.
func clearPersonalRepoPushEnv() {
	cleared := personalRepoPushClearedEnv()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(cleared, func(v string) bool { return strings.EqualFold(v, name) }) {
			_ = os.Unsetenv(name) // a variable that cannot be unset stays; git commands pass explicit dirs
		}
	}
}
