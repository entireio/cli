package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/antigravity"
	codexagent "github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/uiform"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/cmd/entire/cli/vercelconfig"
	"github.com/entireio/cli/cmd/entire/cli/worktreedir"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Config path display strings
const (
	configDisplayProject = ".entire/settings.json"
	configDisplayLocal   = ".entire/settings.local.json"
)

// Flag names used across setup commands.
const (
	agentFlagName            = "agent"
	flagCheckpointRemote     = "checkpoint-remote"
	flagCheckpointBackend    = "checkpoint-backend"
	flagCheckpointPushPolicy = "checkpoint-push-policy"
	flagSkipPushSessions     = "skip-push-sessions"
	flagSummarizeModel       = "summarize-model"
	flagSummarizeAgent       = "summarize-provider"
	flagSummarizeTimeout     = "summarize-timeout-seconds"
	flagSessionIntent        = "session-intent"
	flagOverlapCheck         = "overlap-check"
	flagTelemetry            = "telemetry"
	flagAbsoluteGitHookPath  = "absolute-git-hook-path"
	flagForce                = "force"
	flagSearchSkill          = "search-skill"
	flagAgentHelpSkill       = "agent-help-skill"
	flagImportHistory        = "import-history"
	checkpointProviderGitHub = "github"
	checkpointProviderGitLab = "gitlab"
)

// checkpointRemoteFlagUsage is the shared --checkpoint-remote help text. Both
// `enable` and `configure` register the flag, so it lives here rather than being
// spelled twice, for the same reason as checkpointBackendFlagUsage.
const checkpointRemoteFlagUsage = "Checkpoint remote in provider:owner/repo format; providers: " +
	checkpointProviderGitHub + ", " + checkpointProviderGitLab + " (e.g., github:org/checkpoints-repo)"

// externalAgentsAutoEnabledNotice is printed when picking an external summary
// provider implicitly turns the external_agents setting on. It tells the user
// that the change applies beyond summary generation, without exposing the
// underlying flag name or discovery mechanics.
const externalAgentsAutoEnabledNotice = "Note: external agents are now enabled for the rest of Entire too — not just summaries."

// EnableOptions holds the flags for `entire enable`.
type EnableOptions struct {
	UseLocalSettings       bool
	UseProjectSettings     bool
	ForceHooks             bool
	SkipPushSessions       bool
	CheckpointRemote       string
	CheckpointPushRemote   string
	checkpointRemoteChoice *enableCheckpointRemoteChoice
	// errOut is the command's error stream, where prompts at the end of setup
	// render; see promptErrOut.
	errOut io.Writer
	// CheckpointBackend selects the persistent checkpoint storage backend
	// ("branch"/"refs" or the canonical "git-branch"/"git-refs"). Empty leaves
	// the current/default (git-branch) backend in place.
	CheckpointBackend   string
	Telemetry           bool
	AbsoluteGitHookPath bool
	// SuppressDoneMessage tells `runEnableInteractive` to skip its final
	// "Ready." line and the "commit the configuration files" hint. Set
	// when the caller is running the bootstrap flow, which takes over
	// presentation of the final state (commit, push, done).
	SuppressDoneMessage bool
	Yes                 bool
	// ImportHistory opts into importing the selected agents' pre-existing
	// session history during first-time setup. Deliberately NOT implied by
	// Yes: ingesting a month of local transcripts is not a setup default (see
	// maybeOfferSessionImport).
	ImportHistory  bool
	SearchSkill    bool
	AgentHelpSkill bool
	// NoCommitOffer lists the configuration still to commit without offering
	// to commit it. Set by `entire agent add`, a targeted command that should
	// not end in a prompt about files beyond the one agent it touched.
	NoCommitOffer bool
	// configCleanBefore is the shared config files that had no uncommitted
	// changes before setup wrote anything; see snapshotCleanConfig.
	configCleanBefore map[string]struct{}
}

// promptErrOut is the error stream prompts render on: the command's, when the
// caller recorded it, otherwise the process's.
func (opts *EnableOptions) promptErrOut() io.Writer {
	if opts.errOut != nil {
		return opts.errOut
	}
	return os.Stderr
}

// applyStrategyOptions sets strategy_options on settings from CLI flags.
func (opts *EnableOptions) applyStrategyOptions(settings *EntireSettings) {
	if opts.SkipPushSessions {
		if settings.StrategyOptions == nil {
			settings.StrategyOptions = make(map[string]interface{})
		}
		settings.StrategyOptions["push_sessions"] = false
	}
	if opts.CheckpointRemote != "" {
		provider, repo, err := parseCheckpointRemoteFlag(opts.CheckpointRemote)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: invalid --checkpoint-remote format: %v\n", err)
		} else {
			if settings.StrategyOptions == nil {
				settings.StrategyOptions = make(map[string]interface{})
			}
			settings.StrategyOptions["checkpoint_remote"] = map[string]any{
				"provider": provider,
				"repo":     repo,
			}
		}
	}
}

func hasStrategyFlags(cmd *cobra.Command) bool {
	return cmd.Flags().Changed(flagCheckpointRemote) || cmd.Flags().Changed(flagSkipPushSessions)
}

func hasCheckpointBackendFlag(cmd *cobra.Command) bool {
	return cmd.Flags().Changed(flagCheckpointBackend)
}

func hasSummaryProviderFlags(cmd *cobra.Command) bool {
	return cmd.Flags().Changed(flagSummarizeAgent) || cmd.Flags().Changed(flagSummarizeModel)
}

func hasSummaryTimeoutFlag(cmd *cobra.Command) bool {
	return cmd.Flags().Changed(flagSummarizeTimeout)
}

func hasSessionIntentFlag(cmd *cobra.Command) bool {
	return cmd.Flags().Changed(flagSessionIntent)
}

func hasOverlapCheckFlag(cmd *cobra.Command) bool {
	return cmd.Flags().Changed(flagOverlapCheck)
}

// hasGlobalSettingsFlags reports whether any flag affects telemetry or
// the entire-managed git hook (force / absolute path).
func hasGlobalSettingsFlags(cmd *cobra.Command) bool {
	return cmd.Flags().Changed(flagTelemetry) ||
		cmd.Flags().Changed(flagAbsoluteGitHookPath) ||
		cmd.Flags().Changed(flagForce)
}

// hasConfigureSettingsFlags reports whether configure was invoked with any
// flag that mutates settings or hooks. Bare invocation prints help instead.
func hasConfigureSettingsFlags(cmd *cobra.Command) bool {
	return hasStrategyFlags(cmd) || hasCheckpointBackendFlag(cmd) || cmd.Flags().Changed(flagCheckpointPushPolicy) || hasSummaryProviderFlags(cmd) || hasSummaryTimeoutFlag(cmd) || hasSessionIntentFlag(cmd) || hasOverlapCheckFlag(cmd) || hasGlobalSettingsFlags(cmd)
}

// enableUsesSetupFlow reports whether `entire enable` should delegate to the
// setup/configure flow instead of the lightweight re-enable path.
// Bare `enable` and `enable --local/--project` remain state-toggle operations;
// any other setup-mutating flag should share configure's behavior.
func enableUsesSetupFlow(cmd *cobra.Command, agentName string) bool {
	if agentName != "" || hasStrategyFlags(cmd) || hasCheckpointBackendFlag(cmd) || cmd.Flags().Changed(flagSearchSkill) || cmd.Flags().Changed(flagAgentHelpSkill) {
		return true
	}
	return hasGlobalSettingsFlags(cmd) || cmd.Flags().Changed("yes")
}

func enableNeedsAgentManagement(cmd *cobra.Command) bool {
	return hasGlobalSettingsFlags(cmd) || cmd.Flags().Changed("yes") || cmd.Flags().Changed(flagSearchSkill) || cmd.Flags().Changed(flagAgentHelpSkill)
}

// updateStrategyOptions applies strategy flags to settings without re-running agent setup.
// Loads and writes only the target file to avoid leaking settings between layers.
func updateStrategyOptions(ctx context.Context, w io.Writer, opts EnableOptions) error {
	// Validate before doing any I/O so we don't report "Settings updated" on bad input.
	if opts.CheckpointRemote != "" {
		if _, _, err := parseCheckpointRemoteFlag(opts.CheckpointRemote); err != nil {
			return fmt.Errorf("invalid --checkpoint-remote: %w", err)
		}
	}

	targetFile, configDisplay := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	if opts.CheckpointRemote != "" && targetFile == settings.EntireSettingsLocalFile {
		if rejection := settings.CheckpointRemoteLocalClaimRejection(ctx); rejection != "" {
			return fmt.Errorf("cannot confirm checkpoint destination: %s", rejection)
		}
	}

	targetFileAbs, err := paths.AbsPath(ctx, targetFile)
	if err != nil {
		targetFileAbs = targetFile
	}

	s, err := settings.LoadFromFile(targetFileAbs)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	opts.applyStrategyOptions(s)

	if err := settings.SaveOptionsToFile(ctx, s, targetFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}

	fmt.Fprintf(w, "✓ Settings updated (%s)\n", configDisplay)
	return nil
}

func updateSummaryGenerationSettings(ctx context.Context, w io.Writer, provider, model string, opts EnableOptions) error {
	if provider == "" && model == "" {
		return errors.New("at least one of --summarize-provider or --summarize-model must be set")
	}

	if provider != "" {
		// Make the NAMED external agent resolvable for --summarize-provider.
		// Named, not the whole sweep: the user identified one provider, and a
		// full scan would execute every entire-agent-* binary on $PATH in a
		// repo that may never have opted into external agents. The named
		// lookup returns immediately when the provider is a built-in.
		discoverNamedExternalAgent(ctx, types.AgentName(provider))
	}

	targetFile, configDisplay := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	targetFileAbs, err := paths.AbsPath(ctx, targetFile)
	if err != nil {
		targetFileAbs = targetFile
	}

	s, err := settings.LoadFromFile(targetFileAbs)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}
	if s.SummaryGeneration == nil {
		s.SummaryGeneration = &settings.SummaryGenerationSettings{}
	}

	grantExternalAgents := false
	if provider != "" {
		if err := validateSummaryProvider(provider); err != nil {
			return err
		}
		if ag, getErr := getSummaryAgent(types.AgentName(provider)); getErr == nil && external.IsExternal(ag) {
			grantExternalAgents = !settings.IsExternalAgentsEnabled(ctx)
		}
	}
	if model != "" && provider == "" && s.SummaryGeneration.Provider == "" {
		// The target file alone has no provider, but the merged runtime
		// settings might (e.g. provider in project, model override in local).
		// Check the full merged view before rejecting.
		merged, mergeErr := settings.Load(ctx)
		if mergeErr != nil || merged.SummaryGeneration == nil || merged.SummaryGeneration.Provider == "" {
			return errors.New("--summarize-model requires an existing summary provider or --summarize-provider")
		}
	}

	s.SummaryGeneration.SetProvider(provider, model)

	if err := settings.SaveOptionsToFile(ctx, s, targetFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}

	// After the save above, never before, and never onto s. The grant is a raw
	// read-modify-write of the local file, because the loader honors it only
	// from there (see enableExternalAgentsLocally) and s may be headed for the
	// project file. When the target IS the local file, the two writes touch the
	// same file: granting first meant the struct save rewrote it from an s
	// whose ExternalAgents is still false, and the field is omitempty, so the
	// key was dropped rather than written back. The user was told external
	// agents were on while the next load did not honor them. The other three
	// grant sites in this file order it this way for the same reason.
	if grantExternalAgents {
		grant, err := enableExternalAgentsLocally(ctx)
		if err != nil {
			return err
		}
		reportExternalAgentsGrant(w, grant)
	}

	fmt.Fprintf(w, "✓ Settings updated (%s)\n", configDisplay)
	return nil
}

// updateSummaryTimeoutSetting persists the --summarize-timeout-seconds flag
// to settings. Pass 0 to clear (treated as "unset" by the generate path);
// negative values are rejected.
func updateSummaryTimeoutSetting(ctx context.Context, w io.Writer, timeoutSeconds int, opts EnableOptions) error {
	if timeoutSeconds < 0 {
		return errors.New("--summarize-timeout-seconds must be non-negative")
	}

	targetFile, configDisplay := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	targetFileAbs, err := paths.AbsPath(ctx, targetFile)
	if err != nil {
		targetFileAbs = targetFile
	}

	s, err := settings.LoadFromFile(targetFileAbs)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	s.SummaryTimeoutSeconds = timeoutSeconds

	if err := settings.SaveOptionsToFile(ctx, s, targetFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}

	fmt.Fprintf(w, "✓ Settings updated (%s)\n", configDisplay)
	return nil
}

// updateSessionIntentSetting records this person's session intent choice.
// Without a scope flag it goes to this repository's `repos` entry in the user
// settings file, which covers every clone and worktree of it; --global writes
// the user settings file's preferences, for every repository. Both store an
// explicit false to turn intent on, so a repository can be on over a
// machine-wide opt-out. --local and --project write that settings file.
func updateSessionIntentSetting(ctx context.Context, w io.Writer, enabled bool, opts EnableOptions, global bool) error {
	switch {
	case global:
		path, _, err := settings.SetUserPreference(ctx, settings.UserPreferenceDisableSessionIntent, !enabled, true)
		if err != nil {
			return fmt.Errorf("failed to save session intent: %w", err)
		}
		fmt.Fprintf(w, "✓ Session intent %s for you in every repository (%s)\n", onOff(enabled), path)
	case opts.UseLocalSettings || opts.UseProjectSettings:
		if err := updateSessionIntentFile(ctx, w, enabled, opts); err != nil {
			return err
		}
	default:
		root, err := paths.WorktreeRoot(ctx)
		if err != nil {
			return fmt.Errorf("failed to resolve repository: %w", err)
		}
		keys, err := settings.SetRepoSessionIntentDisabled(ctx, root, !enabled)
		if err != nil {
			return fmt.Errorf("failed to save session intent: %w", err)
		}
		fmt.Fprintf(w, "✓ Session intent %s for you %s (%s)\n", onOff(enabled), repoScopeDisplay(keys), usersettings.Path())
	}
	s, err := settings.Load(ctx)
	if err != nil {
		return nil //nolint:nilerr // the write succeeded; the effective state is only reported
	}
	switch on := s.IsSessionIntentEnabled(); {
	case enabled && !on:
		fmt.Fprintf(w, "Session intent stays off here (turned off by %s).\n", s.SessionIntentOffBy())
	case !enabled && on:
		fmt.Fprintf(w, "Session intent stays on here (turned on by %s).\n", s.SessionIntentOnBy())
	}
	return nil
}

// repoScopeDisplay says which repositories a `repos` write covers: every
// clone when an origin key was written, else the worktrees of one clone.
func repoScopeDisplay(keys []string) string {
	var origins []string
	for _, key := range keys {
		if !settings.IsPathKey(key) {
			origins = append(origins, key)
		}
	}
	if len(origins) > 0 {
		return "in every clone and worktree of " + settings.DisplayKeys(origins)
	}
	return "in every worktree of " + settings.DisplayKeys(keys)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// updateSessionIntentFile writes disable_session_intent: true to the file
// --local or --project selects to turn session intent off. To turn it on,
// --local stores false, so this worktree wins over an opt-out in the user
// settings file, and --project removes the key.
func updateSessionIntentFile(ctx context.Context, w io.Writer, enabled bool, opts EnableOptions) error {
	key := settings.UserPreferenceDisableSessionIntent
	return writeSettingsFileKey(ctx, w, opts, "session intent", func(targetFile string, raw map[string]json.RawMessage) {
		switch {
		case !enabled:
			raw[key] = json.RawMessage("true")
		case targetFile == settings.EntireSettingsLocalFile:
			// An explicit false is the most specific personal choice, so it wins
			// over an opt-out in the user settings file. A project true still wins.
			raw[key] = json.RawMessage("false")
		}
	}, key)
}

// writeSettingsFileKey rewrites key in the file --local or --project selects,
// after removing every spelling of it (the settings decoder reads the key in
// any case), and set stores the new value, if any. It touches only that key: a
// typed save would also write "enabled", which turns Entire on in a disabled
// repository and claims a globally enabled one for this person.
func writeSettingsFileKey(ctx context.Context, w io.Writer, opts EnableOptions, setting string, set func(targetFile string, raw map[string]json.RawMessage), key string) error {
	targetFile, configDisplay := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	load, save := settings.LoadProjectRaw, settings.SaveProjectRaw
	if targetFile == settings.EntireSettingsLocalFile {
		// A rejected local layer is ignored on load, so the write would change
		// nothing. Unreadable settings already mean off; let the write go ahead.
		if s, err := settings.Load(ctx); err == nil {
			if reason := s.LocalLayerRejection(); reason != "" {
				return fmt.Errorf("cannot save %s: %s is ignored: %s", setting, settings.EntireSettingsLocalFile, reason)
			}
		}
		load, save = settings.LoadLocalRaw, settings.SaveLocalRaw
	}
	path, raw, _, err := load(ctx)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}
	if raw == nil {
		// A file holding only JSON null decodes to a nil map.
		raw = map[string]json.RawMessage{}
	}
	settings.DeleteKeyInAnyCase(raw, key)
	set(targetFile, raw)
	if err := save(ctx, path, raw); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}
	fmt.Fprintf(w, "✓ Settings updated (%s)\n", configDisplay)
	return nil
}

// updateOverlapCheckSetting records this person's overlap check choice, in
// the same scopes as updateSessionIntentSetting. --local and --project only
// ever store false: turning the check on there removes the key, which lifts
// that file's off without granting anything.
func updateOverlapCheckSetting(ctx context.Context, w io.Writer, on bool, opts EnableOptions, global bool) error {
	switch {
	case global:
		path, _, err := settings.SetUserPreference(ctx, settings.UserPreferenceOverlapCheck, on, true)
		if err != nil {
			return fmt.Errorf("failed to save overlap check: %w", err)
		}
		fmt.Fprintf(w, "✓ Overlap check %s for you in every repository (%s)\n", onOff(on), path)
	case opts.UseLocalSettings || opts.UseProjectSettings:
		key := settings.UserPreferenceOverlapCheck
		if err := writeSettingsFileKey(ctx, w, opts, "overlap check", func(_ string, raw map[string]json.RawMessage) {
			if !on {
				raw[key] = json.RawMessage("false")
			}
		}, key); err != nil {
			return err
		}
	default:
		root, err := paths.WorktreeRoot(ctx)
		if err != nil {
			return fmt.Errorf("failed to resolve repository: %w", err)
		}
		if on {
			if err := requireOverlapCheckRepo(ctx); err != nil {
				return err
			}
		}
		keys, err := settings.SetRepoOverlapCheck(ctx, root, on)
		if err != nil {
			return fmt.Errorf("failed to save overlap check: %w", err)
		}
		fmt.Fprintf(w, "✓ Overlap check %s for you %s (%s)\n", onOff(on), repoScopeDisplay(keys), usersettings.Path())
	}
	s, err := settings.Load(ctx)
	if err != nil {
		return nil //nolint:nilerr // the write succeeded; the effective state is only reported
	}
	reportOverlapCheck(w, s, on)
	return nil
}

// requireOverlapCheckRepo refuses to turn the check on for a repository whose
// session intents Entire cannot list: an origin on a forge Entire does not
// host would show the check as on in the banner and status while every fetch
// fails.
func requireOverlapCheckRepo(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sessionIntentSendTimeout)
	defer cancel()
	_, err := sessionIntentRepo(ctx)
	switch {
	case errors.Is(err, errSessionIntentNoRepo):
		return fmt.Errorf("--overlap-check needs an origin on GitHub or Entire (%w); use --global to turn it on in every repository", err)
	case err != nil:
		return fmt.Errorf("cannot tell which repository this is: %w", err)
	}
	return nil
}

// reportOverlapCheck says why the check is not in the state the person just
// chose, when another layer or session intent decides it here.
func reportOverlapCheck(w io.Writer, s *settings.EntireSettings, on bool) {
	switch {
	case on && !s.OverlapCheckChosen():
		if by := s.OverlapCheckBy(); by != "" {
			fmt.Fprintf(w, "Overlap check stays off here (turned off by %s).\n", by)
		} else {
			fmt.Fprintln(w, "Overlap check stays off here.")
		}
	case on && !s.IsSessionIntentEnabled():
		fmt.Fprintf(w, "Overlap check needs session intent, which is off here (turned off by %s).\n", s.SessionIntentOffBy())
	case !on && s.IsOverlapCheckEnabled():
		fmt.Fprintf(w, "Overlap check stays on here (turned on by %s).\n", s.OverlapCheckBy())
	}
}

