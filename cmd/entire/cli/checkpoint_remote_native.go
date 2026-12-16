package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

// Configure-time checks for an Entire checkpoint repository
// (--checkpoint-remote entire:<project>/<repo>). For now one is supported
// only when the code repository is itself Entire-native; checkpoints then go
// to entire://<origin's cluster>/et/<project>/<repo>, and only as git-refs
// refs (refs/entire/checkpoints/*), never on the entire/checkpoints/v1 branch.

// nativeStoreDryRunTimeout bounds the write-access probe.
const nativeStoreDryRunTimeout = 30 * time.Second

// nativeStoreDryRunPush probes write access to the checkpoint repository.
// Swapped in tests.
var nativeStoreDryRunPush = dryRunPushToStore

// checkEntireCheckpointRemote runs, once per invocation and before anything
// is written, the checks that belong to setting --checkpoint-remote: the note
// that switching stores hides the old store's history on entire.io and, for
// an Entire checkpoint repository, the Entire-native origin and git-refs
// backend it requires (refused), whether entire.io will link it (warned) and
// write access (probed). backend is the checkpoint backend this invocation
// applies, "" when it leaves the current one in place.
func (opts *EnableOptions) checkEntireCheckpointRemote(ctx context.Context, w io.Writer, backend string) error {
	if opts.checkpointRemoteChecked {
		return nil
	}
	opts.checkpointRemoteChecked = true
	if opts.CheckpointRemote == "" {
		// enable can change the backend without repeating the store.
		return configuredEntireStoreBackendError(ctx, backend)
	}
	repo, ok := entireStoreRepo(opts.CheckpointRemote)
	if !ok {
		warnCheckpointRemoteSwitch(ctx, w, opts.CheckpointRemote)
		return nil
	}
	if err := remote.EntireStoreOriginError(ctx); err != nil {
		return fmt.Errorf("%w; use a github: or gitlab: checkpoint repository instead", err)
	}
	if err := entireStoreBackendError(ctx, repo, backend); err != nil {
		return err
	}
	warnCheckpointRemoteSwitch(ctx, w, opts.CheckpointRemote)

	originURL, err := remote.GetRemoteURL(ctx, "origin")
	if err != nil {
		return nil //nolint:nilerr // EntireStoreOriginError just read origin; nothing more to check
	}
	origin, err := gitremote.ParseURL(originURL)
	if err != nil {
		return nil //nolint:nilerr // EntireStoreOriginError just parsed origin; nothing more to check
	}
	if project, _, _ := strings.Cut(repo, "/"); !strings.EqualFold(project, origin.Owner) {
		fmt.Fprintln(w, tuiutil.SanitizeDisplayText(fmt.Sprintf(
			"Warning: checkpoints in %s/%s won't appear on entire.io: entire.io links a checkpoint repository only in the code repository's own project (%s). Clones that haven't confirmed %s/%s for themselves (entire configure --local) push checkpoints to origin instead.",
			gitremote.ForgeNative, repo, origin.Owner, gitremote.ForgeNative, repo)))
		return nil
	}
	storeURL := "entire://" + origin.HostPort() + "/" + gitremote.ForgeNative + "/" + repo
	if err := nativeStoreDryRunPush(ctx, storeURL); err != nil {
		fmt.Fprintln(w, tuiutil.SanitizeDisplayText(fmt.Sprintf("Warning: couldn't confirm you can push to %s/%s: %v", gitremote.ForgeNative, repo, err)))
	}
	return nil
}

// entireStoreRepo returns the project/repo of an entire:<project>/<repo>
// --checkpoint-remote value; ok is false for any other provider or a
// malformed value.
func entireStoreRepo(flagValue string) (repo string, ok bool) {
	provider, repo, err := parseCheckpointRemoteFlag(flagValue)
	return repo, err == nil && provider == checkpointProviderEntire
}

