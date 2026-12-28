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
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/coreapi"
)

// personalRepoPushTimeout bounds one upload's work, and separately its wait
// for a running upload (which its own timeout bounds), so time spent waiting
// never shortens the push.
const personalRepoPushTimeout = 10 * time.Minute

// personalRepoPushRemedy is the command that uploads waiting sessions now.
const personalRepoPushRemedy = "entire personal-repo push"

// newPersonalRepoPushCmd uploads the personal store to the personal
// repository. `personal-repo set` and each session ref write start it
// detached with --background, which logs to the homeless log instead of
// printing; run in the foreground it is the remedy for sessions left waiting.
func newPersonalRepoPushCmd() *cobra.Command {
	var background bool
	cmd := &cobra.Command{
		Use:   cmdPush,
		Short: "Upload waiting sessions now",
		Long: "Upload the sessions waiting in the personal store to the personal repository. " +
			"Uploads normally start on their own after each turn; use this when " +
			"`entire personal-repo status` shows sessions waiting. Like every upload, it first " +
			"checks that nobody but you can read the repository, and holds the sessions back otherwise.\n\n" +
			"Uploads use your `entire login`; ENTIRE_TOKEN and ENTIRE_CHECKPOINT_TOKEN are ignored.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if background {
				installLogger(cmd, newHomelessLogger)
			}
			clearPersonalRepoEnv()
			ctx := logging.WithComponent(cmd.Context(), "personal-repo")
			err := runPersonalRepoPush(ctx, cmd.OutOrStdout(), personalRepoCoreClient(cmd))
			if err != nil && background {
				logging.Warn(ctx, "personal store upload failed", slog.String("error", err.Error()))
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&background, "background", false, "log instead of printing (used by the detached upload)")
	_ = cmd.Flags().MarkHidden("background") //nolint:errcheck // the flag is defined just above
	return cmd
}

// runPersonalRepoPush uploads the store when a personal repository is set.
// It takes the personal store lock first, so the setting it reads and the
// queue it sends cannot change until it is done; with an upload already
// waiting for the lock, this one has nothing to do. Before every push it
// checks again that the repository can be used (resolvable, pushable, and
// readable by nobody but the owner); otherwise the sessions stay queued and
// the reason is recorded for status and doctor. The wait for the lock and the
// upload itself each get personalRepoPushTimeout.
func runPersonalRepoPush(ctx context.Context, w io.Writer, newClient func(context.Context) (*coreapi.Client, error)) error {
	waitCtx, cancelWait := context.WithTimeout(ctx, personalRepoPushTimeout)
	lock, err := strategy.LockPersonalStore(waitCtx, strategy.PersonalStoreLockDrain, nil)
	cancelWait()
	if errors.Is(err, strategy.ErrPersonalStoreDrainBusy) {
		fmt.Fprintln(w, "Another upload is running; it will send waiting sessions.")
		return nil
	}
	if err != nil {
		return err //nolint:wrapcheck // strategy names the store and lock
	}
	defer lock.Release()
	ctx, cancel := context.WithTimeout(ctx, personalRepoPushTimeout)
	defer cancel()
	ps, err := requirePersonalStore(ctx)
	if errors.Is(err, errPersonalRepoNotSet) {
		fmt.Fprintln(w, "No personal repository is set; sessions stay local.")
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
		return fmt.Errorf("sessions stay queued: %w", err)
	}
	holdPersonalRepoUploads(ctx, "")
	res, err := lock.Push(ctx, url, personalRepoRecheck(c, ps))
	logging.Info(ctx, "personal store upload",
		slog.Int("pushed", res.Pushed), slog.Int("failed", res.Failed))
	if err != nil {
		return fmt.Errorf("upload sessions (%d uploaded, %d stay queued): %w", res.Pushed, res.Failed, err)
	}
	fmt.Fprintf(w, "Uploaded %d %s to et/%s\n", res.Pushed, pluralize("session", res.Pushed), ps.Repo)
	return nil
}

// personalRepoRecheck is the check the upload runs before each push pass:
// the first pass pushes right after runPersonalRepoPush's own check, so it
// passes once; every later pass runs personalRepoTarget again and, when the
// repository can no longer be used, records why and stops the drain.
func personalRepoRecheck(c *coreapi.Client, ps *settings.PersonalStore) func(context.Context) error {
	checked := true
	return func(ctx context.Context) error {
		if checked {
			checked = false
			return nil
		}
		if _, err := personalRepoTarget(ctx, c, ps); err != nil {
			holdPersonalRepoUploads(ctx, err.Error())
			return fmt.Errorf("sessions stay queued: %w", err)
		}
		return nil
	}
}

// personalRepoCoreClient is activeCoreClient for a personal-repo command that
// builds its Core client lazily. With --insecure-http-auth it opts into plain
// HTTP token exchange first, as runCoreClient does: the client's token
// manager freezes that setting when it is built.
func personalRepoCoreClient(cmd *cobra.Command) func(context.Context) (*coreapi.Client, error) {
	if insecureHTTPRequested(cmd) {
		enableInsecureHTTP()
	}
	return activeCoreClient
}

// enableInsecureHTTP is auth.EnableInsecureHTTP; tests swap it because the
// real switch is process-wide and cannot be turned off.
var enableInsecureHTTP = auth.EnableInsecureHTTP

// personalRepoLockWaitNote is printed while set or disable waits for the
// personal store lock, held by an upload or another set or disable.
const personalRepoLockWaitNote = "Waiting for a running personal store upload or personal-repo change to finish…"

// holdPersonalRepoUploads records why uploads are held back ("" clears it).
func holdPersonalRepoUploads(ctx context.Context, reason string) {
	if err := strategy.SetPersonalStoreUploadBlocked(reason); err != nil {
		logging.Warn(ctx, "record personal store upload hold", slog.String("error", err.Error()))
	}
}

// personalRepoClearedEnv are the variables every personal-repo command that
// reaches Core or the repository removes from its own environment: every git
// repository or object-store selector, so no git command it runs can be
// redirected away from the store's own directory, and the environment tokens,
// so set, status and the upload all act as the user's `entire login`, never
// as a CI or checkpoint-remote identity inherited from a shell or hook. One
// identity checks the repository and uploads to it.
func personalRepoClearedEnv() []string {
	vars := gitrepo.NativeReadSelectorEnvVars()
	vars = append(vars, "GIT_INDEX_FILE", auth.EnvTokenVar, remote.CheckpointTokenEnvVar)
	return vars
}

// clearPersonalRepoEnv removes personalRepoClearedEnv from this
// process's environment. Only for a dedicated process: it changes the
// environment every later subprocess inherits. Names compare
// case-insensitively, as Windows does.
func clearPersonalRepoEnv() {
	cleared := personalRepoClearedEnv()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(cleared, func(v string) bool { return strings.EqualFold(v, name) }) {
			_ = os.Unsetenv(name) // a variable that cannot be unset stays; git commands pass explicit dirs
		}
	}
}