// checkPersonalSettingsScope refuses, before any flag has changed anything:
// --global outside --session-intent and --overlap-check, and either of them
// with both --local and --project.
func checkPersonalSettingsScope(cmd *cobra.Command, values configureValues, opts EnableOptions) error {
	if hasSessionIntentFlag(cmd) || hasOverlapCheckFlag(cmd) {
		if err := validateSetupFlags(opts.UseLocalSettings, opts.UseProjectSettings); err != nil {
			return err
		}
	}
	if !values.global {
		return nil
	}
	if opts.UseLocalSettings || opts.UseProjectSettings {
		return errors.New("--global cannot be combined with --local or --project")
	}
	if !hasSessionIntentFlag(cmd) && !hasOverlapCheckFlag(cmd) {
		return errors.New("--global applies only to --session-intent and --overlap-check; run other settings without it")
	}
	return rejectFlagsWithGlobal(cmd, flagSessionIntent, flagOverlapCheck)
}

// updateGlobalSettings persists telemetry / hook-mode flags and reinstalls the
// Entire git hook when --force or --absolute-git-hook-path is set.
func updateGlobalSettings(ctx context.Context, cmd *cobra.Command, w io.Writer, opts EnableOptions) error {
	targetFile, configDisplay := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	targetFileAbs, err := paths.AbsPath(ctx, targetFile)
	if err != nil {
		targetFileAbs = targetFile
	}
	s, err := settings.LoadFromFile(targetFileAbs)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	if cmd.Flags().Changed(flagTelemetry) {
		v := opts.Telemetry
		s.Telemetry = &v
	}
	if cmd.Flags().Changed(flagAbsoluteGitHookPath) {
		s.AbsoluteGitHookPath = opts.AbsoluteGitHookPath
	}

	if err := settings.SaveOptionsToFile(ctx, s, targetFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}

	if cmd.Flags().Changed(flagForce) || cmd.Flags().Changed(flagAbsoluteGitHookPath) {
		if _, err := strategy.InstallGitHook(ctx, true, s.AbsoluteGitHookPath); err != nil {
			return fmt.Errorf("failed to reinstall git hook: %w", err)
		}
		strategy.CheckAndWarnHookManagers(ctx, w, s.AbsoluteGitHookPath)
		fmt.Fprintln(w, "  ✓ Reinstalled git hook")
	}

	fmt.Fprintf(w, "✓ Settings updated (%s)\n", configDisplay)
	return nil
}

// settingsTargetFile determines which settings file to write to based on flags
// and which files exist. Unlike determineSettingsTarget, this correctly handles
// local-only repos by checking for settings.local.json when settings.json is absent.
func settingsTargetFile(ctx context.Context, useLocal, useProject bool) (string, string) {
	if useLocal {
		return settings.EntireSettingsLocalFile, configDisplayLocal
	}
	if useProject {
		return settings.EntireSettingsFile, configDisplayProject
	}

	// No explicit flag — write to whichever file exists.
	// Check project file first, then local.
	if settings.IsSetUp(ctx) {
		return settings.EntireSettingsFile, configDisplayProject
	}
	if settings.IsSetUpLocal(ctx) {
		return settings.EntireSettingsLocalFile, configDisplayLocal
	}

	// Neither exists — default to project
	return settings.EntireSettingsFile, configDisplayProject
}

// loadEnableTarget loads the settings file an enable writes, and only that
// file, so the struct saved back holds nothing from the other layers (see
// setEnabledFlag). A missing file loads as defaults, so a first-time enable
// still works. A file that does not parse is refused rather than replaced,
// since a save over it would drop every key it holds, including any written
// by a newer CLI.
func loadEnableTarget(ctx context.Context, targetFile, configDisplay string) (*EntireSettings, error) {
	targetFileAbs, err := paths.AbsPath(ctx, targetFile)
	if err != nil {
		targetFileAbs = targetFile
	}
	s, err := settings.LoadFromFile(targetFileAbs)
	if err != nil {
		return nil, fmt.Errorf("refusing to enable: %s could not be parsed (invalid JSON, or written by a newer entire version); fix or remove it, or upgrade the CLI, then retry: %w", configDisplay, err)
	}
	return s, nil
}

func saveSettingsToTarget(ctx context.Context, s *EntireSettings, targetFile string) error {
	switch targetFile {
	case settings.EntireSettingsLocalFile:
		return SaveEntireSettingsLocal(ctx, s)
	case settings.EntireSettingsFile:
		return SaveEntireSettings(ctx, s)
	default:
		return fmt.Errorf("unknown settings target %q", targetFile)
	}
}

// saveTelemetryToTarget sets the target file's "telemetry" key and keeps every
// other key the file holds. A nil telemetry means the answer lives in another
// layer, so this file is left as it is.
func saveTelemetryToTarget(ctx context.Context, telemetry *bool, targetFile string) error {
	if telemetry == nil {
		return nil
	}
	switch targetFile {
	case settings.EntireSettingsLocalFile:
		return setRawBool(ctx, settings.LoadLocalRaw, settings.SaveLocalRaw, "telemetry", *telemetry)
	case settings.EntireSettingsFile:
		return setRawBool(ctx, settings.LoadProjectRaw, settings.SaveProjectRaw, "telemetry", *telemetry)
	default:
		return fmt.Errorf("unknown settings target %q", targetFile)
	}
}

// parseCheckpointRemoteFlag parses a "provider:owner/repo" string into its components.
// Supported providers: "github", "gitlab". The provider is normalized the same way
// the resolver (remote.providerHost) reads it, so the flag cannot reject a spelling
// the settings file would accept.
func parseCheckpointRemoteFlag(value string) (provider, repo string, err error) {
	parts := strings.SplitN(value, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("expected format provider:owner/repo (e.g., github:org/checkpoints-repo), got %q", value)
	}

	provider = strings.ToLower(strings.TrimSpace(parts[0]))
	repo = parts[1]

	switch provider {
	case checkpointProviderGitHub, checkpointProviderGitLab:
		// valid
	default:
		return "", "", fmt.Errorf("unsupported provider %q (supported: %s, %s)", provider, checkpointProviderGitHub, checkpointProviderGitLab)
	}

	if !settings.ValidCheckpointRepo(repo) {
		return "", "", fmt.Errorf("repo must be in owner/name format (segments of letters, digits, '.', '_' or '-', none empty, '.' or '..'), got %q", repo)
	}

	return provider, repo, nil
}

// selectAgentsForSetup is the agent-selection half of first-time setup, split
// out so the bare-enable path can run the identity preflight between selection
// and runEnableInteractive — which is the whole point of the split, since the
// preflight has to sit after the user has chosen agents but before anything
// writes hooks or settings. Kept as one implementation because the alternative
// is two copies that drift, and it is small enough to sit under dupl's
// threshold where lint would not notice.
func selectAgentsForSetup(ctx context.Context, w io.Writer, opts EnableOptions) ([]agent.Agent, error) {
	// Discover external agent plugins so they appear in agent selection.
	// Use DiscoverAndRegisterAlways to bypass the external_agents setting —
	// during setup the setting doesn't exist yet.
	external.DiscoverAndRegisterAlways(ctx)

	var selectFn func(available []string) ([]string, error)
	if opts.Yes {
		selectFn = selectAllAgents
	}

	agents, err := detectOrSelectAgent(ctx, w, selectFn)
	if err != nil {
		return nil, fmt.Errorf("agent selection failed: %w", err)
	}
	return agents, nil
}

// runSetupFlow runs the first-time setup flow (agent selection + identity +
// hooks + settings). Shared by the root command (no args), `entire configure`,
// and `entire agent`.
//
// The identity preflight belongs here, not only in `entire enable`: these
// callers reach the same end state — hooks installed, settings written, commits
// flowing — for the same "existing repo, not set up yet" case, so a repo
// onboarded by bare `entire` would otherwise keep attributing commits to an
// unknown author, which is the bug the preflight exists to fix.
func runSetupFlow(ctx context.Context, w io.Writer, opts EnableOptions) error {
	return runSetupFlowWithPreflight(ctx, w, opts, defaultIdentityPreflight(ctx, w))
}

// runSetupFlowWithPreflight is runSetupFlow with the identity step injected, so
// tests can drive the ordering without reaching the network. The ordering is
// the point: select agents, resolve identity, then write. The preflight sits
// between the two because it may fail or start a login, and neither should
// happen after hooks and settings are already on disk.
//
// `entire enable` deliberately does not route through here. It has to install
// its logger between the preflight and the writes — late enough that a rejected
// enable leaves no .entire/logs behind, and its context has to be re-read after
// that — so it spells the same three steps out itself, sharing
// selectAgentsForSetup rather than this wrapper.
func runSetupFlowWithPreflight(ctx context.Context, w io.Writer, opts EnableOptions, preflight func() error) error {
	agents, err := selectAgentsForSetup(ctx, w, opts)
	if err != nil {
		return err
	}
	if preflight != nil {
		if err := preflight(); err != nil {
			return err
		}
	}

	return runEnableInteractive(ctx, w, agents, opts)
}

// defaultIdentityPreflight builds the identity step for callers that have no
// command flags to thread through. It resolves the worktree root itself and is
// a no-op when that fails: these entry points only run inside a git repo, so a
// failure here means something is wrong that setup will report in its own
// terms rather than as an identity error.
func defaultIdentityPreflight(ctx context.Context, w io.Writer) func() error {
	return func() error {
		repoRoot, rootErr := paths.WorktreeRoot(ctx)
		if rootErr != nil {
			// Callers reach here only from inside a git repo (root.go checks
			// first), so this is unreachable in practice. If it ever is not,
			// setup's own prerequisite handling gives the accurate message —
			// failing here instead would report a missing identity for what is
			// really a missing repo.
			return nil //nolint:nilerr // deliberate skip; see above
		}
		return ensureGitIdentity(ctx, w, execRunner{}, repoRoot,
			newEntireGitIdentityResolver(w, os.Stderr, false))
	}
}

// selectAllAgents is a selectFn that selects all available agents.
// Used by --yes to skip the interactive agent selection prompt.
func selectAllAgents(available []string) ([]string, error) {
	if len(available) == 0 {
		return nil, errors.New("no agents available")
	}
	return available, nil
}

// hookAgentOptions builds selector options for every registered agent that
// supports hooks and isn't test-only (e.g. the Vogon canary), preselecting
// the names in selected.
func hookAgentOptions(selected map[types.AgentName]struct{}) []huh.Option[string] {
	agentNames := agent.List()
	options := make([]huh.Option[string], 0, len(agentNames))
	for _, name := range agentNames {
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		if _, ok := agent.AsHookSupport(ag); !ok {
			continue
		}
		if to, ok := ag.(agent.TestOnly); ok && to.IsTestOnly() {
			continue
		}
		opt := huh.NewOption(string(ag.Type()), string(name))
		if _, ok := selected[name]; ok {
			opt = opt.Selected(true)
		}
		options = append(options, opt)
	}
	return options
}

// runManageAgents shows which agents are currently enabled and lets the user
// add or remove agents. Deselecting an installed agent removes its hooks.
func runManageAgents(ctx context.Context, w io.Writer, opts EnableOptions, selectFn func(available []string) ([]string, error)) error {
	return runManageAgentsWithPreflight(ctx, w, opts, selectFn, nil)
}

func runManageAgentsWithPreflight(
	ctx context.Context,
	w io.Writer,
	opts EnableOptions,
	selectFn func(available []string) ([]string, error),
	preflight func() error,
) error {
	runPreflight := func() error {
		if preflight == nil {
			return nil
		}
		fn := preflight
		preflight = nil
		return fn()
	}
	installedNames := GetAgentsWithHooksInstalled(ctx)

	// Show currently installed agents
	if len(installedNames) > 0 {
		fmt.Fprintf(w, "Enabled agents: %s\n\n", strings.Join(agentDisplayNames(installedNames), ", "))
	}

	// Build pre-selection set from installed agents
	installedSet := make(map[types.AgentName]struct{}, len(installedNames))
	for _, name := range installedNames {
		installedSet[name] = struct{}{}
	}

	// When no selectFn is provided, check if we can prompt interactively.
	// A selectFn (e.g. from --yes) bypasses the interactive prompt entirely.
	if selectFn == nil && !interactive.CanPromptInteractively() {
		// Without a picker, the skill flags and --force act on the agents
		// already installed here: there is nothing to choose. --force then
		// rebuilds those agents' Entire hooks, as confirming the picker's
		// preselection would, so timeouts and fields the user set on them
		// are dropped.
		skillRequested := opts.SearchSkill || opts.AgentHelpSkill
		if (skillRequested || opts.ForceHooks) && len(installedNames) > 0 {
			// Named lookups over the agents already installed here, not a
			// full sweep: this branch is non-interactive, so there is no
			// picker to populate and no reason to execute binaries for
			// agents this repo never enabled. Each call is a no-op for a
			// built-in, and errors are dropped — applyAgentChanges reports
			// an agent it cannot resolve.
			selectedAgentNames := make([]string, 0, len(installedNames))
			for _, name := range installedNames {
				discoverNamedExternalAgent(ctx, name)
				selectedAgentNames = append(selectedAgentNames, string(name))
			}
			if err := runPreflight(); err != nil {
				return err
			}
			return applyAgentChanges(ctx, w, selectedAgentNames, installedNames, opts)
		}
		if opts.SearchSkill {
			printSkillNonInteractiveNoAgentsGuidance(w, "search skill", flagSearchSkill)
		}
		if opts.AgentHelpSkill {
			printSkillNonInteractiveNoAgentsGuidance(w, "agent-help skill", flagAgentHelpSkill)
		}
		if skillRequested {
			return NewSilentError(errors.New("skill install requires an agent in non-interactive mode"))
		}
		fmt.Fprintln(w, "Cannot show agent selection in non-interactive mode.")
		fmt.Fprintln(w, "Use: entire agent add <name>")
		return nil
	}

	// Discover external agent plugins so they appear in agent selection.
	// Use DiscoverAndRegisterAlways to bypass the external_agents setting —
	// during setup the setting doesn't exist yet.
	external.DiscoverAndRegisterAlways(ctx)

	options := hookAgentOptions(installedSet)
	if len(options) == 0 {
		return errors.New("no agents with hook support available")
	}

	// Collect available agent names for the selector
	availableNames := make([]string, 0, len(options))
	for _, opt := range options {
		availableNames = append(availableNames, opt.Value)
	}

	var selectedAgentNames []string
	if selectFn != nil {
		var err error
		selectedAgentNames, err = selectFn(availableNames)
		if err != nil {
			return fmt.Errorf("agent selection cancelled: %w", err)
		}
	} else {
		form := NewAccessibleForm(
			huh.NewGroup(
				huh.NewMultiSelect[string]().
					Title("Manage agents").
					Description("Use space to select/deselect, enter to confirm.").
					Options(options...).
					Height(uiform.SingleLineMultiSelectHeight(len(options))).
					Value(&selectedAgentNames),
			),
		)
		if err := form.Run(); err != nil {
			return fmt.Errorf("agent selection cancelled: %w", err)
		}
	}
	if err := runPreflight(); err != nil {
		return err
	}

	// Nothing selected and nothing installed — no-op.
	if len(selectedAgentNames) == 0 && len(installedNames) == 0 {
		targetFile, _ := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
		changed, err := maybePromptVercelDeploymentDisable(ctx, w, targetFile, nil)
		if err != nil {
			return err
		}
		if !changed {
			fmt.Fprintln(w, "No changes made.")
		}
		return nil
	}

	err := applyAgentChanges(ctx, w, selectedAgentNames, installedNames, opts)
	if err == nil && len(selectedAgentNames) == 0 {
		fmt.Fprintln(w, "To add agents again, run: entire agent add <name>")
	}
	return err
}

// applyAgentChanges computes added/removed agent sets from the selection and
// installs or uninstalls hooks accordingly.
func applyAgentChanges(ctx context.Context, w io.Writer, selectedAgentNames []string, installedNames []types.AgentName, opts EnableOptions) error {
	installedSet := make(map[types.AgentName]struct{}, len(installedNames))
	for _, name := range installedNames {
		installedSet[name] = struct{}{}
	}

	selectedSet := make(map[string]struct{}, len(selectedAgentNames))
	for _, name := range selectedAgentNames {
		selectedSet[name] = struct{}{}
	}

	// Collect errors so partial successes are visible to the user.
	var errs []error

	var addedAgents []agent.Agent
	var reinstalledAgents []agent.Agent
	for _, name := range selectedAgentNames {
		ag, err := agent.Get(types.AgentName(name))
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to get agent %s: %w", name, err))
			continue
		}
		if _, wasInstalled := installedSet[types.AgentName(name)]; wasInstalled {
			if opts.ForceHooks {
				reinstalledAgents = append(reinstalledAgents, ag)
			}
			continue
		}
		addedAgents = append(addedAgents, ag)
	}

	var removedAgents []agent.Agent
	for _, name := range installedNames {
		if _, stillSelected := selectedSet[string(name)]; stillSelected {
			continue
		}
		ag, err := agent.Get(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to load deselected agent %s: %w", name, err))
			continue
		}
		removedAgents = append(removedAgents, ag)
	}

	if len(addedAgents) == 0 && len(reinstalledAgents) == 0 && len(removedAgents) == 0 && len(errs) == 0 && !opts.SearchSkill && !opts.AgentHelpSkill {
		targetFile, _ := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
		changed, err := maybePromptVercelDeploymentDisable(ctx, w, targetFile, nil)
		if err != nil {
			return err
		}
		if !changed {
			fmt.Fprintln(w, "No changes made.")
		}
		return nil
	}
	successfullyAddedAgents, setupErrs := setupAgentHookSet(ctx, w, addedAgents, opts.ForceHooks)
	errs = append(errs, setupErrs...)
	successfullyReinstalledAgents, setupErrs := setupAgentHookSet(ctx, w, reinstalledAgents, opts.ForceHooks)
	errs = append(errs, setupErrs...)

	var uninstalledAgents []agent.Agent
	for _, ag := range removedAgents {
		hookAgent, ok := agent.AsHookSupport(ag)
		if !ok {
			logging.Warn(ctx, "installed agent does not support hooks, skipping removal",
				"agent", string(ag.Name()))
			continue
		}
		if err := hookAgent.UninstallHooks(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to remove %s hooks: %w", ag.Type(), err))
		} else {
			uninstalledAgents = append(uninstalledAgents, ag)
		}
	}

	if err := setupOptionalSearchSkillForNames(ctx, w, selectedAgentNames, opts); err != nil {
		errs = append(errs, err)
	}
	if err := setupOptionalAgentHelpSkillForNames(ctx, w, selectedAgentNames, opts); err != nil {
		errs = append(errs, err)
	}

	// Auto-enable external_agents setting if any new agent is external.
	// Always into the local file, whatever opts said about the rest of this
	// write: the loader honors the grant nowhere else. See
	// enableExternalAgentsLocally.
	for _, ag := range append(successfullyAddedAgents, successfullyReinstalledAgents...) {
		if external.IsExternal(ag) {
			if !settings.IsExternalAgentsEnabled(ctx) {
				grant, saveErr := enableExternalAgentsLocally(ctx)
				if saveErr != nil {
					errs = append(errs, saveErr)
				} else {
					warnIneffectiveExternalAgentsGrant(w, grant)
				}
			}
			break
		}
	}

	// Print summary of what succeeded
	if len(successfullyAddedAgents) > 0 {
		names := make([]string, 0, len(successfullyAddedAgents))
		for _, ag := range successfullyAddedAgents {
			names = append(names, string(ag.Type()))
		}
		fmt.Fprintf(w, "✓ Added agents: %s\n", strings.Join(names, ", "))
	}
	if len(successfullyReinstalledAgents) > 0 {
		names := make([]string, 0, len(successfullyReinstalledAgents))
		for _, ag := range successfullyReinstalledAgents {
			names = append(names, string(ag.Type()))
		}
		fmt.Fprintf(w, "✓ Reinstalled agents: %s\n", strings.Join(names, ", "))
	}
	if len(uninstalledAgents) > 0 {
		if len(successfullyAddedAgents) == 0 && len(successfullyReinstalledAgents) == 0 && len(addedAgents) == 0 && len(removedAgents) == len(installedNames) {
			fmt.Fprintln(w, "All agents have been removed.")
		} else {
			names := make([]string, 0, len(uninstalledAgents))
			for _, ag := range uninstalledAgents {
				names = append(names, string(ag.Type()))
			}
			fmt.Fprintf(w, "✓ Removed agents: %s\n", strings.Join(names, ", "))
		}
	}

	vercelSettingsTarget, _ := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	if _, err := maybePromptVercelDeploymentDisable(ctx, w, vercelSettingsTarget, nil); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// configureValues holds the configure flag values that are not EnableOptions.
type configureValues struct {
	summarizeProvider       string
	summarizeModel          string
	summarizeTimeoutSeconds int
	sessionIntent           bool
	overlapCheck            bool
	global                  bool
}