// configuredEntireStoreBackendError is entireStoreBackendError for the
// checkpoint_remote already in effect, when backend changes without the store
// being named again. nil when backend is "" (nothing changes), when no entire
// store is configured, and for unreadable settings. The configured repo is
// used as is: a malformed one is still an Entire store and must not slip past
// this check by failing to parse.
func configuredEntireStoreBackendError(ctx context.Context, backend string) error {
	if backend == "" {
		return nil
	}
	merged, err := settings.Load(ctx)
	if err != nil {
		return nil //nolint:nilerr // unreadable settings surface when they are next loaded
	}
	cr := merged.GetCheckpointRemote()
	if cr == nil || !strings.EqualFold(strings.TrimSpace(cr.Provider), checkpointProviderEntire) {
		return nil
	}
	return entireStoreBackendError(ctx, strings.TrimSpace(cr.Repo), backend)
}

// entireStoreBackendError refuses an Entire checkpoint repository on the
// git-branch backend: it takes only the git-refs backend's
// refs/entire/checkpoints/* refs, never the entire/checkpoints/v1 branch.
// repo is the store's <project>/<repo>; backend is the backend this
// invocation applies, "" for the one in effect. nil for the git-refs backend
// and an unreadable
// checkpoints config (that error surfaces when checkpoints are opened).
func entireStoreBackendError(ctx context.Context, repo, backend string) error {
	if typ, err := resolveCheckpointBackendType(backend); backend != "" && err == nil {
		backend = typ // the "refs"/"branch" aliases name the same backends
	}
	if backend == checkpoint.BackendTypeGitRefs {
		return entireStoreUnconvertedError(ctx, repo)
	}
	if backend == "" && !branchBackendInEffect(ctx) {
		return nil
	}
	// repo can come from committed settings: no terminal escapes in the error.
	repo = tuiutil.SanitizeDisplayText(repo)
	return fmt.Errorf("%s/%s is an Entire checkpoint repository, which takes checkpoints only as refs/entire/checkpoints/* refs, not on the entire/checkpoints/v1 branch this repository uses; switch with `entire configure --checkpoint-backend %s`, or pass --checkpoint-backend %s with --checkpoint-remote",
		gitremote.ForgeNative, repo, checkpoint.BackendTypeGitRefs, checkpoint.BackendTypeGitRefs)
}

// entireStoreUnconvertedError refuses the switch from git-branch to git-refs
// for an Entire checkpoint repository while checkpoints on the
// entire/checkpoints/v1 branch have no ref yet. That store never receives the
// v1 branch, `entire doctor migrate-checkpoints` converts them only while
// git-branch is still the primary backend, and the switch back is refused
// (entireStoreBackendError), so switching first would strand them for good.
// Diverged checkpoints do not count (unconvertedV1Count).
// nil once git-refs is already in effect, and when nothing is left to
// convert. A failed count refuses too: the switch cannot be undone.
func entireStoreUnconvertedError(ctx context.Context, repo string) error {
	if !branchBackendInEffect(ctx) {
		return nil
	}
	n, err := countUnconvertedV1Checkpoints(ctx)
	if err != nil {
		return fmt.Errorf("check for checkpoints still on the entire/checkpoints/v1 branch before switching to %s: %w", checkpoint.BackendTypeGitRefs, err)
	}
	if n == 0 {
		return nil
	}
	repo = tuiutil.SanitizeDisplayText(repo)
	return fmt.Errorf("%d checkpoint(s) on the entire/checkpoints/v1 branch have no refs/entire/checkpoints/* ref yet, and %s/%s never receives that branch; run `entire doctor migrate-checkpoints` first (it converts them only while git-branch is the primary backend), then switch to %s",
		n, gitremote.ForgeNative, repo, checkpoint.BackendTypeGitRefs)
}

// countUnconvertedV1Checkpoints is how many checkpoints
// `entire doctor migrate-checkpoints` would still convert: a dry run over the
// same v1 copies (unconvertedV1Count). Swapped in tests.
var countUnconvertedV1Checkpoints = func(ctx context.Context) (int, error) {
	repo, err := strategy.OpenRepository(ctx)
	if err != nil {
		return 0, fmt.Errorf("open repository: %w", err)
	}
	defer repo.Close()
	result, err := checkpoint.MigrateBranchToRefs(ctx, repo, checkpoint.MigrateOptions{
		DryRun:      true,
		ReadRemotes: strategy.CheckpointReadRemotes(ctx),
	})
	if err != nil {
		return 0, fmt.Errorf("dry-run migration: %w", err)
	}
	return unconvertedV1Count(result), nil
}