// updateConfigureFileSettings applies, in order, the configure flags that
// write the settings file --local or --project selects.
func updateConfigureFileSettings(ctx context.Context, cmd *cobra.Command, values configureValues, opts EnableOptions) error {
	w := cmd.OutOrStdout()
	if hasStrategyFlags(cmd) {
		if err := updateStrategyOptions(ctx, w, opts); err != nil {
			return err
		}
	}
	if hasCheckpointBackendFlag(cmd) {
		if err := updateCheckpointBackend(ctx, w, opts); err != nil {
			return err
		}
	}
	if hasSummaryProviderFlags(cmd) {
		if err := updateSummaryGenerationSettings(ctx, w, values.summarizeProvider, values.summarizeModel, opts); err != nil {
			return err
		}
	}
	if hasSummaryTimeoutFlag(cmd) {
		if err := updateSummaryTimeoutSetting(ctx, w, values.summarizeTimeoutSeconds, opts); err != nil {
			return err
		}
	}
	return updatePersonalSettings(ctx, cmd, values, opts)
}

// updatePersonalSettings applies --session-intent and --overlap-check, the
// choices a person makes for themselves, in the scope values.global and opts
// select.
func updatePersonalSettings(ctx context.Context, cmd *cobra.Command, values configureValues, opts EnableOptions) error {
	w := cmd.OutOrStdout()
	if hasSessionIntentFlag(cmd) {
		if err := updateSessionIntentSetting(ctx, w, values.sessionIntent, opts, values.global); err != nil {
			return err
		}
	}
	if hasOverlapCheckFlag(cmd) {
		return updateOverlapCheckSetting(ctx, w, values.overlapCheck, opts, values.global)
	}
	return nil
}

func newSetupCmd() *cobra.Command {
	var opts EnableOptions
	var values configureValues
	var checkpointPushPolicy string

	cmd := &cobra.Command{
		Use:   "configure",
		Short: "Update Entire settings for this repository, or your session intent and overlap check defaults for every repository with --global",
		// A stray argument usually means a boolean value written after a
		// space, as in "--session-intent false", which sets the flag to true.
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("unexpected argument %q; give a flag's value with =, as in --session-intent=false", args[0])
			}
			return nil
		},
		Long: `Update non-agent Entire settings for this repository. With --global,
--session-intent and --overlap-check set your default for every repository,
which a repository's own choice still overrides, and run outside a repository too.

Manages telemetry, git-hook installation mode, strategy options, summary
provider configuration, session intent, and the overlap check. Agent installation is handled by 'entire agent'.

--overlap-check hands your agent the other sessions' intents in this repository
before it plans. It is off by default and needs session intent; only your own
user settings can turn it on. With --local or --project, --overlap-check=false
turns it off in that file and --overlap-check removes that off again.

Examples:
  entire configure                                # Show this help
  entire configure --telemetry=false              # Opt out of telemetry
  entire configure --absolute-git-hook-path       # Reinstall git hook with absolute path
  entire configure --force                        # Reinstall git hook
  entire configure --checkpoint-remote github:org/checkpoints   # or gitlab:org/checkpoints
  entire configure --checkpoint-backend refs      # Move a legacy repo to per-checkpoint git refs
  entire configure --checkpoint-push-policy manual   # Keep checkpoints local until 'entire checkpoint push'
  entire configure --summarize-provider claude-code
  entire configure --summarize-timeout-seconds 300   # 5m deadline for explain --generate
  entire configure --session-intent=false            # Stop sharing session intent in this repository
  entire configure --global --session-intent=false   # Stop sharing it in every repository
  entire configure --overlap-check                   # Check for overlapping work before planning in this repository
  entire configure --global --overlap-check          # Check for it in every repository`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()

			if err := checkPersonalSettingsScope(cmd, values, opts); err != nil {
				return err
			}
			// --global writes only the user settings file, and the scope check
			// left no other flag beside it, so no repository is needed.
			if values.global {
				return updatePersonalSettings(ctx, cmd, values, opts)
			}

			if _, err := paths.WorktreeRoot(ctx); err != nil {
				cmd.SilenceUsage = true
				fmt.Fprintln(cmd.ErrOrStderr(), "Not a git repository. Please run 'entire configure' from within a git repository.")
				return NewSilentError(errors.New("not a git repository"))
			}

			if !hasConfigureSettingsFlags(cmd) {
				if err := cmd.Help(); err != nil {
					return fmt.Errorf("failed to render help: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), "\nFor agent setup, use 'entire agent' (e.g. 'entire agent add claude-code').")
				return nil
			}

			if !settings.IsSetUpAny(ctx) {
				cmd.SilenceUsage = true
				fmt.Fprintln(cmd.ErrOrStderr(), "Entire is not configured in this repository yet. Run 'entire enable' first.")
				return NewSilentError(errors.New("entire not configured"))
			}

			// Checked first, so an invalid value is refused before any other
			// flag has changed anything, and saved last, so a failed step
			// cannot leave manual on a backend it does not support.
			pushPolicy, err := checkPushPolicyFlag(cmd, checkpointPushPolicy, opts)
			if err != nil {
				return err
			}
			if err := updateConfigureFileSettings(ctx, cmd, values, opts); err != nil {
				return err
			}
			if hasGlobalSettingsFlags(cmd) {
				if err := updateGlobalSettings(ctx, cmd, cmd.OutOrStdout(), opts); err != nil {
					return err
				}
			}
			if pushPolicy != "" {
				if err := saveCheckpointPushPolicy(ctx, cmd.OutOrStdout(), pushPolicy); err != nil {
					return err
				}
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&opts.UseLocalSettings, "local", false, "Write settings to .entire/settings.local.json instead of .entire/settings.json")
	cmd.Flags().BoolVar(&opts.UseProjectSettings, "project", false, "Write settings to .entire/settings.json even if it already exists")
	cmd.Flags().BoolVarP(&opts.ForceHooks, flagForce, "f", false, "Reinstall the Entire git hook")
	cmd.Flags().BoolVar(&opts.SkipPushSessions, flagSkipPushSessions, false, "Disable automatic pushing of session logs on git push")
	cmd.Flags().StringVar(&opts.CheckpointRemote, flagCheckpointRemote, "", checkpointRemoteFlagUsage)
	cmd.Flags().StringVar(&opts.CheckpointBackend, flagCheckpointBackend, "", checkpointBackendFlagUsage)
	cmd.Flags().StringVar(&checkpointPushPolicy, flagCheckpointPushPolicy, "", "When checkpoints upload for this clone: automatic (on git push) or manual (only with 'entire checkpoint push'). Applies to the whole clone; --local and --project don't change where it is saved")
	cmd.Flags().StringVar(&values.summarizeProvider, flagSummarizeAgent, "", "Set the provider used by explain --generate (e.g., claude-code, codex, antigravity, pi, opencode, cursor, copilot-cli)")
	cmd.Flags().StringVar(&values.summarizeModel, flagSummarizeModel, "", "Set the model hint used by explain --generate")
	cmd.Flags().IntVar(&values.summarizeTimeoutSeconds, flagSummarizeTimeout, 0, "Set the hard deadline (seconds) for explain --generate summary generation. 0 clears the setting, leaving summary generation unbounded.")
	cmd.Flags().BoolVar(&opts.Telemetry, flagTelemetry, true, "Enable anonymous usage analytics")
	cmd.Flags().BoolVar(&opts.AbsoluteGitHookPath, flagAbsoluteGitHookPath, false, "Embed full binary path in git hooks (for GUI git clients that don't source shell profiles)")
	cmd.Flags().BoolVar(&values.sessionIntent, flagSessionIntent, true, "Ask agent sessions to share a one-line session intent (on by default). --session-intent=false turns it off for you in every clone and worktree of this repository; add --global for every repository, --local for this worktree only, or --project for everyone")
	cmd.Flags().BoolVar(&values.overlapCheck, flagOverlapCheck, false, "Before planning, hand your agent the other sessions' intents in this repository so it can stop on overlapping work (off by default; needs session intent)")
	cmd.Flags().BoolVar(&values.global, flagGlobal, false, "With --session-intent or --overlap-check: apply to every repository, in your user settings")

	return cmd
}

func newEnableCmd() *cobra.Command {
	return newEnableCmdWithIdentityResolverFactory(newEntireGitIdentityResolver)
}

func newEnableCmdWithIdentityResolverFactory(identityFactory identityResolverFactory) *cobra.Command {
	var opts EnableOptions
	var ignoreUntracked bool
	var agentName string
	var bootstrapOpts BootstrapOptions
	var insecureHTTPAuth bool
	var enableGlobal bool

	cmd := &cobra.Command{
		Use:   "enable",
		Short: "Enable Entire in current repository",
		Long: `Enable Entire with session tracking for your AI agent workflows.

If Entire is not yet configured, this runs the full configuration flow.
If Entire is already configured but disabled, this re-enables it.

Existing git hooks are kept: each is moved to <hook>.pre-entire and runs after
Entire's hook.

If the current directory is not a git repository, Entire can initialize one
for you and create an initial commit. It never creates or pushes to a remote —
publish the repository yourself when you're ready.

With --global, Entire is enabled in every repository you work in instead: it
sets global_enable in your Entire user settings and adds Entire's hooks to the
user-level config of Claude Code, Codex, Pi and OpenCode. It asks you to agree
first (--yes agrees and prints what was agreed to) and does not set up the
current repository. --checkpoint-backend with --global sets your default
backend for repositories with no .entire settings file (those Entire is on in
only through global enable); without it, such a repository keeps the legacy
branch if it already has one and uses refs otherwise.`,
		Annotations: map[string]string{skipGlobalEnableHooksAnnotation: skipGlobalEnableHooksEnabled},
		RunE: runEnableGlobalOr(&enableGlobal, &opts.Yes, &opts.CheckpointBackend, func(cmd *cobra.Command, _ []string) (runErr error) {
			ctx := cmd.Context()
			// The destination report needs the choice pointer, not the answer,
			// so it can be registered here (first, therefore run last) while
			// the picker itself waits until every flag has been accepted.
			opts.checkpointRemoteChoice = &enableCheckpointRemoteChoice{}
			defer func() { opts.checkpointRemoteChoice.report(cmd.Context(), cmd.OutOrStdout(), runErr) }()
			// After a successful enable, whichever path it took: the developer
			// has now enabled this repository themselves, so claim it from
			// global enable. Then, best-effort, probe and cache whether trails
			// are enabled for the repo. A freshly bootstrapped repo has no
			// origin yet, so the probe does nothing until the user adds one.
			defer func() {
				if runErr != nil {
					return
				}
				claimRepoFromGlobalEnable(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), opts.namesSettingsFile())
				cacheTrailsEnablementAfterEnable(ctx, insecureHTTPAuth)
			}()

			// Validate --checkpoint-backend up front so a bad value fails before we
			// bootstrap a repo or install any hooks.
			if hasCheckpointBackendFlag(cmd) {
				if _, err := resolveCheckpointBackendType(opts.CheckpointBackend); err != nil {
					cmd.SilenceUsage = true
					return err
				}
			}

			if err := validateSetupFlags(opts.UseLocalSettings, opts.UseProjectSettings); err != nil {
				return err
			}

			// Ask where checkpoints should go only once every flag has been
			// accepted, so an invocation that was always going to be rejected
			// never opens a picker first.
			if err := prepareEnableCheckpointRemoteCommand(cmd, &opts); err != nil {
				return err
			}
			ctx = cmd.Context()

			// Check if we're in a git repository first. If not, offer to
			// bootstrap one (git init, local only). If the user declines,
			// fall back to the legacy prerequisite error.
			//
			// The bootstrap runs in two phases: phase 1 (git init + the
			// initial-commit decision) before agent setup and identity
			// recovery, phase 2 (the initial commit itself) after agent setup
			// so that commit captures the .entire/, .claude/, hooks, and
			// settings files that setup writes.
			var bootstrap *bootstrapState
			repoRoot, repoErr := paths.WorktreeRoot(ctx)
			repoExisted := repoErr == nil
			if repoErr != nil {
				bootstrapOpts.Yes = opts.Yes
				state, bootstrapErr := runBootstrapInit(ctx, cmd.OutOrStdout(), bootstrapOpts)
				if errors.Is(bootstrapErr, errBootstrapDeclined) {
					fmt.Fprintln(cmd.ErrOrStderr(), "Not a git repository. Please run 'entire enable' from within a git repository, or pass --init-repo to initialize one here.")
					return NewSilentError(errors.New("not a git repository"))
				}
				if errors.Is(bootstrapErr, errBootstrapInterrupted) {
					fmt.Fprintln(cmd.ErrOrStderr(), "Bootstrap cancelled. A local git repository has been initialized but setup didn't complete. Run `entire enable` again to continue.")
					return NewSilentError(errors.New("bootstrap interrupted"))
				}
				if bootstrapErr != nil {
					return bootstrapErr
				}
				bootstrap = state
				// Let the enable flow know that we'll be handling the final
				// "done" summary from the bootstrap finalize step.
				opts.SuppressDoneMessage = true
				// Re-check after bootstrap.
				var rootErr error
				repoRoot, rootErr = paths.WorktreeRoot(ctx)
				if rootErr != nil {
					return fmt.Errorf("bootstrap finished but no git repository detected: %w", rootErr)
				}
				// Visual separator between bootstrap init and agent setup.
				printBootstrapSection(cmd.OutOrStdout(), "Enabling Entire")
				// On the way out (if setup succeeded), create the initial
				// commit. If setup returned an error, skip the finalize —
				// the user can fix the issue and re-run; any partial state
				// is just untracked files.
				defer func() {
					if runErr != nil || bootstrap == nil {
						return
					}
					if err := runBootstrapFinalize(ctx, cmd.OutOrStdout(), bootstrap); err != nil {
						runErr = err
					}
				}()
			}

			// Discover the external agent --agent names, so it works on fresh
			// repos where the external_agents setting has not been persisted
			// yet. Only that one: without --agent this falls through to
			// runEnableOnConfiguredRepo or runSetupFlow, which each run the
			// full ungated scan for the agent picker they show. Scanning here
			// too would execute every entire-agent-* binary on $PATH for a
			// bare `entire enable`. The error is dropped so an unresolvable
			// name is reported by the agent.Get below, in the user's terms.
			if agentName != "" {
				discoverNamedExternalAgent(ctx, types.AgentName(agentName))
			}

			// Non-interactive mode if --agent flag is provided
			if cmd.Flags().Changed(agentFlagName) && agentName == "" {
				printMissingAgentError(cmd.ErrOrStderr())
				return NewSilentError(errors.New("missing agent name"))
			}

			// Resolve --agent before logging starts, so a bad agent name is
			// rejected without touching the repo (see below).
			var selectedAgent agent.Agent
			if agentName != "" {
				ag, err := agent.Get(types.AgentName(agentName))
				if err != nil {
					printWrongAgentError(cmd.ErrOrStderr(), agentName)
					return NewSilentError(errors.New("wrong agent name"))
				}
				selectedAgent = ag
			}

			needsIdentity := repoExisted || (bootstrap != nil && bootstrap.commit)
			return continueEnableAfterAgentValidation(ctx, cmd, opts, selectedAgent, repoRoot, needsIdentity,
				identityFactory(cmd.OutOrStdout(), cmd.ErrOrStderr(), insecureHTTPAuth))
		}),
	}

	cmd.Flags().StringSlice(flagRecordOrg, nil, "With --global, record only repositories in this org (host/org, e.g. github.com/entireio; repeatable)")
	cmd.Flags().Bool(flagRecordAll, false, "With --global, record every repository (clears --org)")
	cmd.Flags().String(flagClaudeCapture, "", claudeCaptureFlagUsage)
	cmd.Flags().BoolVar(&enableGlobal, flagGlobal, false, "Enable Entire in every repository you work in for Claude Code, Codex, Pi and OpenCode (sets global_enable in your Entire user settings and installs their user-level hooks)")
	cmd.Flags().BoolVar(&ignoreUntracked, "ignore-untracked", false, "Commit all new files without tracking pre-existing untracked files")
	cmd.Flags().StringVar(&opts.CheckpointPushRemote, flagCheckpointPushRemote, "", "Git remote for checkpoint uploads (saved to .entire/settings.local.json, even with --project)")
	cmd.Flags().MarkHidden("ignore-untracked") //nolint:errcheck,gosec // flag is defined above
	cmd.Flags().BoolVar(&opts.UseLocalSettings, "local", false, "Write settings to .entire/settings.local.json instead of .entire/settings.json")
	cmd.Flags().BoolVar(&opts.UseProjectSettings, "project", false, "Write settings to .entire/settings.json even if it already exists")
	cmd.Flags().StringVar(&agentName, agentFlagName, "", "Agent to set up hooks for (e.g., "+strings.Join(agent.StringList(), ", ")+"; external agents on $PATH are also available). Enables non-interactive mode.")
	cmd.Flags().BoolVarP(&opts.ForceHooks, flagForce, "f", false, "Force reinstall hooks (removes existing Entire hooks first)")
	cmd.Flags().BoolVar(&opts.SkipPushSessions, flagSkipPushSessions, false, "Disable automatic pushing of session logs on git push")
	cmd.Flags().StringVar(&opts.CheckpointRemote, flagCheckpointRemote, "", checkpointRemoteFlagUsage)
	cmd.Flags().StringVar(&opts.CheckpointBackend, flagCheckpointBackend, "", checkpointBackendFlagUsage)
	cmd.Flags().BoolVar(&opts.Telemetry, flagTelemetry, true, "Enable anonymous usage analytics")
	cmd.Flags().BoolVar(&opts.AbsoluteGitHookPath, flagAbsoluteGitHookPath, false, "Embed full binary path in git hooks (for GUI git clients that don't source shell profiles)")
	cmd.Flags().BoolVar(&opts.SearchSkill, flagSearchSkill, false, "Install the optional Entire search skill for selected agent(s)")
	cmd.Flags().BoolVar(&opts.AgentHelpSkill, flagAgentHelpSkill, false, "Install the stable Entire agent-help skill (points agents at `entire agent-help`) for selected agent(s)")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "Accept all defaults without prompting (in a non-repo directory: init git and commit; then enable all agents and accept telemetry). In an existing repository it lists the configuration files to commit rather than committing them. Does not import existing agent history — see --"+flagImportHistory+". With --global, accepts the global enable disclosure, which is still printed")
	cmd.Flags().BoolVar(&opts.ImportHistory, flagImportHistory, false, importHistoryFlagUsage)
	addInsecureHTTPAuthFlag(cmd, &insecureHTTPAuth)

	// Bootstrap flags for non-git-repo folders.
	cmd.Flags().BoolVar(&bootstrapOpts.InitRepo, "init-repo", false, "If not a git repo, initialize one non-interactively")
	cmd.Flags().BoolVar(&bootstrapOpts.NoInitRepo, "no-init-repo", false, "If not a git repo, exit instead of prompting to initialize one")
	cmd.Flags().StringVar(&bootstrapOpts.InitialCommitMessage, "initial-commit-message", "", "Commit message for the initial commit when bootstrapping a new repo")
	cmd.Flags().BoolVar(&bootstrapOpts.SkipInitialCommit, "skip-initial-commit", false, "Don't create the initial commit when bootstrapping a new repo")
	cmd.MarkFlagsMutuallyExclusive("init-repo", "no-init-repo")
	cmd.MarkFlagsMutuallyExclusive("initial-commit-message", "skip-initial-commit")

	// Provide a helpful error when --agent is used without a value
	defaultFlagErr := cmd.FlagErrorFunc()
	cmd.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		var valErr *pflag.ValueRequiredError
		if errors.As(err, &valErr) && valErr.GetSpecifiedName() == agentFlagName {
			printMissingAgentError(c.ErrOrStderr())
			return NewSilentError(errors.New("missing agent name"))
		}
		return defaultFlagErr(c, err)
	})

	return cmd
}

func continueEnableAfterAgentValidation(
	ctx context.Context,
	cmd *cobra.Command,
	opts EnableOptions,
	selectedAgent agent.Agent,
	repoRoot string,
	needsIdentity bool,
	resolveIdentity gitIdentityResolver,
) error {
	opts.errOut = cmd.ErrOrStderr()
	if selectedAgent != nil {
		if err := runEnableIdentityPreflight(ctx, cmd, repoRoot, needsIdentity, resolveIdentity); err != nil {
			return err
		}
		ensureLogger(cmd)
		if err := setupAgentHooksNonInteractive(cmd.Context(), cmd.OutOrStdout(), selectedAgent, opts); err != nil {
			return err
		}
		// Here rather than in setupAgentHooksNonInteractive, which `entire
		// agent add` also runs without enable's destination report after it.
		printSetupCheckpointDestinationNote(cmd.Context(), cmd.OutOrStdout())
		return nil
	}

	if settings.IsSetUpAny(ctx) {
		preflight := func() error {
			return runEnableIdentityPreflight(ctx, cmd, repoRoot, needsIdentity, resolveIdentity)
		}
		return runEnableOnConfiguredRepoWithPreflight(ctx, cmd, opts, preflight)
	}

	// First-time bare enable owns agent selection here so authentication can be
	// placed after selection but before runEnableInteractive mutates hooks or
	// settings.
	agents, err := selectAgentsForSetup(ctx, cmd.OutOrStdout(), opts)
	if err != nil {
		return err
	}
	if err := runEnableIdentityPreflight(ctx, cmd, repoRoot, needsIdentity, resolveIdentity); err != nil {
		return err
	}
	ensureLogger(cmd)
	return runEnableInteractive(cmd.Context(), cmd.OutOrStdout(), agents, opts)
}

func runEnableIdentityPreflight(ctx context.Context, cmd *cobra.Command, repoRoot string, needed bool, resolve gitIdentityResolver) error {
	if !needed {
		return nil
	}
	return ensureGitIdentity(ctx, cmd.OutOrStdout(), execRunner{}, repoRoot, resolve)
}

// cacheTrailsEnablementAfterEnable probes and caches whether trails are
// enabled for the repo that was just enabled. Strictly best-effort and fully
// silent: enabling works offline, and every outcome (no origin remote, not
// logged in, network error, probe failure) is swallowed.
func cacheTrailsEnablementAfterEnable(ctx context.Context, insecureHTTPAuth bool) {
	discoveryCtx, cancel := context.WithTimeout(ctx, enableTrailsProbeBudget)
	defer cancel()
	rawURL, err := gitremote.GetRemoteURL(discoveryCtx, "origin")
	if err != nil || strings.TrimSpace(rawURL) == "" {
		// Local-only repo with no origin yet — nothing to probe.
		return
	}

	info, err := gitremote.ResolveInfo(discoveryCtx, "", nil, rawURL)
	if err != nil {
		logging.Debug(ctx, "skipping trails enablement probe: unresolved origin identity", "error", err)
		return
	}
	if info.Forge == "" {
		// Trails are only available for remotes that map to a supported forge.
		// Persist the negative locally even if auth is unavailable so a stale true
		// cache from a previous origin does not inject on the prompt path.
		if err := saveTrailsEnabledForRemote(ctx, info.Forge, info.Owner, info.Repo, false); err != nil {
			logging.Debug(ctx, "failed to cache trails enablement", "error", err)
		}
		return
	}

	probeAndCacheTrailsEnablement(ctx, insecureHTTPAuth, info)
}

// enableTrailsProbeBudget bounds the trails-enablement probe. It runs
// synchronously on the enable success path, so a backend that accepts the
// connection but never responds must not hang the command after it has already
// printed success.
const enableTrailsProbeBudget = 3 * time.Second

// probeAndCacheTrailsEnablement checks whether trails are enabled for the repo
// that was just enabled, and caches the decision. Routes through
// trailRefreshAPIClient (see its doc for why) rather than the generic
// data-API/BFF client.
func probeAndCacheTrailsEnablement(ctx context.Context, insecureHTTPAuth bool, info *gitremote.Info) {
	// The deadline bounds the NETWORK work only. The cache writes keep the
	// caller's ctx: saveTrailsEnabledForScope, the single writer they funnel
	// through, already guarantees a spent deadline cannot lose the answer.
	probeCtx, cancel := context.WithTimeout(ctx, enableTrailsProbeBudget)
	defer cancel()

	client, repoID, notOnboarded, err := trailsCellClient(probeCtx, insecureHTTPAuth, info.Forge, info.Owner, info.Repo)
	if notOnboarded {
		if saveErr := saveTrailsEnabledForRemote(ctx, info.Forge, info.Owner, info.Repo, false); saveErr != nil {
			logging.Debug(ctx, "failed to cache trails enablement", "error", saveErr)
		}
		return
	}
	if err != nil {
		logging.Debug(ctx, "trails enablement probe client unavailable", "error", err)
		return
	}
	enabled, err := client.TrailsEnabled(probeCtx, repoID)
	if err != nil {
		logging.Debug(ctx, "trails enablement probe failed", "error", err)
		return
	}
	if err := saveTrailsEnabledForRemote(ctx, info.Forge, info.Owner, info.Repo, enabled); err != nil {
		logging.Debug(ctx, "failed to cache trails enablement", "error", err)
	}
}

func newDisableCmd() *cobra.Command {
	var useLocalSettings bool
	var useProjectSettings bool
	var uninstall bool
	var force bool
	var disableGlobal bool

	cmd := &cobra.Command{
		Use:   "disable",
		Short: "Disable Entire in current repository",
		Long: `Disable Entire integrations in the current repository.

By default, this command will disable Entire. Hooks will exit silently and commands will
show a disabled message.

To completely remove Entire integrations from this repository, use --uninstall:
  - .entire/ directory (settings, logs, metadata)
  - Git hooks (prepare-commit-msg, commit-msg, post-commit, post-rewrite, pre-push),
    restoring any hooks Entire backed up
  - Session state files (.git/entire-sessions/)
  - Shadow branches older versions left behind (entire/<commit>-<worktree>);
    bare entire/<commit> branches are listed and kept, since a branch of
    yours named after a short SHA looks the same (entire clean --all)
  - Agent hooks

An external agent's hooks live inside its plugin, so removing them means asking the
plugin to do it. Any removal step that fails - built-in agent, external plugin, git
hooks, or repository state - makes the uninstall exit non-zero and report that Entire
was not fully uninstalled.

With --global, Entire stops being enabled in every repository: global_enable is
turned off in your Entire user settings and Entire's user-level agent hooks are
removed. Repositories you enabled with ` + "`entire enable`" + ` stay enabled.`,
		Annotations: map[string]string{skipGlobalEnableHooksAnnotation: skipGlobalEnableHooksEnabled},
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Before --uninstall: --global with it is refused, not ignored.
			if disableGlobal {
				return runDisableGlobal(cmd)
			}
			ctx := cmd.Context()
			if uninstall {
				return runUninstall(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), force)
			}
			if err := validateSetupFlags(useLocalSettings, useProjectSettings); err != nil {
				return err
			}
			return runDisable(ctx, cmd.OutOrStdout(), useProjectSettings)
		},
	}

	cmd.Flags().BoolVar(&useLocalSettings, "local", false, "Update .entire/settings.local.json (the default) instead of .entire/settings.json")
	cmd.Flags().BoolVar(&useProjectSettings, "project", false, "Update .entire/settings.json instead of .entire/settings.local.json")
	cmd.Flags().BoolVar(&uninstall, "uninstall", false, "Completely remove Entire from this repository")
	cmd.Flags().BoolVar(&force, "force", false, "Skip confirmation prompt (use with --uninstall)")
	cmd.Flags().BoolVar(&disableGlobal, flagGlobal, false, "Stop enabling Entire in every repository (sets global_enable to false and removes Entire's user-level hooks for every agent); repositories enabled with `entire enable` stay enabled")

	return cmd
}

// enableUnscopedInUserSettings runs enableInUserSettings for an `entire
// enable` that named no settings file, printing the enabled status when it
// handled the enable.
func enableUnscopedInUserSettings(ctx context.Context, w io.Writer, opts EnableOptions) (bool, error) {
	if opts.UseLocalSettings || opts.UseProjectSettings {
		return false, nil
	}
	handled, err := enableInUserSettings(ctx, w, true, false)
	if err != nil || !handled {
		return handled, err
	}
	return true, printEnabledStatus(ctx, w, opts)
}

func runEnableOnConfiguredRepoWithPreflight(ctx context.Context, cmd *cobra.Command, opts EnableOptions, preflight func() error) error {
	w := cmd.OutOrStdout()
	opts.snapshotCleanConfig(ctx)
	runPreflight := func() error {
		if preflight == nil {
			return nil
		}
		fn := preflight
		preflight = nil
		return fn()
	}
	// This path is by definition not a first run, so it never reaches the
	// import offer. Say so rather than dropping the flag silently.
	if opts.ImportHistory {
		noteImportHistoryNotApplicable(w)
	}
	usedSetupFlow := enableUsesSetupFlow(cmd, "")
	if usedSetupFlow {
		// Agent management runs before the strategy and checkpoint-backend
		// writes below, which reverses the order on main. That is load-bearing,
		// not incidental: the identity preflight is invoked from inside
		// runManageAgentsWithPreflight, so moving the settings writes back ahead
		// of it would persist them before authentication is known to succeed —
		// exactly what TestEnableCmd_IdentityFailurePreservesConfiguredSettings
		// asserts must not happen. Do not "restore" the original order.
		if enableNeedsAgentManagement(cmd) {
			var selectFn func(available []string) ([]string, error)
			if opts.Yes {
				selectFn = selectAllAgents
			}
			if err := runManageAgentsWithPreflight(ctx, w, opts, selectFn, runPreflight); err != nil {
				return err
			}
		}
		// Some noninteractive agent-management paths return without a picker or
		// applying agent changes. Ensure the preflight still runs before the
		// settings/strategy work below; this is a no-op when the picker path
		// already invoked it.
		if err := runPreflight(); err != nil {
			return err
		}
		if hasStrategyFlags(cmd) {
			if err := updateStrategyOptions(ctx, w, opts); err != nil {
				return err
			}
		}
		if hasCheckpointBackendFlag(cmd) {
			if err := updateCheckpointBackend(ctx, w, opts); err != nil {
				return err
			}
		}
	} else if err := runPreflight(); err != nil {
		return err
	}

	// `entire enable` is an explicit, user-initiated recovery point. A repo
	// enabled before the checkpoint_remote bootstrap existed may still carry a
	// local orphan disjoint from the checkpoint remote (#1374); EnsureSetup with
	// the bootstrap flag heals it via EnsurePrimaryRef. This is the only path to
	// the heal for a bare `entire enable` (which otherwise short-circuits on the
	// already-enabled branch below). EnsureSetup is idempotent and silent on a
	// healthy repo (hooks stay installed, gitignore/vercel config already present),
	// so this adds only the heal to the already-configured path.
	if err := opts.checkpointRemoteChoice.persist(ctx); err != nil {
		return err
	}
	if err := strategy.EnsureSetup(strategy.WithCheckpointRemoteBootstrap(ctx)); err != nil {
		return fmt.Errorf("failed to setup strategy: %w", err)
	}

	// Resolve the target scope first, then decide whether there is anything to
	// do. Enable writes to the scope resolved by settingsTargetFile, which is
	// also what strategy/checkpoint-backend updates above use. Without this, a
	// plain `entire enable` (no --project/--local) resolved the strategy write
	// to the existing project settings.json but wrote the enabled flag to
	// settings.local.json, leaving the project file the user disabled still
	// enabled=false.
	return finishEnableOnConfiguredRepo(ctx, w, opts, usedSetupFlow)
}

// finishEnableOnConfiguredRepo turns Entire on in an already configured
// repository: through the user settings file while global enable is on (see
// enableInUserSettings), else in the resolved settings file.
func finishEnableOnConfiguredRepo(ctx context.Context, w io.Writer, opts EnableOptions, usedSetupFlow bool) error {
	if handled, err := enableUnscopedInUserSettings(ctx, w, opts); handled || err != nil {
		return err
	}
	targetFile, _ := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	useProject := targetFile == settings.EntireSettingsFile

	// The merged view can report enabled while the resolved target file is
	// itself still disabled — exactly the legacy split state a pre-fix binary
	// left on disk (committed settings.json enabled:false masked by
	// settings.local.json enabled:true, which wins in the merge). In that case
	// the early "already enabled" return would never flip the target file, even
	// with an explicit --project, so `enable` could not recover that split
	// state. Only short-circuit when the merged view is enabled AND the target
	// file is not itself explicitly disabled.
	enabled, err := IsEnabled(ctx)
	if err == nil && enabled && !scopeExplicitlyDisabled(ctx, useProject) {
		if !usedSetupFlow {
			fmt.Fprintln(w, "Entire is already enabled.")
		}
		return printEnabledStatus(ctx, w, opts)
	}
	return runEnable(ctx, w, useProject, opts)
}

// scopeExplicitlyDisabled reports whether the settings file for the given scope
// exists and carries an explicit "enabled": false. A missing file or a missing
// "enabled" key returns false: those default to enabled, so there is nothing to
// recover. Used to detect the legacy split state where the merged view is
// enabled but the target file the user cares about is still disabled.
func scopeExplicitlyDisabled(ctx context.Context, useProject bool) bool {
	load := settings.LoadLocalRaw
	if useProject {
		load = settings.LoadProjectRaw
	}
	_, raw, _, err := load(ctx)
	if err != nil {
		return false
	}
	value, ok := raw["enabled"]
	if !ok {
		return false
	}
	var enabled bool
	if err := json.Unmarshal(value, &enabled); err != nil {
		return false
	}
	return !enabled
}

// runEnableInteractive runs the interactive enable flow.
// agents must be provided by the caller (via detectOrSelectAgent).
func runEnableInteractive(ctx context.Context, w io.Writer, agents []agent.Agent, opts EnableOptions) error {
	// Agents have been chosen, but no setup settings or hooks have been changed.
	opts.snapshotCleanConfig(ctx)
	if err := opts.checkpointRemoteChoice.selectAfterAgents(ctx, opts, nil); err != nil {
		return err
	}
	// Capture first-run status before we write any settings: setupEntireDirectory
	// and saveSettings below make IsSetUpAny report true. maybeOfferSessionImport
	// uses this so the import offer only fires on the very first enable.
	firstRun := !settings.IsSetUpAny(ctx)

	// Determine which settings file to write to
	// First run always creates settings.json (no prompt)
	shouldUseLocal, showNotification := determineSettingsTarget(ctx, opts.UseLocalSettings, opts.UseProjectSettings)

	if showNotification {
		fmt.Fprintln(w, "Info: Project settings exist. Saving to settings.local.json instead.")
		fmt.Fprintln(w, "  Use --project to update the project settings file.")
	}

	targetFile, configDisplay := EntireSettingsFile, configDisplayProject
	if shouldUseLocal {
		targetFile, configDisplay = EntireSettingsLocalFile, configDisplayLocal
	}

	// Loaded from the target file only, never the merged view, so the save
	// below writes this file's own keys plus what enable decides here and
	// nothing from clone preferences, the user settings file or the local
	// file (see setEnabledFlag). Loaded before any hook is installed, so a
	// refused target changes nothing.
	targetSettings, err := loadEnableTarget(ctx, targetFile, configDisplay)
	if err != nil {
		return err
	}

	// Uninstall hooks for agents that were previously active but are no longer selected
	if err := uninstallDeselectedAgentHooks(ctx, w, agents); err != nil {
		return fmt.Errorf("failed to clean up deselected agents: %w", err)
	}

	// Setup agent hooks for all selected agents
	for _, ag := range agents {
		_, pruned, err := installAgentHooks(ctx, ag, opts.ForceHooks)
		if err != nil {
			return fmt.Errorf("failed to setup %s hooks: %w", ag.Type(), err)
		}
		if pruned {
			reportPrunedStaleHooks(w, ag)
		}
		warnCodexHooksAfterSetup(ctx, w, ag)
		if err := setupOptionalSearchSkill(ctx, w, ag, opts); err != nil {
			return err
		}
		if err := setupOptionalAgentHelpSkill(ctx, w, ag, opts); err != nil {
			return err
		}
	}
	// Setup .entire directory
	if _, err := setupEntireDirectory(ctx); err != nil {
		return fmt.Errorf("failed to setup .entire directory: %w", err)
	}

	targetSettings.Enabled = true
	if opts.AbsoluteGitHookPath {
		targetSettings.AbsoluteGitHookPath = true
	}

	// Auto-enable external_agents if any selected agent is external. Deferred
	// to a separate local-file write below rather than set on this struct,
	// which may be headed for the project file where the grant is inert.
	externalAgentSelected := false
	for _, ag := range agents {
		if external.IsExternal(ag) {
			externalAgentSelected = true
			break
		}
	}

	opts.applyStrategyOptions(targetSettings)

	if err := applyCheckpointBackendFlag(targetSettings, enableCheckpointBackend(ctx, opts.CheckpointBackend, firstRun)); err != nil {
		return err
	}

	if err := saveSettingsToTarget(ctx, targetSettings, targetFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}

	// Written separately from the target above: the grant is honored only
	// from the local file, and the target here may be the project one.
	if externalAgentSelected {
		grant, err := enableExternalAgentsLocally(ctx)
		if err != nil {
			return err
		}
		warnIneffectiveExternalAgentsGrant(w, grant)
	}

	// The git hook is decided from the flag and the merged view, not the
	// target file: absolute_git_hook_path may sit only in the local file
	// while this enable writes settings.json, and the target was read
	// without the loader's tracked-file check, so a settings.local.json
	// committed to the repository must not reach the hook through it.
	// Only the write above stays scoped.
	hookAbsoluteGitHookPath := opts.AbsoluteGitHookPath
	if mergedSettings, err := LoadEntireSettings(ctx); err != nil {
		logging.Warn(ctx, "could not load merged settings for hook installation; proceeding with the flag only, so a local override (absolute_git_hook_path) may not be applied to the generated git hook", "error", err)
	} else {
		hookAbsoluteGitHookPath = hookAbsoluteGitHookPath || mergedSettings.AbsoluteGitHookPath
	}
	if _, err := strategy.InstallGitHook(ctx, true, hookAbsoluteGitHookPath); err != nil {
		return fmt.Errorf("failed to install git hooks: %w", err)
	}
	strategy.CheckAndWarnHookManagers(ctx, w, hookAbsoluteGitHookPath)
	fmt.Fprintln(w, "  ✓ Installed hooks")

	fmt.Fprintln(w, "  ✓ Configured project")
	fmt.Fprintf(w, "    %s\n", configDisplay)

	var vercelPromptFn func() (bool, error)
	if opts.Yes {
		vercelPromptFn = func() (bool, error) { return true, nil }
	}
	if _, err := maybePromptVercelDeploymentDisable(ctx, w, targetFile, vercelPromptFn); err != nil {
		return err
	}

	// An answer in this file or any other layer stays where it was given
	// rather than being copied into the file written here.
	willAsk := telemetryWillAsk(opts.Telemetry, opts.Yes)
	if err := decideTelemetry(targetSettings, opts.Telemetry, telemetryAnswered(ctx, targetSettings, willAsk), opts.Yes); err != nil {
		return fmt.Errorf("telemetry consent: %w", err)
	}
	// Only the telemetry key is written here, on a fresh read of the target:
	// the Vercel prompt and the external-agents grant wrote their own keys to
	// it since the save above, and a save of targetSettings would erase them.
	if err := saveTelemetryToTarget(ctx, targetSettings.Telemetry, targetFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}
	if err := opts.checkpointRemoteChoice.persist(ctx); err != nil {
		return err
	}

	// Explicit, user-initiated setup: allow EnsurePrimaryRef to fetch a
	// missing primary metadata ref from a configured checkpoint_remote
	// (bootstrapPrimaryFromCheckpointRemote is otherwise a no-op — see
	// strategy.WithCheckpointRemoteBootstrap).
	if err := strategy.EnsureSetup(strategy.WithCheckpointRemoteBootstrap(ctx)); err != nil {
		return fmt.Errorf("failed to setup strategy: %w", err)
	}

	// Offer to import pre-existing agent history for the just-selected agents.
	// First-run only; best-effort (never fails enable).
	maybeOfferSessionImport(ctx, w, agents, opts, firstRun)

	if opts.SuppressDoneMessage {
		// Bootstrap finalize will print its own completion summary after
		// making the initial commit and pushing.
		return nil
	}

	fmt.Fprintln(w, "\nReady.")

	if err := offerCommitConfig(ctx, w, opts); err != nil {
		return err
	}
	printSetupCheckpointDestinationNote(ctx, w)

	return nil
}

// telemetryAnswered reports whether a telemetry answer is already stored: in
// target, or in the merged view, which folds in the user settings file and
// the local file. When the merged view cannot be read, an answer may exist
// that nobody could check, so the question counts as open only if the caller
// will ask a person (willAsk); otherwise it counts as answered, so that
// neither --yes nor ENTIRE_TELEMETRY_OPTOUT writes over it.
func telemetryAnswered(ctx context.Context, target *EntireSettings, willAsk bool) bool {
	if target.Telemetry != nil {
		return true
	}
	merged, err := LoadEntireSettings(ctx)
	if err != nil {
		logging.Warn(ctx, "could not read the merged settings to check for a telemetry answer", "error", err, "asking", willAsk)
		return !willAsk
	}
	return merged.Telemetry != nil
}

// printEnabledStatus prints agents, a hint about `entire agent`, and the
// configuration still to commit. It fails only when the commit offer is
// interrupted.
func printEnabledStatus(ctx context.Context, w io.Writer, opts EnableOptions) error {
	if displayNames := InstalledAgentDisplayNames(ctx); len(displayNames) > 0 {
		fmt.Fprintf(w, "Agents: %s\n", strings.Join(displayNames, ", "))
	}
	fmt.Fprintln(w, "\nTo add more agents, run `entire agent add <name>`.")
	if err := offerCommitConfig(ctx, w, opts); err != nil {
		return err
	}
	printSetupCheckpointDestinationNote(ctx, w)
	return nil
}