// unconvertedV1Count is how many checkpoints a dry-run migration found that
// only a migration before the switch can convert. Diverged checkpoints are
// left out: `entire doctor migrate-checkpoints` still resolves them after the
// switch (ResolveDivergedLegacyCheckpoints) and queues their refs for the
// store, so they block nothing, and counting them would keep a clone that
// cannot choose a copy (no terminal) from ever switching.
func unconvertedV1Count(result checkpoint.MigrateResult) int {
	return len(result.Migrated)
}

// branchBackendInEffect reports whether the checkpoints config in effect
// selects the git-branch backend (none configured does). An unreadable config
// is not reported: that error surfaces when checkpoints are opened.
func branchBackendInEffect(ctx context.Context) bool {
	cfg, err := settings.LoadCheckpointsConfig(ctx)
	return err == nil && !checkpoint.PrimaryIsRefs(cfg)
}

// warnCheckpointRemoteSwitch tells the user that replacing a configured
// checkpoint_remote leaves the old store's checkpoints behind: entire.io shows
// a repository's checkpoints from its current store only.
func warnCheckpointRemoteSwitch(ctx context.Context, w io.Writer, next string) {
	provider, repo, err := parseCheckpointRemoteFlag(next)
	if err != nil {
		return
	}
	s, err := settings.Load(ctx)
	if err != nil {
		return
	}
	old := s.GetCheckpointRemote()
	if old == nil || (strings.EqualFold(strings.TrimSpace(old.Provider), provider) && strings.EqualFold(strings.TrimSpace(old.Repo), repo)) {
		return
	}
	fmt.Fprintf(w, "Note: checkpoints already saved to %s:%s stay there, and entire.io will stop showing them for this repository. New checkpoints go to %s:%s.\n",
		tuiutil.SanitizeDisplayText(strings.TrimSpace(old.Provider)), tuiutil.SanitizeDisplayText(strings.TrimSpace(old.Repo)), provider, repo)
}

// noteEntireStoreSavedLocally tells the user that an Entire checkpoint
// repository saved to settings.local.json applies to this clone only:
// entire.io reads checkpoint_remote from the committed settings.json.
func noteEntireStoreSavedLocally(w io.Writer, flagValue, targetFile string) {
	if _, ok := entireStoreRepo(flagValue); !ok || targetFile != settings.EntireSettingsLocalFile {
		return
	}
	fmt.Fprintf(w, "Note: entire.io reads checkpoint_remote only from %s, so it won't show these checkpoints until the setting is there: run the same command with --project and commit the file.\n", settings.EntireSettingsFile)
}

// dryRunPushToStore runs a dry-run push to the checkpoint repository through
// git-remote-entire, which asks the server for push access without sending
// objects. --no-verify keeps our own pre-push hook out of it.
func dryRunPushToStore(ctx context.Context, pushURL string) error {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		// No repository to probe from; nothing to report.
		return nil
	}
	if _, err := gitRunner(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		// No commit to name in the refspec yet (fresh repository).
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, nativeStoreDryRunTimeout)
	defer cancel()
	cmd := execx.NonInteractive(ctx, "git", "push", "--dry-run", "--no-verify", "--quiet", pushURL, "HEAD:refs/entire/checkpoints/preflight")
	cmd.Dir = root
	cmd.WaitDelay = execx.KillWaitDelay
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	stderr := &limitedWriter{limit: maxGitStderr}
	cmd.Stdout, cmd.Stderr = io.Discard, stderr
	if err := cmd.Run(); err != nil {
		if detail := redactGitStderr(stderr.buf.String()); detail != "" {
			return fmt.Errorf("%s", detail)
		}
		return fmt.Errorf("git push --dry-run: %w", err)
	}
	return nil
}