// enableCheckpointBackend is the backend enable writes when no
// --checkpoint-backend is given: the git-refs default on a first run, and,
// in a repository with no settings file of its own (global enable makes
// IsSetUpAny true everywhere), the backend already in effect from the user
// preference or the clone's automatic decision. Creating the settings file
// would otherwise drop those layers and leave the repository on the
// git-branch fallback. Empty writes nothing. An explicit flag value wins.
func enableCheckpointBackend(ctx context.Context, explicit string, firstRun bool) string {
	if explicit != "" {
		return explicit
	}
	if firstRun {
		return firstRunCheckpointBackendDefault()
	}
	if settings.IsSetUp(ctx) || settings.IsSetUpLocal(ctx) {
		return ""
	}
	cfg, source, err := settings.LoadCheckpointsConfigWithSource(ctx)
	if err != nil || cfg == nil {
		return ""
	}
	switch source {
	case settings.CheckpointsSourceUser, settings.CheckpointsSourceAuto,
		settings.CheckpointsSourceAutoV1Branch, settings.CheckpointsSourceAutoUndecided:
		return cfg.Primary.Type
	case settings.CheckpointsSourceEnv, settings.CheckpointsSourceLocal, settings.CheckpointsSourceProject,
		settings.CheckpointsSourceClaudeCloud, settings.CheckpointsSourceAutoUnresolved,
		settings.CheckpointsSourceDefault:
		// env replaces settings and a file's block already decides (the Claude
		// Code cloud backend only stands in for one, so it is never written). With the
		// legacy-branch lookup failed, nothing is written: the new settings
		// file then leaves the repository on the git-branch fallback, which
		// cannot hide a team's existing v1 checkpoints the way guessing
		// git-refs could.
		return ""
	}
	return ""
}

// firstRunCheckpointBackendDefault is the backend written on first-time
// setups when --checkpoint-backend wasn't passed: the git-refs store (a
// storage-topology question is unanswerable during first-time setup). Empty —
// write nothing — while the ENTIRE_CHECKPOINTS_PRIMARY override is active:
// the env fully replaces any settings block, so persisting a default here
// would write config that diverges from the backend actually in use (and
// break harnesses that pin git-branch via the env).
func firstRunCheckpointBackendDefault() string {
	if os.Getenv(settings.EnvCheckpointsPrimary) != "" {
		return ""
	}
	return checkpointBackendRefsAlias
}

// runEnable flips the enabled flag to true in the scope chosen by the caller
// (see setEnabledFlag). Callers resolve the scope: runEnableOnConfiguredRepo
// uses settingsTargetFile so a bare `entire enable` targets the committed
// settings.json when present and can recover a repo disabled there.
func runEnable(ctx context.Context, w io.Writer, useProjectSettings bool, opts EnableOptions) error {
	if err := setEnabledFlag(ctx, true, useProjectSettings); err != nil {
		return err
	}

	fmt.Fprintln(w, "Entire is now enabled.")
	return printEnabledStatus(ctx, w, opts)
}

// runDisable flips the enabled flag to false in the resolved settings scope.
//
// Scope resolution is deliberately asymmetric with enable because
// settings.local.json overrides settings.json in the merged view:
//   - bare `entire disable` (and --local) writes settings.local.json — the
//     minimal, always-effective way to silence Entire on one machine without
//     editing committed team config;
//   - --project writes the committed settings.json (and setEnabledFlag also
//     syncs the local file if present, so a stale local override can't leave
//     the repo enabled).
//
// This restores origin/main's default (bare disable -> local) and matches the
// --project flag's help text. Enable, by contrast, must reach the committed
// file to recover a project the user disabled there, so it resolves via
// settingsTargetFile (see runEnableOnConfiguredRepo). --local is accepted for
// symmetry with enable; for disable it is the same as the bare default.
func runDisable(ctx context.Context, w io.Writer, useProjectSettings bool) error {
	targetFile := settings.EntireSettingsLocalFile
	configDisplay := configDisplayLocal
	if useProjectSettings {
		targetFile = settings.EntireSettingsFile
		configDisplay = configDisplayProject
	}

	// A repository on only through global enable, or claimed in the user
	// settings file, is turned off there, so every clone and worktree of it
	// stays off; the per-worktree local file would leave the others recording.
	globalOnly := false
	if s, err := LoadEntireSettings(ctx); err == nil && (s.UnclaimedByDeveloper() || s.RepoRule().UserTierTurnsOn()) {
		if !useProjectSettings {
			if err := disableInUserSettings(ctx, w, s.RepoRule().Source == settings.RuleGlobal); err != nil {
				return err
			}
			// A local file still enabling this worktree outranks the
			// entry; turn it off too, below.
			if after, err := LoadEntireSettings(ctx); err != nil || !after.Enabled {
				return nil //nolint:nilerr // the entry is written; a reload failure changes nothing
			}
		}
		globalOnly = s.UnclaimedByDeveloper()
	}

	// Already off through a `repos` entry: writing a local file too would add
	// .entire settings to a working tree the user never enabled.
	if !useProjectSettings {
		if s, err := LoadEntireSettings(ctx); err == nil && !s.Enabled {
			switch rule := s.RepoRule(); {
			case rule.ExactOff():
				fmt.Fprintf(w, "Entire is already off here: turned off by %q in your user settings (%s).\n", settings.DisplayKey(rule.Key), usersettings.Path())
				return nil
			case rule.Source == settings.RuleFolder:
				// A folder rule leaves clones outside the folder recording;
				// turn this repository itself off, by its own entry.
				return disableInUserSettings(ctx, w, false)
			}
		}
	}

	if err := setEnabledFlag(ctx, false, targetFile == settings.EntireSettingsFile); err != nil {
		return err
	}
	if globalOnly {
		// Keep the local files beside the committed one just written out of
		// git, in a repository that may have no .entire/.gitignore yet. After
		// the write, so the file no longer ignores itself and can be committed.
		if err := strategy.EnsureEntireGitignore(ctx); err != nil {
			logging.Debug(ctx, "disable: could not update .entire/.gitignore", slog.String("error", err.Error()))
		}
	}

	fmt.Fprintf(w, "Entire is now disabled (%s).\n", configDisplay)
	return nil
}

// disableInUserSettings writes enabled: false to this repository's `repos`
// entry, for every clone and worktree.
func disableInUserSettings(ctx context.Context, w io.Writer, globalOnly bool) error {
	keys, err := setRepoEnabledHere(ctx, false)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "Entire is now disabled in %s (repos in %s).\n", describeRepoKeys(keys), usersettings.Path())
	if globalOnly {
		fmt.Fprintln(w, "global enable stays on for your other repositories.")
	}
	return nil
}

// setEnabledFlag flips only the "enabled" key in the target scope's settings
// file, and — when writing the project scope — also syncs that one key into
// settings.local.json if it exists. The sync is one-directional (project ->
// local) because settings.local.json overrides settings.json in the merged
// view, so a stale local "enabled": false would otherwise keep the repo
// disabled after a project-scope re-enable.
//
// This is the canonical explanation of the merged-vs-scoped write rule that the
// whole enable/disable surface follows; other sites point here.
//
// The write path stays scoped to a single file's own raw JSON on purpose.
// Enable/disable *read* current state through the LoadEntireSettings merged
// view (e.g. IsEnabled), which flattens settings.local.json overrides
// (log_level, absolute_git_hook_path, personal strategy_options/checkpoint_remote, ...) on
// top of settings.json. Writing that merged struct back into one file would
// leak a developer's local-only overrides into the shared, committed project
// file whenever a write resolves to settings.json. setRawBool
// therefore edits only the "enabled" key in each file's own content; its
// sibling saveEnabledState applies the same rule to a caller-provided,
// already-target-scoped struct.
func setEnabledFlag(ctx context.Context, enabled, useProjectSettings bool) error {
	if useProjectSettings {
		if err := setRawBool(ctx, settings.LoadProjectRaw, settings.SaveProjectRaw, "enabled", enabled); err != nil {
			return fmt.Errorf("failed to save settings: %w", err)
		}
		// Also update local if it exists, so it doesn't override.
		if localExists(ctx) {
			if err := setRawBool(ctx, settings.LoadLocalRaw, settings.SaveLocalRaw, "enabled", enabled); err != nil {
				return fmt.Errorf("failed to save local settings: %w", err)
			}
		}
	} else {
		if err := setRawBool(ctx, settings.LoadLocalRaw, settings.SaveLocalRaw, "enabled", enabled); err != nil {
			return fmt.Errorf("failed to save local settings: %w", err)
		}
	}
	return nil
}

// setRawBool loads a settings file via load, sets one boolean key, and writes
// it back via save, preserving every other key already in that file.
func setRawBool(
	ctx context.Context,
	load func(context.Context) (path string, raw map[string]json.RawMessage, exists bool, err error),
	save func(ctx context.Context, path string, raw map[string]json.RawMessage) error,
	key string,
	value bool,
) error {
	path, raw, _, err := load(ctx)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", key, err)
	}
	raw[key] = encoded
	return save(ctx, path, raw)
}

// saveEnabledState writes the caller-provided, already-target-scoped struct s
// to the target file, then applies the same one-directional project -> local
// sync of the "enabled" key as setEnabledFlag (see that function for the full
// merged-vs-scoped rationale). s must already be scoped to the target file's
// own content: it is intentionally NOT written into the other scope, which
// would overwrite that file's own fields (log_level, absolute_git_hook_path, personal
// strategy_options, ...) — the same leak this rule prevents, in the other
// direction.
func saveEnabledState(ctx context.Context, s *EntireSettings, useProjectSettings bool) error {
	if useProjectSettings {
		if err := SaveEntireSettings(ctx, s); err != nil {
			return fmt.Errorf("failed to save settings: %w", err)
		}
		// Also sync just the enabled key to local if it exists, so it doesn't override.
		if localExists(ctx) {
			if err := setRawBool(ctx, settings.LoadLocalRaw, settings.SaveLocalRaw, "enabled", s.Enabled); err != nil {
				return fmt.Errorf("failed to save local settings: %w", err)
			}
		}
	} else {
		if err := SaveEntireSettingsLocal(ctx, s); err != nil {
			return fmt.Errorf("failed to save local settings: %w", err)
		}
	}
	return nil
}

// localExists checks if settings.local.json exists.
func localExists(ctx context.Context) bool {
	return settings.IsSetUpLocal(ctx)
}

func hasDevinCaptureData(ctx context.Context, ag agent.Agent) bool {
	if ctx.Err() != nil || ag.Name() != devinAgentName || !external.IsExternal(ag) {
		return false
	}
	provider, ok := ag.(interface{ CaptureDataDir() string })
	if !ok {
		return false
	}
	name := provider.CaptureDataDir()
	if name == "" {
		// Keep checking sessions saved by adapters predating capture_data_dir.
		name = "entire-devin"
	}
	if validation.ValidateFileNameComponent(name) != nil {
		return false
	}
	root, err := gitdir.Open(ctx)
	if err != nil {
		return false
	}
	// With exactly one component, Lstat never follows a plugin-supplied link.
	info, err := root.Lstat(name)
	return err == nil && info.IsDir()
}

// A plugin can capture without repository hooks. Only ask it to check saved
// work separately after a clean negative probe. A failed probe stays unchecked.
func devinCaptureGuard(ctx context.Context, state agentHookState) agent.HookSupport {
	if slices.Contains(state.installed, devinAgentName) || slices.Contains(state.uncheckedNames(), devinAgentName) {
		return nil
	}
	ag, err := agent.Get(devinAgentName)
	if err != nil || !hasDevinCaptureData(ctx, ag) {
		return nil
	}
	hs, ok := agent.AsHookSupport(ag)
	if !ok {
		return nil
	}
	return hs
}

// runRemoveAgent removes hooks for a specific agent.
func runRemoveAgent(ctx context.Context, w io.Writer, name string) error {
	if types.AgentName(name) == retiredGeminiAgentName && !retiredGeminiNameClaimed() {
		return runRemoveRetiredGeminiHooks(ctx, w)
	}

	// Unlike discoverNamedExternalAgent, keep the error: a plugin that is on
	// $PATH but cannot register would otherwise read as a misspelled name.
	if err := external.DiscoverAndRegisterNamedAlways(ctx, types.AgentName(name)); err != nil {
		return fmt.Errorf("agent %s: %w", name, err)
	}
	ag, err := agent.Get(types.AgentName(name))
	if err != nil {
		printWrongAgentError(w, name)
		return NewSilentError(errors.New("wrong agent name"))
	}

	hookAgent, ok := agent.AsHookSupport(ag)
	if !ok {
		return fmt.Errorf("agent %s does not support hooks", name)
	}

	// Fail rather than uninstall blind: this path targets one agent the user
	// named, so they can fix what broke the check (an unreadable or malformed
	// config file — a missing one cleanly reports "not installed") and re-run.
	installed, err := hookAgent.AreHooksInstalled(ctx)
	if err != nil {
		logging.Debug(ctx, "hooks-installed check failed, not removing",
			"agent", name, "error", err)
		return fmt.Errorf("failed to remove %s hooks: %w", ag.Type(), err)
	}
	if !installed {
		if hasDevinCaptureData(ctx, ag) {
			if err := hookAgent.UninstallHooks(ctx); err != nil {
				return fmt.Errorf("failed to check Devin capture data: %w", err)
			}
			fmt.Fprintln(w, "Checked Devin capture data. No repository hooks were installed.")
			return nil
		}
		fmt.Fprintf(w, "%s hooks are not installed.\n", ag.Type())
		return nil
	}

	if err := hookAgent.UninstallHooks(ctx); err != nil {
		return fmt.Errorf("failed to remove %s hooks: %w", ag.Type(), err)
	}
	warnCodexHooksAfterRemoval(ctx, w, ag)

	// Antigravity's title tee lives in agy's GLOBAL settings.json, not in
	// this repo. `entire agent remove` is itself a per-repo command (it edits
	// only this repo's .agents/hooks.json), and there is no machine-wide
	// "remove Antigravity everywhere" command, so this is the one place the
	// global slot is released: `entire disable` deliberately leaves it alone.
	// The cost is real and stated to the user below — removing the tee here
	// disables token capture for every OTHER repo still using Antigravity
	// until `entire agent add antigravity` (or doctor) repairs it there.
	// Counting the repos that still depend on the slot before releasing it
	// is a deferred product decision, tracked on trail 444.
	teeRemoved := false
	if ag.Name() == agent.AgentNameAntigravity && antigravity.TitleTeeInstalled() {
		if err := antigravity.UninstallTitleTee(); err != nil {
			logging.Warn(ctx, "failed to uninstall antigravity title tee",
				"error", err.Error())
		} else {
			teeRemoved = true
		}
	}

	fmt.Fprintf(w, "Removed %s hooks.\n", ag.Type())
	if teeRemoved {
		fmt.Fprintln(w, "Note: the Antigravity title-tee was removed from agy's global settings —")
		fmt.Fprintln(w, "this disables token capture in any other repositories still using Antigravity.")
		fmt.Fprintln(w, "Run `entire agent add antigravity` (or `entire doctor`) there to restore it.")
	}
	return nil
}

// runRemoveRetiredGeminiHooks answers `entire agent remove gemini`, the command
// a user reaches for to clear the hooks removed Gemini CLI support left behind.
func runRemoveRetiredGeminiHooks(ctx context.Context, w io.Writer) error {
	worktreeRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return fmt.Errorf("failed to remove Gemini CLI hooks: %w", err)
	}
	changed, err := removeRetiredGeminiHooks(worktreeRoot)
	if err != nil {
		return fmt.Errorf("failed to remove Gemini CLI hooks: %w", err)
	}
	if !changed {
		fmt.Fprintln(w, "Gemini CLI hooks are not installed.")
		return nil
	}
	fmt.Fprintln(w, "Removed Gemini CLI hooks. Gemini CLI is no longer supported.")
	return nil
}

// DisabledMessage is the message shown when Entire is disabled
const DisabledMessage = "Entire is disabled. Run `entire enable` to re-enable."

// checkDisabledGuard checks if Entire is disabled and prints a message if so.
// Returns true if the caller should exit (i.e., Entire is disabled).
// On error reading settings, defaults to enabled (returns false).
func checkDisabledGuard(ctx context.Context, w io.Writer) bool {
	enabled, err := IsEnabled(ctx)
	if err != nil {
		// Default to enabled on error
		return false
	}
	if !enabled {
		fmt.Fprintln(w, DisabledMessage)
		return true
	}
	return false
}

// uninstallDeselectedAgentHooks removes hooks for agents that were previously
// installed but are not in the selected list. This handles the case where a user
// re-runs `entire enable` and deselects an agent.
func uninstallDeselectedAgentHooks(ctx context.Context, w io.Writer, selectedAgents []agent.Agent) error {
	installedNames := GetAgentsWithHooksInstalled(ctx)
	if len(installedNames) == 0 {
		return nil
	}

	selectedSet := make(map[types.AgentName]struct{}, len(selectedAgents))
	for _, ag := range selectedAgents {
		selectedSet[ag.Name()] = struct{}{}
	}

	var errs []error
	for _, name := range installedNames {
		if _, selected := selectedSet[name]; selected {
			continue
		}
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		hookAgent, ok := agent.AsHookSupport(ag)
		if !ok {
			continue
		}
		if err := hookAgent.UninstallHooks(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to uninstall %s hooks: %w", ag.Type(), err))
		} else {
			warnCodexHooksAfterRemoval(ctx, w, ag)
			fmt.Fprintf(w, "Removed %s hooks\n", ag.Type())
		}
	}
	return errors.Join(errs...)
}

// setupAgentHooks sets up hooks for a given agent.
// Returns the number of hooks installed (0 if already installed).
func setupAgentHooks(ctx context.Context, ag agent.Agent, forceHooks bool) (int, error) {
	hookAgent, ok := agent.AsHookSupport(ag)
	if !ok {
		return 0, fmt.Errorf("agent %s does not support hooks", ag.Name())
	}

	count, err := hookAgent.InstallHooks(ctx, forceHooks)
	if err != nil {
		return 0, fmt.Errorf("failed to install %s hooks: %w", ag.Name(), err)
	}

	return count, nil
}

// installAgentHooks installs ag's hooks (setupAgentHooks) and reports whether
// the install also pruned or updated outdated Entire hooks (for Claude Code,
// the retired post-todo hook or a hook missing its timeout). The stale check
// runs before the install, because afterwards there is nothing left to detect.
// Every enable path reports it, so a rewritten config is never called "already
// installed" or left unmentioned.
func installAgentHooks(ctx context.Context, ag agent.Agent, forceHooks bool) (installed int, prunedStale bool, err error) {
	if reporter, ok := agent.AsStaleHookReporter(ag); ok {
		prunedStale = reporter.HasStaleManagedHooks(ctx)
	}
	installed, err = setupAgentHooks(ctx, ag, forceHooks)
	if err != nil {
		return 0, false, err
	}
	return installed, prunedStale, nil
}

// reportPrunedStaleHooks tells the user an install removed or updated outdated
// Entire hooks in ag's config.
func reportPrunedStaleHooks(w io.Writer, ag agent.Agent) {
	fmt.Fprintf(w, "  Updated outdated Entire hooks for %s\n", ag.Description())
}

func setupAgentHookSet(ctx context.Context, w io.Writer, agents []agent.Agent, forceHooks bool) ([]agent.Agent, []error) {
	var successful []agent.Agent
	var errs []error
	for _, ag := range agents {
		_, pruned, err := installAgentHooks(ctx, ag, forceHooks)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to setup %s hooks: %w", ag.Type(), err))
			continue
		}
		if pruned {
			reportPrunedStaleHooks(w, ag)
		}
		warnCodexHooksAfterSetup(ctx, w, ag)
		successful = append(successful, ag)
	}
	return successful, errs
}

func warnCodexHooksAfterSetup(ctx context.Context, w io.Writer, ag agent.Agent) {
	if ag.Name() != agent.AgentNameCodex {
		return
	}

	diagnostics := codexagent.InspectHookDiagnosticsLightweight(ctx)
	if !diagnostics.PathsDiffer() {
		return
	}
	fmt.Fprintf(w, "  Codex reads hooks from: %s\n", diagnostics.Discovery.DiscoveredHooks.Path())
	fmt.Fprintf(w, "  Entire configured this worktree at: %s\n", diagnostics.WorktreeHooks.Path())
	fmt.Fprintln(w, "  Hooks in the current-worktree file will not run here.")
	writeCodexPrimaryCheckoutRemedy(w)
}

func warnCodexHooksAfterRemoval(ctx context.Context, w io.Writer, ag agent.Agent) {
	if ag.Name() != agent.AgentNameCodex {
		return
	}

	diagnostics := codexagent.InspectHookDiagnosticsLightweight(ctx)
	if diagnostics.Discovered.State != codexagent.HookFileEntire {
		return
	}
	fmt.Fprintf(w, "  Codex still reads Entire hooks from: %s\n", diagnostics.Discovery.DiscoveredHooks.Path())
	fmt.Fprintln(w, "  .codex/hooks.json is tracked — remove the Entire-managed entries there and commit the change.")
}

// promptAgentSelection shows the interactive multi-select agent picker and
// returns the chosen agent names. It is a package-level var so tests can
// substitute it — no real TTY/form is available under `go test`.
var promptAgentSelection = func(options []huh.Option[string]) ([]string, error) {
	var selected []string
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewMultiSelect[string]().
				Title("Select the agents you want to use").
				Description("Use space to select, enter to confirm.").
				Options(options...).
				Height(uiform.SingleLineMultiSelectHeight(len(options))).
				Validate(func(sel []string) error {
					if len(sel) == 0 {
						return errors.New("please select at least one agent")
					}
					return nil
				}).
				Value(&selected),
		),
	)
	if err := form.Run(); err != nil {
		return nil, fmt.Errorf("agent selection cancelled: %w", err)
	}
	return selected, nil
}

// detectOrSelectAgent tries to auto-detect agents, or prompts the user to select.
// Returns the detected/selected agents and any error.
//
// On first run (no hooks installed):
//   - Shows the interactive multi-select (TTY available and no selectFn override)
//   - Pre-selects detected built-in agents so the user can confirm with enter
//     or add more; detected external agents are shown but not pre-selected
//   - Non-interactive (no TTY): uses detected agents, else the default agent
//
// On re-run (hooks already installed):
//   - Shows the interactive multi-select (TTY available and no selectFn override)
//   - Pre-selects only agents that have hooks installed (respects prior deselection)
//   - Non-interactive (no TTY): keeps the currently installed agents
//
// selectFn overrides the prompt with a caller-supplied selection (--yes uses
// selectAllAgents; tests inject their own), bypassing the form even on a TTY.
// When nil, the real multi-select form is shown.
func detectOrSelectAgent(ctx context.Context, w io.Writer, selectFn func(available []string) ([]string, error)) ([]agent.Agent, error) {
	// Check for agents with hooks already installed (re-run detection)
	installedAgentNames := GetAgentsWithHooksInstalled(ctx)
	hasInstalledHooks := len(installedAgentNames) > 0

	// Try auto-detection
	detected := agent.DetectAll(ctx)

	// First run: use existing auto-detect shortcuts
	if !hasInstalledHooks {
		switch {
		case len(detected) == 1:
			// Announce the single detected built-in agent; it is pre-selected
			// in the multi-select form below so the user can confirm it or add
			// more. --yes (selectFn != nil) uses the caller's selection and
			// skips the announcement.
			if selectFn == nil && isBuiltInAgent(detected[0]) {
				fmt.Fprintf(w, "Detected agent: %s\n\n", detected[0].Type())
			}

		case len(detected) > 1:
			agentTypes := make([]string, 0, len(detected))
			for _, ag := range detected {
				agentTypes = append(agentTypes, string(ag.Type()))
			}
			fmt.Fprintf(w, "Detected multiple agents: %s\n", strings.Join(agentTypes, ", "))
			fmt.Fprintln(w)
		}
	}

	// When no selectFn is provided, check if we can prompt interactively.
	// A selectFn (e.g. from --yes) bypasses the interactive prompt entirely.
	if selectFn == nil && !interactive.CanPromptInteractively() {
		if hasInstalledHooks {
			// Re-run without TTY — keep currently installed agents
			agents := make([]agent.Agent, 0, len(installedAgentNames))
			for _, name := range installedAgentNames {
				ag, err := agent.Get(name)
				if err != nil {
					continue
				}
				agents = append(agents, ag)
			}
			return agents, nil
		}
		if len(detected) > 0 {
			return detected, nil
		}
		defaultAgent := agent.Default()
		if defaultAgent == nil {
			return nil, errors.New("no default agent available")
		}
		fmt.Fprintf(w, "Agent: %s (use --agent to change)\n\n", defaultAgent.Type())
		return []agent.Agent{defaultAgent}, nil
	}

	// Build pre-selection set.
	// On re-run: only pre-select agents with hooks installed (respect prior deselection).
	// On first run: pre-select detected built-in agents only.
	preSelectedSet := make(map[types.AgentName]struct{})
	if hasInstalledHooks {
		for _, name := range installedAgentNames {
			preSelectedSet[name] = struct{}{}
		}
	} else {
		for _, ag := range detected {
			if isBuiltInAgent(ag) {
				preSelectedSet[ag.Name()] = struct{}{}
			}
		}
	}

	options := hookAgentOptions(preSelectedSet)
	if len(options) == 0 {
		return nil, errors.New("no agents with hook support available")
	}

	// Collect available agent names for the selector
	availableNames := make([]string, 0, len(options))
	for _, opt := range options {
		availableNames = append(availableNames, opt.Value)
	}

	// selectFn overrides the prompt with a caller-supplied selection (--yes,
	// tests). When nil, show the real interactive multi-select. Routing both
	// through selectFn keeps a single selection step, so there is no "skip the
	// picker" path a lone detected agent can slip back into.
	if selectFn == nil {
		selectFn = func([]string) ([]string, error) {
			return promptAgentSelection(options)
		}
	}
	selectedAgentNames, err := selectFn(availableNames)
	if err != nil {
		return nil, err
	}
	if len(selectedAgentNames) == 0 {
		return nil, errors.New("no agents selected")
	}

	selectedAgents := make([]agent.Agent, 0, len(selectedAgentNames))
	for _, name := range selectedAgentNames {
		selectedAgent, err := agent.Get(types.AgentName(name))
		if err != nil {
			return nil, fmt.Errorf("failed to get selected agent %s: %w", name, err)
		}
		selectedAgents = append(selectedAgents, selectedAgent)
	}

	agentTypes := make([]string, 0, len(selectedAgents))
	for _, ag := range selectedAgents {
		agentTypes = append(agentTypes, string(ag.Type()))
	}
	fmt.Fprintf(w, "  Selected agents: %s\n", strings.Join(agentTypes, ", "))
	return selectedAgents, nil
}

func isBuiltInAgent(ag agent.Agent) bool {
	return !external.IsExternal(ag)
}

// printAgentError writes an error message followed by available agents and usage.
func printAgentError(w io.Writer, message string) {
	agents := agent.List()
	fmt.Fprintf(w, "%s Available agents:\n", message)
	fmt.Fprintln(w)
	for _, a := range agents {
		suffix := ""
		if a == agent.DefaultAgentName {
			suffix = "    (default)"
		}
		fmt.Fprintf(w, "  %s%s\n", a, suffix)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage: entire enable --agent <agent-name>")
}

// printMissingAgentError writes a helpful error listing available agents.
func printMissingAgentError(w io.Writer) {
	printAgentError(w, "Missing agent name.")
}

// printWrongAgentError writes a helpful error when an unknown agent name is provided.
func printWrongAgentError(w io.Writer, name string) {
	if types.AgentName(name) == retiredGeminiAgentName && !retiredGeminiNameClaimed() {
		printAgentError(w, "Gemini CLI is no longer supported.")
		return
	}
	printAgentError(w, fmt.Sprintf("Unknown agent %q.", name))
}

// setupAgentHooksNonInteractive sets up hooks for a specific agent non-interactively.
// If strategyName is provided, it sets the strategy; otherwise uses default.
func setupAgentHooksNonInteractive(ctx context.Context, w io.Writer, ag agent.Agent, opts EnableOptions) error {
	// Capture first-run status before setupEntireDirectory/saveEnabledState make
	// IsSetUpAny report true, so the import offer fires only on first enable.
	firstRun := !settings.IsSetUpAny(ctx)
	opts.snapshotCleanConfig(ctx)

	agentName := ag.Name()
	// Check if agent supports hooks
	if _, ok := agent.AsHookSupport(ag); !ok {
		return fmt.Errorf("agent %s does not support hooks", agentName)
	}

	// Checked before any hook is installed, so a refused target changes
	// nothing. The result is discarded: the file is read again for the save,
	// after the install.
	targetFile, configDisplay := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	if _, err := loadEnableTarget(ctx, targetFile, configDisplay); err != nil {
		return err
	}

	fmt.Fprintf(w, "  Agent: %s\n", ag.Type())

	// Install agent hooks (agent hooks don't depend on settings). The install
	// reports whether it also pruned stale Entire hooks, so the message below
	// does not call a changed config "already installed".
	installedHooks, prunedStaleHooks, err := installAgentHooks(ctx, ag, opts.ForceHooks)
	if err != nil {
		return fmt.Errorf("failed to setup %s hooks: %w", agentName, err)
	}
	warnCodexHooksAfterSetup(ctx, w, ag)
	if err := setupOptionalSearchSkill(ctx, w, ag, opts); err != nil {
		return err
	}
	if err := setupOptionalAgentHelpSkill(ctx, w, ag, opts); err != nil {
		return err
	}

	// Setup .entire directory
	if _, err := setupEntireDirectory(ctx); err != nil {
		return fmt.Errorf("failed to setup .entire directory: %w", err)
	}

	// Loaded from the target file only, never the merged view (see
	// setEnabledFlag for why: writing the merged struct back into a single
	// scope leaks the other scope's fields into it), and only now, so an
	// edit made to the file while the agent's hook installer ran is kept.
	// The local var is named targetSettings so it does not shadow the
	// settings package for the rest of the function.
	targetSettings, err := loadEnableTarget(ctx, targetFile, configDisplay)
	if err != nil {
		return err
	}
	targetSettings.Enabled = true
	if opts.AbsoluteGitHookPath {
		targetSettings.AbsoluteGitHookPath = true
	}

	opts.applyStrategyOptions(targetSettings)

	// Checkpoint storage backend: an explicit --checkpoint-backend wins;
	// otherwise the same choice as the interactive path (runEnableInteractive).
	opts.CheckpointBackend = enableCheckpointBackend(ctx, opts.CheckpointBackend, firstRun)
	if err := applyCheckpointBackendFlag(targetSettings, opts.CheckpointBackend); err != nil {
		return err
	}

	// This path never asks, and --yes records no consent here, so assumeYes
	// is always false. It often runs on a repository that is already
	// enabled, where consent in the committed file would opt in teammates
	// who have not answered, and in the local file it would outrank every
	// later opt-out written anywhere else. The interactive enable differs:
	// its --yes still records consent in the file a first enable creates. A
	// question nothing settles stays open: the key is not written, which
	// leaves telemetry off (see IsTelemetryEnabled).
	telemetrySettled := settleTelemetryWithoutAsking(targetSettings, opts.Telemetry, telemetryAnswered(ctx, targetSettings, false), false)

	if err := saveEnabledState(ctx, targetSettings, targetFile == EntireSettingsFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}
	if !telemetrySettled && opts.Yes {
		printTelemetryNotAsked(w)
	}
	if err := opts.checkpointRemoteChoice.persist(ctx); err != nil {
		return err
	}

	// Auto-enable external_agents if the agent is external. A separate write,
	// after the one above and never onto targetSettings, because the loader
	// honors the grant only from the local file and this target may be the
	// project one. See enableExternalAgentsLocally.
	if external.IsExternal(ag) {
		grant, err := enableExternalAgentsLocally(ctx)
		if err != nil {
			return err
		}
		warnIneffectiveExternalAgentsGrant(w, grant)
	}

	// Hook installation decisions need the merged view across both settings
	// files, not just the single scope we wrote to above: absolute_git_hook_path
	// may be set only in settings.local.json while this enable resolves to
	// settings.json (or vice versa). Using the target-scoped struct here would
	// silently drop that override when regenerating the git hook script. This
	// mirrors runEnableInteractive, which uses the merged view for the same
	// field; only the *write* path (saveEnabledState above) stays scoped to the
	// target file (see setEnabledFlag for why).
	mergedSettings, err := LoadEntireSettings(ctx)
	if err != nil {
		logging.Warn(ctx, "could not load merged settings for hook installation; proceeding with target-scoped settings only, so a local override (absolute_git_hook_path) may not be applied to the generated git hook", "error", err)
		mergedSettings = targetSettings
	}
	hookAbsoluteGitHookPath := mergedSettings.AbsoluteGitHookPath || opts.AbsoluteGitHookPath

	if _, err := strategy.InstallGitHook(ctx, true, hookAbsoluteGitHookPath); err != nil {
		return fmt.Errorf("failed to install git hooks: %w", err)
	}
	strategy.CheckAndWarnHookManagers(ctx, w, hookAbsoluteGitHookPath)

	switch {
	case installedHooks == 0 && prunedStaleHooks:
		reportPrunedStaleHooks(w, ag)
	case installedHooks == 0:
		fmt.Fprintf(w, "  Hooks for %s already installed\n", ag.Description())
	case prunedStaleHooks:
		fmt.Fprintf(w, "  Installed %d hooks for %s and updated outdated ones\n", installedHooks, ag.Description())
	default:
		fmt.Fprintf(w, "  Installed %d hooks for %s\n", installedHooks, ag.Description())
	}
	fmt.Fprintln(w, "  ✓ Configured project")
	fmt.Fprintf(w, "    %s\n", configDisplay)

	if _, err := maybePromptVercelDeploymentDisable(ctx, w, targetFile, nil); err != nil {
		return err
	}

	// Explicit, user-initiated setup: allow EnsurePrimaryRef to fetch a
	// missing primary metadata ref from a configured checkpoint_remote
	// (bootstrapPrimaryFromCheckpointRemote is otherwise a no-op — see
	// strategy.WithCheckpointRemoteBootstrap).
	if err := strategy.EnsureSetup(strategy.WithCheckpointRemoteBootstrap(ctx)); err != nil {
		return fmt.Errorf("failed to setup strategy: %w", err)
	}

	// Offer to import pre-existing history for the just-configured agent.
	// First-run only; best-effort (never fails enable).
	maybeOfferSessionImport(ctx, w, []agent.Agent{ag}, opts, firstRun)

	if opts.SuppressDoneMessage {
		// Bootstrap finalize will print its own completion summary.
		return nil
	}

	fmt.Fprintln(w, "\nReady.")

	return offerCommitConfig(ctx, w, opts)
}

// validateSetupFlags checks that --local and --project flags are not both specified.
func validateSetupFlags(useLocal, useProject bool) error {
	if useLocal && useProject {
		return errors.New("cannot specify both --project and --local")
	}
	return nil
}

// determineSettingsTarget decides whether to write to settings.local.json based on:
// - Whether settings.json already exists
// - The --local and --project flags
// Returns (useLocal, showNotification).
func determineSettingsTarget(ctx context.Context, useLocal, useProject bool) (bool, bool) {
	// Explicit --local flag always uses local settings
	if useLocal {
		return true, false
	}

	// Explicit --project flag always uses project settings
	if useProject {
		return false, false
	}

	// No flags specified - check if settings file exists
	if settings.IsSetUp(ctx) {
		// Settings file exists - auto-redirect to local with notification
		return true, true
	}

	// Settings file doesn't exist - create it
	return false, false
}

// setupEntireDirectory creates the .entire directory and gitignore.
// Returns true if the directory was created, false if it already existed.
func setupEntireDirectory(ctx context.Context) (bool, error) { //nolint:unparam // already present in codebase
	// Determine whether creation is needed without creating on the read path.
	_, readErr := entiredir.OpenForRead(ctx)
	created := errors.Is(readErr, fs.ErrNotExist)
	if readErr != nil && !created {
		return false, fmt.Errorf("failed to inspect .entire directory: %w", readErr)
	}

	// Open performs creation through the worktree root, so .entire itself is a
	// checked child of the trusted anchor rather than an absolute path followed
	// before os.Root takes effect.
	if _, err := entiredir.Open(ctx); err != nil {
		return false, fmt.Errorf("failed to create .entire directory: %w", err)
	}

	// Create/update .gitignore with all required entries
	if err := strategy.EnsureEntireGitignore(ctx); err != nil {
		return false, fmt.Errorf("failed to setup .gitignore: %w", err)
	}

	return created, nil
}

func newCurlBashPostInstallCmd() *cobra.Command {
	var installerPathDir string
	cmd := &cobra.Command{
		Use:    "curl-bash-post-install",
		Short:  "Post-install tasks for curl|bash installer",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			w := cmd.OutOrStdout()
			if err := promptShellCompletion(w, installerPathDir); err != nil {
				fmt.Fprintf(w, "Note: Shell completion setup skipped: %v\n", err)
			}
			return nil
		},
	}
	// A flag rather than an environment variable: the installer probes for it
	// in --help, so a released binary that predates it is never asked to write
	// a completion line that runs before the user's PATH setup.
	cmd.Flags().StringVar(&installerPathDir, installerPathDirFlag, "",
		"Install directory not yet on PATH; completion runs entire from it")
	return cmd
}

// shellCompletionComment is the comment preceding the completion line
const shellCompletionComment = "# Entire CLI shell completion"

// errUnsupportedShell is returned when the user's shell is not supported for completion.
var errUnsupportedShell = errors.New("unsupported shell")

const (
	completionExecutable = "entire"
	installerPathDirFlag = "path-dir"
)

// shellCompletionTarget returns the rc file path and completion lines for the
// user's current shell. installerPathDir is the install directory when the
// installer found it missing from PATH, otherwise empty.
func shellCompletionTarget(installerPathDir string) (shellName, rcFile, completionLine string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", "", fmt.Errorf("cannot determine home directory: %w", err)
	}

	shell := os.Getenv("SHELL")

	completionCommand := completionExecutable
	if installerPathDir != "" {
		// The first shell startup can encounter the completion line before the
		// user-added PATH line. Keep their existing PATH and prepend the install
		// directory only for completion generation. This syntax works in Bash,
		// Zsh, and Fish.
		completionCommand = fmt.Sprintf("env PATH=%s:\"$PATH\" entire", quoteShellWord(installerPathDir))
	}

	switch {
	case strings.Contains(shell, "zsh"):
		return "Zsh",
			filepath.Join(home, ".zshrc"),
			fmt.Sprintf("autoload -Uz compinit && compinit && source <(%s completion zsh)", completionCommand),
			nil
	case strings.Contains(shell, "bash"):
		bashRC := filepath.Join(home, ".bashrc")
		if _, err := os.Stat(filepath.Join(home, ".bash_profile")); err == nil {
			bashRC = filepath.Join(home, ".bash_profile")
		}
		return "Bash",
			bashRC,
			fmt.Sprintf("source <(%s completion bash)", completionCommand),
			nil
	case strings.Contains(shell, "fish"):
		configHome := os.Getenv("XDG_CONFIG_HOME")
		if configHome == "" {
			configHome = filepath.Join(home, ".config")
		}
		return "Fish",
			filepath.Join(configHome, "fish", "config.fish"),
			completionCommand + " completion fish | source",
			nil
	default:
		return "", "", "", errUnsupportedShell
	}
}

// quoteShellWord returns a single shell word that is safe in Bash, Zsh, and Fish.
// Escape backslashes outside single quotes: Fish interprets pairs inside them,
// whereas POSIX shells preserve them literally.
func quoteShellWord(value string) string {
	return "'" + strings.NewReplacer(`\`, `'\\'`, "'", `'\''`).Replace(value) + "'"
}

// promptShellCompletion offers to add shell completion to the user's rc file.
// Only prompts if completion is not already configured.
func promptShellCompletion(w io.Writer, installerPathDir string) error {
	shellName, rcFile, completionLine, err := shellCompletionTarget(installerPathDir)
	if err != nil {
		if errors.Is(err, errUnsupportedShell) {
			fmt.Fprintf(w, "Note: Shell completion not available for your shell. Supported: zsh, bash, fish.\n")
			return nil
		}
		return fmt.Errorf("shell completion: %w", err)
	}

	if isCompletionConfigured(rcFile) {
		fmt.Fprintf(w, "✓ Shell completion already configured in %s\n", rcFile)
		return nil
	}

	var selected string
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title(fmt.Sprintf("Enable shell completion? (detected: %s)", shellName)).
				Options(
					huh.NewOption("Yes", "yes"),
					huh.NewOption("No", "no"),
				).
				Value(&selected),
		),
	)

	if err := form.Run(); err != nil {
		//nolint:nilerr // User cancelled - not a fatal error, just skip
		return nil
	}

	if selected != "yes" {
		return nil
	}

	if err := appendShellCompletion(rcFile, completionLine); err != nil {
		return fmt.Errorf("failed to update %s: %w", rcFile, err)
	}

	fmt.Fprintf(w, "✓ Shell completion added to %s\n", rcFile)
	printShellCompletionActivation(w, installerPathDir)
	return nil
}

func printShellCompletionActivation(w io.Writer, installerPathDir string) {
	if installerPathDir != "" {
		fmt.Fprintln(w, "  Complete the installer's PATH setup.")
	}
	fmt.Fprintln(w, "  Restart your shell to activate shell completion.")
}

// isCompletionConfigured checks if shell completion is already in the rc file.
func isCompletionConfigured(rcFile string) bool {
	//nolint:gosec // G304: rcFile is constructed from home dir + known filename, not user input
	content, err := os.ReadFile(rcFile)
	if err != nil {
		return false // File doesn't exist or can't read, treat as not configured
	}
	return strings.Contains(string(content), "entire completion")
}

// appendShellCompletion adds the completion line to the rc file.
func appendShellCompletion(rcFile, completionLine string) (err error) {
	if err := os.MkdirAll(filepath.Dir(rcFile), 0o700); err != nil {
		return fmt.Errorf("creating directory: %w", err)
	}
	//nolint:gosec // G302: Shell rc files need 0644 for user readability
	f, err := os.OpenFile(rcFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("opening file: %w", err)
	}
	// Close reports a failed flush on a writable handle, so discarding it would
	// drop the append while this function returned nil — the caller then tells
	// the user completion is installed when the rc file never received the line.
	// A write error already in flight is the more specific one, so it wins.
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing file: %w", cerr)
		}
	}()

	if _, err := f.WriteString("\n" + shellCompletionComment + "\n" + completionLine + "\n"); err != nil {
		return fmt.Errorf("writing completion: %w", err)
	}
	return nil
}

// promptTelemetryConsent asks the user if they want to enable telemetry,
// unless settings already holds an answer. It modifies settings.Telemetry
// based on the user's choice or flags. The caller is responsible for saving
// settings.
func promptTelemetryConsent(settings *EntireSettings, telemetryFlag bool) error {
	return decideTelemetry(settings, telemetryFlag, settings.Telemetry != nil, false)
}

// decideTelemetry settles settings.Telemetry for the paths that ask: the
// interactive enable and promptTelemetryConsent. It asks only when
// settleTelemetryWithoutAsking leaves the question open.
func decideTelemetry(settings *EntireSettings, telemetryFlag, answered, assumeYes bool) error {
	if settleTelemetryWithoutAsking(settings, telemetryFlag, answered, assumeYes) {
		return nil
	}

	consent := true // Default to Yes
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title("Help improve Entire CLI?").
				Description("Share anonymous usage data. No code or personal info collected.").
				Affirmative("Yes").
				Negative("No").
				Value(&consent),
		),
	)

	if err := form.Run(); err != nil {
		return fmt.Errorf("telemetry prompt: %w", err)
	}

	settings.Telemetry = &consent
	return nil
}

// settleTelemetryWithoutAsking applies, in one order, the telemetry rules
// that need no prompt, and reports whether they settled the question.
// --telemetry=false always writes an opt-out. An answer already given
// (answered) is kept, wherever it lives. ENTIRE_TELEMETRY_OPTOUT answers
// only an open question, so it never overrides an answer from another layer.
// assumeYes records consent; it changes nothing else. Only the interactive
// enable passes its --yes as assumeYes; the --agent path always passes false.
// Otherwise the question is open and settings is left as it was:
// decideTelemetry then asks, and the --agent path, which cannot ask, writes
// nothing.
func settleTelemetryWithoutAsking(settings *EntireSettings, telemetryFlag, answered, assumeYes bool) bool {
	switch {
	case !telemetryFlag:
		f := false
		settings.Telemetry = &f
	case answered:
	case os.Getenv("ENTIRE_TELEMETRY_OPTOUT") != "":
		f := false
		settings.Telemetry = &f
	case assumeYes:
		t := true
		settings.Telemetry = &t
	default:
		return false
	}
	return true
}

// telemetryWillAsk reports whether an open question reaches a person in
// decideTelemetry: none of settleTelemetryWithoutAsking's rules for an open
// question settles it first. The two must change together.
func telemetryWillAsk(telemetryFlag, assumeYes bool) bool {
	return telemetryFlag && !assumeYes && os.Getenv("ENTIRE_TELEMETRY_OPTOUT") == ""
}

// worktreeFileName reports the name to read a working-tree file by, following a
// symlink whose target stays inside the worktree and refusing one that leaves
// it. An empty name means the file is not there — a separate bool would be the
// same fact twice, which is what the callers below test.
//
// The two-step exists because os.Root refuses an ABSOLUTE symlink target
// unconditionally — including one resolving inside the root — with an error that
// is not os.ErrNotExist. A repo pointing vercel.json at a monorepo's shared
// config with an absolute link would therefore be reported as unreadable and
// skipped, dropping the feature for a setup that worked before the anchor went
// in. Resolving and re-checking containment is what actually delivers "follow a
// link that stays inside, refuse one that leaves"; the retried read still goes
// through the root at a worktree-relative name.
//
// Only for files that are the USER's. Entire's own trees refuse a link either
// way and must keep using the root directly.
func worktreeFileName(worktreeRoot string, root *os.Root, name string) (string, error) {
	_, err := root.Stat(name)
	if err == nil {
		return name, nil
	}
	if os.IsNotExist(err) {
		return "", nil
	}

	resolved, resolveErr := worktreedir.NameFollowingLinks(worktreeRoot, name)
	switch {
	case errors.Is(resolveErr, os.ErrNotExist):
		// A dangling link reads as absent, which is what os.Stat gave before.
		return "", nil
	case resolveErr != nil:
		// The root's refusal stays the wrapped cause: that is the condition the
		// user has to act on ("path escapes from parent"), while resolveErr only
		// says the fallback did not apply. It is still worth carrying, since a
		// resolve that failed for its own reason — a permission denied part-way
		// down the link chain — is otherwise invisible.
		return "", fmt.Errorf("check %s: %w (resolving the link: %w)", name, err, resolveErr)
	}
	// EvalSymlinks stats every component, so a successful resolve already proved
	// the target is there. This re-stat only closes the window between the two,
	// and a failure in it is a race rather than a state worth reading as absent.
	if _, err := root.Stat(resolved); err != nil {
		return "", fmt.Errorf("check %s: %w", resolved, err)
	}
	return resolved, nil
}

// loadVercelConfigIfPresent reads the config only when there is one to read.
// The project can be detected from `.vercel` or `vercel.ts` with no vercel.json
// beside them, and an empty name is that case rather than a path to try.
func loadVercelConfigIfPresent(root *os.Root, name string) (map[string]any, bool, error) {
	if name == "" {
		return nil, false, nil
	}
	return vercelconfig.LoadIn(root, name) //nolint:wrapcheck // the caller only tests for nil
}

func maybePromptVercelDeploymentDisable(ctx context.Context, w io.Writer, targetFile string, promptFn func() (bool, error)) (bool, error) {
	repoRoot, rootErr := paths.WorktreeRoot(ctx)
	if rootErr != nil {
		// Outside a repository there is no Vercel project to ask about.
		return false, nil //nolint:nilerr // enable goes on without the prompt
	}

	// Through the worktree's root: these are working-tree files, so they
	// arrive by clone, and a joined path handed to os.Stat/os.ReadFile
	// resolves wherever a checked-in symlink points. In-repo links are
	// still followed, which is what a monorepo's shared vercel.json needs —
	// see worktreeFileName for why the root alone does not give that.
	worktree, err := worktreedir.OpenAt(repoRoot)
	if err != nil {
		fmt.Fprintf(w, "Note: Skipping Vercel deployment update: could not open the worktree: %v\n", err)
		return false, nil
	}

	vercelJSONName, hasVercelProject := detectVercelProject(w, repoRoot, worktree)
	if !hasVercelProject {
		return false, nil
	}

	configDisplay := configDisplayProject
	if targetFile == settings.EntireSettingsLocalFile {
		configDisplay = configDisplayLocal
	}

	targetSettingsPath := filepath.Join(repoRoot, targetFile)
	targetSettings, err := settings.LoadFromFile(targetSettingsPath)
	if err != nil {
		return false, fmt.Errorf("load settings: %w", err)
	}
	if targetSettings.Vercel {
		return false, nil
	}
	// An answer in effect from another layer, such as the local file, is
	// not asked again; only the write stays scoped to the target.
	merged, loadErr := settings.Load(ctx)
	if loadErr != nil {
		logging.Warn(ctx, "could not read the merged settings to check for a Vercel answer; asking", "error", loadErr)
	} else if merged.Vercel {
		return false, nil
	}

	if config, alreadyDisabled, loadErr := loadVercelConfigIfPresent(worktree, vercelJSONName); loadErr == nil &&
		config != nil && alreadyDisabled {
		targetSettings.Vercel = true
		if err := settings.SaveOptionsToFile(ctx, targetSettings, targetFile); err != nil {
			return false, fmt.Errorf("save settings: %w", err)
		}
		fmt.Fprintf(w, "✓ Updated %s to manage Vercel deployment blocking on `%s`\n", configDisplay, vercelconfig.BranchPattern)
		return true, nil
	}

	if promptFn == nil {
		if !interactive.CanPromptInteractively() {
			fmt.Fprintf(w, "Note: Vercel detected. Run `entire configure` interactively to disable deployments for `%s` branches.\n", vercelconfig.BranchPattern)
			return false, nil
		}
		promptFn = promptVercelDeploymentDisable
	}

	disableDeployments, err := promptFn()
	if err != nil {
		return false, fmt.Errorf("vercel prompt: %w", err)
	}
	if !disableDeployments {
		return false, nil
	}

	targetSettings.Vercel = true
	if err := settings.SaveOptionsToFile(ctx, targetSettings, targetFile); err != nil {
		return false, fmt.Errorf("save settings: %w", err)
	}

	fmt.Fprintf(w, "✓ Updated %s to block Vercel deploys of Entire metadata branch\n", configDisplay)
	return true, nil
}

// detectVercelProject reports the name vercel.json is checked in under, empty
// when there is none, and whether the worktree holds a Vercel project at all:
// a vercel.json, a .vercel directory or a vercel.ts. A check that fails is
// noted on w and counts as no project, so enable goes on without the prompt.
func detectVercelProject(w io.Writer, repoRoot string, worktree *os.Root) (vercelJSONName string, found bool) {
	vercelJSONName, err := worktreeFileName(repoRoot, worktree, vercelconfig.FileName)
	if err != nil {
		fmt.Fprintf(w, "Note: Skipping Vercel deployment update: could not check %s: %v\n", vercelconfig.FileName, err)
		return "", false
	}
	if vercelJSONName != "" {
		return vercelJSONName, true
	}
	for _, name := range []string{".vercel", "vercel.ts"} {
		marker, statErr := worktreeFileName(repoRoot, worktree, name)
		if statErr != nil {
			fmt.Fprintf(w, "Note: Skipping Vercel deployment update: could not check %s: %v\n", name, statErr)
			return "", false
		}
		if marker != "" {
			return "", true
		}
	}
	return "", false
}

func promptVercelDeploymentDisable() (bool, error) {
	disableDeployments := true
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title("Disable Vercel deployments for Entire metadata branch?").
				Description("This automatically creates a vercel.json in the Entire metadata branch.").
				Affirmative("Yes").
				Negative("No").
				Value(&disableDeployments),
		),
	)

	if err := form.Run(); err != nil {
		return false, fmt.Errorf("run vercel deployment disable form: %w", err)
	}

	return disableDeployments, nil
}

// runUninstall completely removes Entire from the repository. Every removal
// step is held to the same bar: any failure - built-in agent, external
// plugin, git hooks, session state, .entire/, shadow branches - fails the
// command with a non-zero exit and a closing verdict that the uninstall did
// not complete.
func runUninstall(ctx context.Context, w, errW io.Writer, force bool) error {
	// Check if we're in a git repository
	repoRoot, rootErr := paths.WorktreeRoot(ctx)
	if rootErr != nil {
		fmt.Fprintln(errW, "Not a git repository. Nothing to uninstall.")
		return NewSilentError(errors.New("not a git repository"))
	}

	// Uninstall reaches an agent only through the registry, and an external
	// agent's hooks can only be removed by calling back into its plugin. Without
	// discovery the plugin is invisible here: it is absent from the confirmation
	// summary, and its UninstallHooks never runs, so its hooks survive an
	// uninstall that reports success.
	//
	// Always, not gated: the external_agents setting that gates discovery lives
	// in .entire/, which this very command deletes. After a partial uninstall —
	// plugin hooks left behind, .entire/ gone — a gated re-run could never see
	// the plugin again, making the uninstall unrepeatable. Ungated discovery
	// keeps every removal step isolated from the others, at the accepted cost of
	// executing entire-agent-* binaries on $PATH even in repos that never
	// enabled them.
	external.DiscoverAndRegisterAlways(ctx)

	// Gather counts for display
	sessionStateCount := countSessionStates(ctx)
	shadowBranchCount := countShadowBranches(ctx)
	// AnyGitHookInstalled, not IsGitHookInstalled: a hook left by an older
	// version is stale but still ours, and uninstall must still offer to remove
	// it rather than reporting that Entire is not installed here.
	gitHooksInstalled := strategy.AnyGitHookInstalled(ctx)
	// One sweep, threaded onwards: each external plugin costs a subprocess to ask,
	// and the removal below must act on exactly what the summary showed.
	agHookState := getAgentHookState(ctx)
	devinGuard := devinCaptureGuard(ctx, agHookState)
	// Separate from the sweep above: Gemini CLI is no longer a registered
	// agent, but the hooks its support installed can outlive everything else
	// (a partial uninstall that already removed .entire/, say).
	geminiHooks, geminiHooksErr := retiredGeminiHooksInstalled(repoRoot)
	entireDirExists := checkEntireDirExists(ctx)

	p := newUninstallPrinter(w, errW)

	// Check if there's anything to uninstall. Any unchecked agent blocks the
	// "not installed" claim: its hooks may or may not be on disk, which is not
	// the same as cleanly reporting none — fall through so the removal below
	// reports it with its remedy, and the run exits non-zero rather than
	// asserting an absence it could not verify. The retired Gemini hooks get
	// the same treatment when their config could not be read.
	if !entireDirExists && !gitHooksInstalled && sessionStateCount == 0 &&
		shadowBranchCount == 0 && len(agHookState.installed) == 0 && devinGuard == nil &&
		len(agHookState.unchecked) == 0 && !geminiHooks && geminiHooksErr == nil {
		fmt.Fprintln(w, "Entire is not installed in this repository.")
		return nil
	}

	// Show confirmation prompt unless --force
	if !force {
		confirmed, err := confirmUninstall(p, uninstallSummary{
			entireDirExists:   entireDirExists,
			gitHooksInstalled: gitHooksInstalled,
			sessionStateCount: sessionStateCount,
			shadowBranchCount: shadowBranchCount,
			hookState:         agHookState,
			devinCaptureOnly:  devinGuard != nil,
			geminiHooks:       geminiHooks,
			geminiHooksErr:    geminiHooksErr,
			userTierExclusion: userTierKeepsRepoOn(ctx),
		})
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Fprintln(w, "Uninstall cancelled.")
			return nil
		}
	}

	p.blank()

	// Each step is the expert on its own section: it prints its own report —
	// successes to stdout, warnings to stderr via the printer — handles its
	// errors, and returns only whether it succeeded. ok is the single fact
	// tracked across the run; the steps are otherwise isolated from each other.
	ok := excludeFromUserTier(ctx, p)
	ok = uninstallAgentHooks(ctx, p, repoRoot, agHookState) && ok
	if devinGuard != nil {
		ok = checkDevinCapture(ctx, p, repoRoot, devinGuard) && ok
	}
	ok = uninstallRetiredGeminiHooks(p, repoRoot) && ok
	ok = uninstallGitHooks(ctx, p) && ok
	ok = uninstallSessionStates(ctx, p) && ok
	ok = uninstallEntireDir(ctx, p, entireDirExists) && ok
	ok = uninstallShadowBranches(ctx, p) && ok

	p.blank()
	if !ok {
		p.failureVerdict("Uninstall did not complete — see the warnings above.")
		return NewSilentError(errors.New("uninstall did not complete"))
	}
	p.successVerdict("Entire has been removed from this repository.")
	p.farewell()
	return nil
}

// excludeFromUserTier turns this repository off in the user settings file
// when that file would otherwise keep it on: with global enable on, or a
// `repos` entry enabling it, the user-level agent hooks would treat the
// repository as configured, reinstall its git hooks and resume recording.
func excludeFromUserTier(ctx context.Context, p *uninstallPrinter) bool {
	if !userTierKeepsRepoOn(ctx) {
		return true
	}
	keys, err := setRepoEnabledHere(ctx, false)
	if err != nil {
		p.warn("Could not turn Entire off for this repository in %s: %v", usersettings.Path(), err)
		return false
	}
	p.step("Turned Entire off for %s (repos in %s)", describeRepoKeys(keys), usersettings.Path())
	return true
}

// userTierKeepsRepoOn reports whether the user settings file enables this
// repository, so uninstall must write an exclusion for it.
func userTierKeepsRepoOn(ctx context.Context) bool {
	if settings.UserTierEnablesEverywhere(ctx) {
		return true
	}
	// From the user settings file alone, so a broken repository settings
	// file cannot hide an entry or folder rule that keeps the repository on.
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		logging.Debug(ctx, "uninstall: cannot resolve the worktree root", slog.String("error", err.Error()))
		return false
	}
	return settings.UserTierRepoRule(ctx, root).UserTierTurnsOn()
}

// uninstallGitHooks removes Entire's git hooks and reports what it did.
// Failures render in the same shape as a failed agent-hook removal: a red ✗
// headline naming the step, with the reason nested beneath it.
func uninstallGitHooks(ctx context.Context, p *uninstallPrinter) bool {
	res, err := strategy.RemoveGitHookDetailed(ctx)
	if err != nil {
		p.stepFailed("Failed to remove git hooks")
		p.warnUnder("failed to remove git hooks: %v", err)
		return false
	}
	if res.Removed > 0 {
		p.step("Removed git hooks (%d)", res.Removed)
	} else {
		p.noop("No git hooks to remove")
	}
	for _, hook := range res.Restored {
		p.step("Restored your original %s hook", hook)
	}
	if len(res.Older) > 0 {
		p.warn("Older copies of your hooks were left in place and do not run: %s", strings.Join(res.Older, ", "))
	}
	return true
}

// uninstallSessionStates removes all session state files and reports what it did.
func uninstallSessionStates(ctx context.Context, p *uninstallPrinter) bool {
	statesRemoved, err := removeAllSessionStates(ctx)
	if err != nil {
		p.stepFailed("Failed to remove session states")
		p.warnUnder("failed to remove session states: %v", err)
		return false
	}
	if statesRemoved > 0 {
		p.step("Removed session states (%d)", statesRemoved)
	} else {
		p.noop("No session states to remove")
	}
	return true
}

// uninstallEntireDir removes .entire/ and reports what it did. Deleting it
// also deletes the external_agents discovery gate, which is why uninstall's
// discovery is ungated (DiscoverAndRegisterAlways): a re-run can still reach a
// plugin whose hooks were left behind, without this step depending on how the
// agent step went.
func uninstallEntireDir(ctx context.Context, p *uninstallPrinter, dirExists bool) bool {
	if err := removeEntireDirectory(ctx); err != nil {
		p.stepFailed("Failed to remove .entire directory")
		p.warnUnder("failed to remove .entire directory: %v", err)
		return false
	}
	if dirExists {
		p.step("Removed .entire directory")
	} else {
		p.noop("No .entire directory to remove")
	}
	return true
}

// uninstallShadowBranches removes the legacy shadow branches older versions
// left behind in the strict entire/<commit>-<worktree> form, exactly like
// `entire doctor --force`. The deletion is `git branch -D`, which
// force-deletes, so the bare entire/<hex> form is never deleted here: a user's
// own branch named like a short SHA under entire/ matches it. Bare-form
// branches are listed by name as kept, with a pointer to `entire clean --all`,
// which removes them behind its own confirmation. A strict-form branch git
// refuses to delete (checked out in a worktree) is reported and kept too.
// Neither fails the uninstall, and the deleted count is still shown.
func uninstallShadowBranches(ctx context.Context, p *uninstallPrinter) bool {
	deleted, kept, bare, err := removeAllShadowBranches(ctx)
	if err != nil {
		p.stepFailed("Failed to remove legacy shadow branches")
		p.warnUnder("failed to remove legacy shadow branches: %v", err)
		return false
	}
	switch {
	case deleted > 0:
		p.step("Removed %s", pluralCount(deleted, "legacy shadow branch", "legacy shadow branches"))
	case len(kept) == 0 && len(bare) == 0:
		p.noop("No legacy shadow branches to remove")
	}
	if len(kept) > 0 {
		p.warn("Kept %d legacy shadow branch(es) git refused to delete (checked out in a worktree?):", len(kept))
		for _, branch := range kept {
			p.warnDetail("%s", branch)
		}
	}
	if len(bare) > 0 {
		p.warn("Kept %s in the oldest entire/<commit> form; it may be yours (a branch named after a short SHA looks the same):", pluralCount(len(bare), "branch", "branches"))
		for _, branch := range bare {
			p.warnDetail("%s", branch)
		}
		p.warnDetail("Review with `entire clean --all --dry-run`; `entire clean --all` removes them after confirming.")
	}
	return true
}

// uninstallSummary is what runUninstall found to remove, carried to the
// confirmation prompt so the user approves exactly the scope that was detected.
type uninstallSummary struct {
	entireDirExists   bool
	gitHooksInstalled bool
	sessionStateCount int
	shadowBranchCount int
	hookState         agentHookState
	devinCaptureOnly  bool
	// geminiHooks reports Entire hooks left in .gemini/settings.json by removed
	// Gemini CLI support; geminiHooksErr is set when that file could not be
	// checked.
	geminiHooks    bool
	geminiHooksErr error
	// userTierExclusion reports that uninstall will write enabled: false to
	// this repository's `repos` entry in the user settings file.
	userTierExclusion bool
}

// confirmUninstall prints the removal summary and asks the user to confirm.
// It returns false when the user declined, and an error when the confirmation
// could not be asked at all.
func confirmUninstall(p *uninstallPrinter, summary uninstallSummary) (bool, error) {
	p.blank()
	p.plain("This will completely remove Entire from this repository:")
	p.blank()
	rows := make([]explainRow, 0, 8)
	if len(summary.hookState.installed) > 0 {
		rows = append(rows, explainRow{Label: "agent hooks", Value: strings.Join(agentDisplayNames(summary.hookState.installed), ", ")})
	}
	if summary.devinCaptureOnly {
		rows = append(rows, explainRow{Label: "Devin capture data", Value: "remove captures if all work is saved"})
	}
	// Its own row, not folded into the one above: that row asserts hooks are
	// installed, which for these plugins is exactly what we could not find out.
	if len(summary.hookState.unchecked) > 0 {
		rows = append(rows, explainRow{Label: "unchecked", Value: strings.Join(agentDisplayNames(summary.hookState.uncheckedNames()), ", ") + " (could not be checked)"})
	}
	switch {
	case summary.geminiHooksErr != nil:
		rows = append(rows, explainRow{Label: "retired hooks", Value: "Gemini CLI (could not be checked)"})
	case summary.geminiHooks:
		rows = append(rows, explainRow{Label: "retired hooks", Value: "Gemini CLI"})
	}
	if summary.gitHooksInstalled {
		rows = append(rows, explainRow{Label: "git hooks", Value: "prepare-commit-msg, commit-msg, post-commit, post-rewrite, pre-push"})
	}
	if summary.sessionStateCount > 0 {
		rows = append(rows, explainRow{Label: "session states", Value: strconv.Itoa(summary.sessionStateCount)})
	}
	if summary.shadowBranchCount > 0 {
		rows = append(rows, explainRow{Label: "legacy shadow branches", Value: strconv.Itoa(summary.shadowBranchCount)})
	}
	if summary.entireDirExists {
		rows = append(rows, explainRow{Label: ".entire/", Value: "settings, logs, metadata"})
	}
	if summary.userTierExclusion {
		rows = append(rows, explainRow{Label: "user settings", Value: "turn Entire off in " + usersettings.Path() + " for every clone and worktree of this repository"})
	}
	fmt.Fprint(p.w, p.out.metadataRows(rows))
	p.blank()

	// Without this guard the confirm below reaches huh, whose bubbletea
	// program opens /dev/tty directly. A caller with no terminal gets a
	// bubbletea internal error instead of the flag that unblocks them, and a
	// `go test` run that happens to have a controlling terminal blocks on a
	// rendered prompt.
	if !interactive.CanPromptInteractively() {
		fmt.Fprintln(p.errW, "No terminal available to confirm the uninstall. Re-run with --force to uninstall non-interactively.")
		return false, NewSilentError(errors.New("uninstall confirmation requires a terminal"))
	}

	var confirmed bool
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title("Are you sure you want to uninstall Entire?").
				Affirmative("Yes, uninstall").
				Negative("Cancel").
				Value(&confirmed),
		),
	)

	if err := form.Run(); err != nil {
		return false, fmt.Errorf("confirmation cancelled: %w", err)
	}
	return confirmed, nil
}

// countSessionStates returns the number of active session state files.
func countSessionStates(ctx context.Context) int {
	store, err := session.NewStateStore(ctx)
	if err != nil {
		return 0
	}
	states, err := store.List(ctx)
	if err != nil {
		return 0
	}
	return len(states)
}

// countShadowBranches returns the number of legacy shadow branches older CLI
// versions left behind that uninstall deletes: the strict
// entire/<commit>-<worktree> form only (see uninstallShadowBranches).
func countShadowBranches(ctx context.Context) int {
	branches, err := strategy.ListRemovableLegacyShadowBranches(ctx)
	if err != nil {
		return 0
	}
	return len(branches)
}

// checkEntireDirExists checks if the .entire directory exists.
func checkEntireDirExists(ctx context.Context) bool {
	_, err := entiredir.OpenForRead(ctx)
	return err == nil
}

// pluginUninstallCommand returns the command line a user can run by hand to
// remove an external plugin's hooks.
//
// The protocol promises every subcommand ENTIRE_REPO_ROOT,
// ENTIRE_PROTOCOL_VERSION and a repo-root working directory
// (docs/architecture/external-agent-protocol.md), so a plugin is entitled to
// rely on them. Printing the bare binary hands the user a command a conforming
// plugin can reject.
func pluginUninstallCommand(repoRoot string, name types.AgentName) string {
	return pluginUninstallCommandFor(runtime.GOOS, repoRoot, name)
}

// pluginUninstallCommandFor is pluginUninstallCommand with the OS injected, so
// tests can pin both shapes from any platform.
//
// The line must be pasteable into the shell the user actually has: the POSIX
// `cd x && VAR=y bin` form is a syntax error in PowerShell and sets no
// environment in cmd.exe, so on Windows it would hand the user a recovery
// command that cannot run — and this command is printed precisely when it is
// the user's last chance to act. PowerShell is the shape to print there: it is
// the default shell on modern Windows, and a cmd.exe user can still read the
// intent off it, while the reverse (cmd.exe's `set VAR=y & bin`) leaks trailing
// spaces into values and is wrong in PowerShell too.
func pluginUninstallCommandFor(goos, repoRoot string, name types.AgentName) string {
	if goos == "windows" {
		root := powerShellQuote(repoRoot)
		return fmt.Sprintf("cd %s; $env:ENTIRE_REPO_ROOT = %s; $env:ENTIRE_PROTOCOL_VERSION = '%d'; entire-agent-%s uninstall-hooks",
			root, root, external.ProtocolVersion, name)
	}
	// Quoted because this is a line the user pastes into a shell, and a repo path
	// with a space in it is ordinary: unquoted, `cd /My Repo && ...` runs cd
	// against the wrong argument and the command silently does nothing useful.
	root := shellQuote(repoRoot)
	return fmt.Sprintf("cd %s && ENTIRE_REPO_ROOT=%s ENTIRE_PROTOCOL_VERSION=%d entire-agent-%s uninstall-hooks",
		root, root, external.ProtocolVersion, name)
}

// powerShellQuote wraps a string in PowerShell single quotes, where the only
// escape is doubling an embedded single quote. Single quotes, not double:
// PowerShell expands $ and ` inside double quotes, and a path is data.
func powerShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// uninstallAgentHooks removes hooks from the agents hookState reported as
// installed, and reports the unchecked ones. The sweep is reused rather than
// re-detected: for an external agent AreHooksInstalled is a subprocess, and it
// is also what the confirmation summary was built from, so this uninstalls
// exactly what the user was shown. An agent that cleanly reported no hooks is
// in neither set and is left alone.
//
// An unchecked agent is reported, never uninstalled blind — built-in included.
// A check that failed is not a licence to rewrite that agent's config: whatever
// broke the read (an unreadable or malformed file) is the same thing a removal
// would have to parse, and guessing at it risks destroying a config that is not
// ours. The warning says so, and the run exits non-zero.
//
// It prints its own report as it goes — removals to stdout, warnings to
// stderr — and owns its own success verdict: any problem fails the step,
// built-in (failed removal or uncheckable config, always Entire's own bug to
// surface) and external plugin alike. A failing run's natural retry is the
// uninstall itself (discovery is ungated, so a re-run reaches the plugin
// again), but the plugin binary itself may be what is broken, so the warning
// also hands out the exact plugin command — invoking it directly shows its
// output.
//
// Each removal runs under a live progress line naming the agent and whether
// it is external: an external plugin's uninstall-hooks is a subprocess with
// no bounded runtime, so a slow one must be attributable and visibly in
// progress rather than a silent hang.
func uninstallAgentHooks(ctx context.Context, p *uninstallPrinter, repoRoot string, hookState agentHookState) bool {
	if len(hookState.installed) == 0 && len(hookState.unchecked) == 0 {
		p.noop("No agent hooks to remove")
		return true
	}

	builtinProblem := false
	externalProblem := false
	for _, name := range hookState.installed {
		// A cancelled ctx (Ctrl-C) must stop the loop here, for the same two
		// reasons the detection sweep special-cases it (see getAgentHookState):
		// asking further agents to mutate state after the user said stop is not
		// ours to do, and a built-in that ignores ctx would still go ahead.
		if ctx.Err() != nil {
			return uninstallAgentHooksInterrupted(p)
		}
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		hs, ok := agent.AsHookSupport(ag)
		if !ok {
			continue
		}

		isExternal := external.IsExternal(ag)
		suffix := ""
		if isExternal {
			suffix = " (external agent)"
		}
		uninstallErr := p.runTimed(fmt.Sprintf("Removing %s hooks%s", agentDisplayName(name), suffix), func() error {
			return hs.UninstallHooks(ctx)
		})
		switch {
		case uninstallErr != nil && ctx.Err() != nil:
			// The removal died because *we* were cancelled (an external plugin's
			// subprocess is killed on ctx cancel), not because the agent failed.
			// Blaming it — with a recovery command asserting its hooks are still
			// installed — would charge our own Ctrl-C to third-party code.
			return uninstallAgentHooksInterrupted(p)
		case uninstallErr != nil && isExternal:
			externalProblem = true
			p.stepFailed("Failed to remove %s hooks%s", agentDisplayName(name), suffix)
			p.warnUnder("failed to remove agent hooks: %v", uninstallErr)
			// This run exits non-zero, so the natural retry is the uninstall
			// itself — but the plugin binary may be what is broken, so also hand
			// out the direct command, which shows the plugin's own output.
			p.warnUnderDetail("%s hooks are still installed. Re-run 'entire disable --uninstall' to retry, or remove them directly with:", agentDisplayName(name))
			p.warnUnderDetail("  %s", pluginUninstallCommand(repoRoot, name))
		case uninstallErr != nil:
			builtinProblem = true
			p.stepFailed("Failed to remove %s hooks", agentDisplayName(name))
			p.warnUnder("failed to remove agent hooks: %s: %v", agentDisplayName(name), uninstallErr)
		default:
			p.step("Removed %s hooks%s", agentDisplayName(name), suffix)
			warnCodexHooksStillDiscovered(ctx, p, ag)
		}
	}

	for _, u := range hookState.unchecked {
		if u.external {
			// "may": we never found out whether this plugin has hooks, and we did
			// not ask it to remove them — asking a plugin that cannot answer to
			// mutate state is not something to do on the user's behalf.
			externalProblem = true
			p.warn("could not check whether %s hooks are installed: %v", agentDisplayName(u.name), u.err)
			// Same two remedies as a failed removal: a re-run retries the probe
			// (discovery is ungated), and the direct command covers a plugin whose
			// binary is itself the broken part.
			p.warnDetail("%s hooks may still be installed. Re-run 'entire disable --uninstall' to retry, or remove them directly with:", agentDisplayName(u.name))
			p.warnDetail("  %s", pluginUninstallCommand(repoRoot, u.name))
		} else {
			builtinProblem = true
			p.warn("could not check whether %s hooks are installed - they may or may not remain: %v", agentDisplayName(u.name), u.err)
		}
	}

	return !builtinProblem && !externalProblem
}

func checkDevinCapture(ctx context.Context, p *uninstallPrinter, repoRoot string, guard agent.HookSupport) bool {
	if ctx.Err() != nil {
		return uninstallAgentHooksInterrupted(p)
	}
	err := p.runTimed("Checking Devin capture data", func() error { return guard.UninstallHooks(ctx) })
	if err != nil {
		if ctx.Err() != nil {
			return uninstallAgentHooksInterrupted(p)
		}
		p.stepFailed("Failed to check Devin capture data")
		p.warnUnder("%v", err)
		p.warnUnderDetail("Save any pending work before retrying 'entire disable --uninstall'. To retry the capture check directly, run")
		p.warnUnderDetail("  %s", pluginUninstallCommand(repoRoot, devinAgentName))
		return false
	}
	p.step("Checked Devin capture data")
	return true
}

// uninstallRetiredGeminiHooks removes the Entire hook entries that removed
// Gemini CLI support left in .gemini/settings.json. uninstallAgentHooks cannot:
// it walks registered agents, and Gemini CLI is no longer one. Silent when there
// is nothing to remove, so repositories that never used Gemini see no new line.
func uninstallRetiredGeminiHooks(p *uninstallPrinter, repoRoot string) bool {
	changed, err := removeRetiredGeminiHooks(repoRoot)
	if err != nil {
		p.stepFailed("Failed to remove retired Gemini CLI hooks")
		p.warnUnder("%v", err)
		p.warnUnderDetail("Delete the entries running 'entire hooks gemini ...' from %s by hand.", retiredGeminiHookConfigRelPath)
		return false
	}
	if changed {
		p.step("Removed retired Gemini CLI hooks")
	}
	return true
}

// uninstallAgentHooksInterrupted reports a user cancellation mid-removal and
// fails the step so the closing verdict says the uninstall did not complete.
// The unchecked-plugin warnings are deliberately skipped too: the user is
// quitting, and a re-run (uninstall is re-runnable by design) reports them
// again with their recovery commands.
// warnCodexHooksStillDiscovered is warnCodexHooksAfterRemoval on the uninstall
// report's printer: Codex may read its hooks from a checkout other than this
// worktree, and removing this worktree's file leaves those entries running. It
// qualifies a removal that otherwise succeeded, so it prints under that step
// and does not fail the run — the file it names is tracked, so only a commit
// can remove it.
func warnCodexHooksStillDiscovered(ctx context.Context, p *uninstallPrinter, ag agent.Agent) {
	if ag.Name() != agent.AgentNameCodex {
		return
	}
	diagnostics := codexagent.InspectHookDiagnosticsLightweight(ctx)
	if diagnostics.Discovered.State != codexagent.HookFileEntire {
		return
	}
	p.warnUnder("Codex still reads Entire hooks from: %s", diagnostics.Discovery.DiscoveredHooks.Path())
	p.warnUnderDetail(".codex/hooks.json is tracked — remove the Entire-managed entries there and commit the change.")
}

func uninstallAgentHooksInterrupted(p *uninstallPrinter) bool {
	p.warn("interrupted while removing agent hooks - run 'entire disable --uninstall' again to finish")
	return false
}

// removeAllSessionStates removes all session state files and the directory.
func removeAllSessionStates(ctx context.Context) (int, error) {
	store, err := session.NewStateStore(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to create state store: %w", err)
	}

	// Count states before removing
	states, err := store.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to list session states: %w", err)
	}
	count := len(states)

	// Remove the entire directory. Not re-wrapped: the caller's warning line
	// already leads with "failed to remove session states".
	if err := store.RemoveAll(); err != nil {
		return 0, err //nolint:wrapcheck // caller's warning line already names the step
	}

	// Sweep the per-session advisory lock files. These live alongside the
	// state directory rather than inside it (see strategy.stateLockPath) so
	// session-listing code doesn't have to filter them out. Best-effort:
	// failing here doesn't undo the state-file removal.
	if root, rootErr := gitdir.Open(ctx); rootErr == nil {
		_ = root.RemoveAll(strategy.SessionLockDirName) //nolint:errcheck // best-effort sweep; see the comment above
	}

	return count, nil
}

// removeEntireDirectory removes the .entire directory. The error is not
// wrapped: the caller's warning line already leads with "failed to remove
// .entire directory", and os.RemoveAll errors carry the op and path.
func removeEntireDirectory(ctx context.Context) error {
	worktreeRoot, err := paths.WorktreeRoot(ctx)
	switch {
	case err == nil:
	case errors.Is(err, paths.ErrNotARepository):
		// Uninstall is also supported in an uninitialized directory. Anchor that
		// case to the absolute cwd once; never hand a relative .entire path to an
		// os operation, where a later chdir could retarget it.
		//
		// The gate is the sentinel, exactly as entiredir.anchor gates its own
		// fallback, and NOT any WorktreeRoot failure. ErrNotARepository means git
		// ran and said there is no repository here. Everything else — git off
		// $PATH, dubious ownership, a cancelled context — means "we could not
		// find out", and this is the one caller where answering that with a
		// guess deletes the user's data in whatever directory the process
		// happens to be sitting in.
		worktreeRoot, err = os.Getwd() //nolint:forbidigo // no repository here; see above
		if err != nil {
			return fmt.Errorf("resolve current directory: %w", err)
		}
	default:
		return fmt.Errorf("resolve %s location: %w", paths.EntireDir, err)
	}
	// Drop any cached root before unlinking the directory it refers to. A root
	// that outlives its directory still accepts writes, and they land on an
	// unlinked inode nobody will ever read.
	entiredir.Reset()
	root, err := worktreedir.OpenAt(worktreeRoot)
	if err != nil {
		return err //nolint:wrapcheck // OpenAt names the directory it could not open
	}
	return root.RemoveAll(paths.EntireDir) //nolint:wrapcheck // caller names the directory; os error carries operation
}

// removeAllShadowBranches removes the strict entire/<commit>-<worktree>
// legacy shadow branches older CLI versions left behind, returning how many
// were deleted, which ones git refused to delete, and the bare entire/<hex>
// branches it leaves alone (see uninstallShadowBranches). Only a failure to
// list them is an error.
func removeAllShadowBranches(ctx context.Context) (deleted int, refused, bare []string, err error) {
	strict, err := strategy.ListRemovableLegacyShadowBranches(ctx)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("failed to list legacy shadow branches: %w", err)
	}
	all, err := strategy.ListLegacyShadowBranches(ctx)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("failed to list legacy shadow branches: %w", err)
	}
	removable := make(map[string]struct{}, len(strict))
	for _, branch := range strict {
		removable[branch] = struct{}{}
	}
	for _, branch := range all {
		if _, ok := removable[branch]; !ok {
			bare = append(bare, branch)
		}
	}
	if len(strict) == 0 {
		return 0, nil, bare, nil
	}
	deletedBranches, failed := strategy.DeleteLegacyShadowBranches(ctx, strict)
	return len(deletedBranches), failed, bare, nil
}

// checkPushPolicyFlag checks configure's --checkpoint-push-policy against this
// run's --checkpoint-backend. It returns "" when the flag was not given.
func checkPushPolicyFlag(cmd *cobra.Command, value string, opts EnableOptions) (settings.CheckpointPushPolicy, error) {
	if !cmd.Flags().Changed(flagCheckpointPushPolicy) {
		return "", nil
	}
	var backend string
	if hasCheckpointBackendFlag(cmd) {
		backend = opts.CheckpointBackend
	}
	return checkCheckpointPushPolicy(cmd.Context(), value, backend)
}

// checkCheckpointPushPolicy parses a --checkpoint-push-policy value. backend
// is this run's --checkpoint-backend, empty when not given.
//
// manual needs git-refs: git-branch delivery does not read the policy, and
// 'entire checkpoint push' cannot send its checkpoints.
func checkCheckpointPushPolicy(ctx context.Context, value, backend string) (settings.CheckpointPushPolicy, error) {
	policy, err := settings.ParseCheckpointPushPolicy(value)
	if err != nil {
		return "", err //nolint:wrapcheck // names the value and the accepted ones
	}
	if policy == settings.CheckpointPushPolicyManual {
		refs, err := primaryBackendIsRefsAfter(ctx, backend)
		if err != nil {
			return "", err
		}
		if !refs {
			// migrate-checkpoints refuses once git-refs is primary, so it has to
			// come before the switch.
			return "", errors.New("checkpoint push policy manual needs the git-refs checkpoint backend; " +
				"convert existing checkpoints with 'entire doctor migrate-checkpoints', " +
				"then switch with 'entire configure --checkpoint-backend git-refs --checkpoint-push-policy manual'")
		}
	}
	return policy, nil
}

// saveCheckpointPushPolicy saves the clone's checkpoint push policy. It is a
// clone preference, so --local and --project do not apply: every worktree
// shares one push queue.
func saveCheckpointPushPolicy(ctx context.Context, w io.Writer, policy settings.CheckpointPushPolicy) error {
	if err := settings.SaveCheckpointPushPolicy(ctx, policy); err != nil {
		return err //nolint:wrapcheck // already names what failed
	}
	switch policy {
	case settings.CheckpointPushPolicyManual:
		fmt.Fprintln(w, "✓ Checkpoint push policy: manual. git push no longer uploads checkpoints from this clone; upload them with 'entire checkpoint push --all'.")
	case settings.CheckpointPushPolicyAutomatic:
		fmt.Fprintln(w, "✓ Checkpoint push policy: automatic. Checkpoints upload when you git push.")
	}
	return nil
}

// namesSettingsFile reports an enable scoped to one settings file
// (--local or --project).
func (opts *EnableOptions) namesSettingsFile() bool {
	return opts.UseLocalSettings || opts.UseProjectSettings
}
