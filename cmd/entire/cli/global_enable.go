package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/review"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

// flagGlobal is `entire enable --global` / `entire disable --global`.
const flagGlobal = "global"

// `entire enable --global --org <host/org>` (repeatable) records only
// repositories in those orgs; `--all` records every repository again.
const (
	flagRecordOrg = "org"
	flagRecordAll = "all"
)

// runEnableGlobal turns Entire on in every repository: it sets
// `global_enable: true` in the user settings file and installs every in-use
// agent's user-level hooks now rather than on the next command. It does not
// set up the repository it runs in; the hooks do that the first time an agent
// runs there.
func runEnableGlobal(cmd *cobra.Command, yes bool, checkpointBackend string) error {
	if err := rejectFlagsWithGlobal(cmd, "yes", flagRecordOrg, flagRecordAll, flagCheckpointBackend); err != nil {
		return err
	}
	// Resolved before the disclosure so a bad value agrees to nothing.
	backendType := ""
	if cmd.Flags().Changed(flagCheckpointBackend) {
		typ, err := resolveCheckpointBackendType(checkpointBackend)
		if err != nil {
			cmd.SilenceUsage = true
			return err
		}
		backendType = typ
	}
	orgs, _ := cmd.Flags().GetStringSlice(flagRecordOrg) //nolint:errcheck // defined on this command
	setOrgs := cmd.Flags().Changed(flagRecordOrg)
	if setOrgs && cmd.Flags().Changed(flagRecordAll) {
		cmd.SilenceUsage = true
		return errors.New("--org and --all cannot be combined")
	}
	// Before global_enable is written: a bad org (`--org ""` included) must
	// not leave it on with a rule other than the one asked for.
	if setOrgs {
		if _, err := settings.ParseRecordOrgs(orgs); err != nil {
			cmd.SilenceUsage = true
			return fmt.Errorf("--org: %w", err)
		}
	}
	// Before the already-on short-circuit: an agent re-running it is answering
	// for the user just the same. Without a terminal --yes still works, for a
	// person's scripts.
	if caller := review.DetectAgentSession(); caller != "" {
		cmd.SilenceUsage = true
		return fmt.Errorf("refusing `entire enable --global` from %s: it records sessions and pushes checkpoints in every repository the user works in; ask the user to run it themselves", caller)
	}
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	// Before the disclosure: a file the write would refuse means nothing is
	// being agreed to.
	if err := userSettingsWritable(cmd); err != nil {
		return err
	}
	// Before the disclosure too: a binary global enable cannot pin means
	// nothing is being agreed to.
	binary, err := selectGlobalHookBinary(ctx)
	if err != nil {
		cmd.SilenceUsage = true
		return err
	}
	// Turning it on again adds nothing to agree to.
	alreadyOn := settings.UserTierEnablesEverywhere(ctx)
	var ruleErr error
	if !alreadyOn {
		confirmed, err := confirmGlobalEnable(cmd, yes, globalEnableDisclosure)
		if err != nil || !confirmed {
			return err
		}
		// On a first run the recording choice comes before global_enable is
		// written: with no rule saved yet, a cancelled choice would otherwise
		// record every repository.
		skipped, err := chooseRecordingRule(cmd, orgs, yes)
		if err != nil {
			return err
		}
		if skipped {
			fmt.Fprintln(cmd.ErrOrStderr(), "Global enable was not turned on.")
			return NewSilentError(errors.New("recording choice cancelled"))
		}
	}
	// The flag before the pin: a concurrent `entire disable --global` clears
	// the pin only while the flag is off, so a pin recorded after this write
	// survives it. A command in between may install hooks for the old pin;
	// the install below replaces them.
	// With --checkpoint-backend, the flag and the backend are one write, so a
	// backend that cannot be recorded leaves global enable off too.
	var path string
	if backendType != "" {
		path, err = settings.EnableGlobalWithCheckpointBackend(ctx, backendType)
	} else {
		path, err = usersettings.SetGlobalEnable(ctx, true)
	}
	if err != nil {
		return err //nolint:wrapcheck // the settings packages name the file and the reason
	}
	if err := agent.SetUserHookBinary(ctx, binary); err != nil {
		return fmt.Errorf("record the entire binary user-level hooks run: %w", err)
	}
	if alreadyOn {
		fmt.Fprintf(w, "Entire is already enabled in every repository you work in (global_enable in %s).\n", displayHomePath(path))
	} else {
		fmt.Fprintf(w, "Entire is now enabled in every repository you work in (global_enable in %s).\n", displayHomePath(path))
	}
	reportGlobalCheckpointBackend(ctx, w, backendType, path)

	// On a re-run, the hooks go in even when the rule could not be saved:
	// global_enable is already on, and a skipped choice keeps the rule.
	if alreadyOn {
		_, ruleErr = chooseRecordingRule(cmd, orgs, yes)
	}
	// A warning, not a failure: global_enable is already written, and the
	// hooks below must still be installed.
	if err := recordGlobalTelemetryChoice(cmd, yes); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: telemetry choice not saved: %v\n", err)
	}

	fmt.Fprintf(w, "Agents' user-level hooks run %s; run `entire enable --global` from another entire to switch.\n", binary)

	installUserHooks(ctx, userHooksStillWanted(binary), func(installer agent.UserHookInstaller, result userHookInstallResult) {
		reportUserHookInstall(cmd, installer, result)
	})
	writeGlobalEnableCoverage(ctx, w)
	writeRecordingRule(w, settings.LoadRecordingRule(ctx), false)
	return ruleErr
}

// chooseRecordingRule sets which repositories global enable records: --org
// sets the org rule and --all clears it; otherwise, with a terminal and no
// --yes, it asks. --yes and a run with no terminal keep the saved rule: with
// none saved that records every repository, and a rule kept from before
// `entire disable --global` is not dropped silently. skipped reports a
// cancelled prompt, which saves nothing.
func chooseRecordingRule(cmd *cobra.Command, orgs []string, yes bool) (skipped bool, err error) {
	ctx := cmd.Context()
	switch {
	case cmd.Flags().Changed(flagRecordOrg):
		return false, settings.SetRecordOrgs(ctx, orgs) //nolint:wrapcheck // settings names the file and the reason
	case cmd.Flags().Changed(flagRecordAll):
		return false, settings.SetRecordOrgs(ctx, nil) //nolint:wrapcheck // settings names the file and the reason
	case yes || !interactive.CanPromptInteractively():
		return false, nil
	}
	rule := settings.LoadRecordingRule(ctx)
	current := rule.Orgs
	onlyOrgs := len(current) > 0 || rule.OrgsInvalid
	orgText := settings.DisplayKeys(current)
	if !onlyOrgs {
		orgText = currentRepoOrg(ctx)
	}
	form := NewAccessibleForm(
		huh.NewGroup(huh.NewSelect[bool]().
			Title("Which repositories should Entire record?").
			Options(huh.NewOption("All repositories", false), huh.NewOption("Only repositories in my organization(s)", true)).
			Value(&onlyOrgs)),
		huh.NewGroup(huh.NewInput().
			Title("Organizations (host/org, comma-separated)").
			Placeholder("github.com/entireio").
			Value(&orgText).
			Validate(validateOrgList)).
			WithHideFunc(func() bool { return !onlyOrgs }),
	)
	// Rendered where the user can see it, like every other prompt: with
	// stdout redirected the form would otherwise draw nowhere and wait.
	if _, err := runPromptFormThen(ctx, cmd.ErrOrStderr(), form, nil, func(render io.Writer, formErr error) error {
		if formErr == nil {
			return nil
		}
		skipped = true
		return handleFormCancellation(render, "Recording choice", formErr)
	}); err != nil || skipped {
		return skipped, err
	}
	if !onlyOrgs {
		return false, settings.SetRecordOrgs(ctx, nil) //nolint:wrapcheck // settings names the file and the reason
	}
	return false, settings.SetRecordOrgs(ctx, splitOrgList(orgText)) //nolint:wrapcheck // settings names the file and the reason
}

func splitOrgList(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' })
}

func validateOrgList(text string) error {
	_, err := settings.ParseRecordOrgs(splitOrgList(text))
	return err //nolint:wrapcheck // shown as typed in the prompt
}

// currentRepoOrg is the org of the repository the command runs in
// as typed ("github.com/entireio" for gh/entireio/cli), or "" outside one or without an origin.
func currentRepoOrg(ctx context.Context) string {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return ""
	}
	keys, _, err := usersettings.OriginKeys(ctx, root)
	if err != nil || len(keys) == 0 {
		return ""
	}
	if i := strings.LastIndex(keys[0], "/"); i > 0 {
		return settings.DisplayKey(keys[0][:i])
	}
	return ""
}

// writeRecordingRule prints which repositories global enable records and
// what the developer turned off, from the user settings file alone: each
// entry when listAll (`entire status --global`), else one count line.
func writeRecordingRule(w io.Writer, rule settings.RecordingRule, listAll bool) {
	switch {
	case !rule.GlobalEnable:
		// Nothing is recorded by global enable; a saved org rule waits for it.
	case rule.OrgsInvalid:
		fmt.Fprintf(w, "Recording: only repositories turned on with `entire enable` — the %s setting in your user settings is invalid; fix it, or run `entire enable --global --org <host/org>` or `--all`.\n", settings.RecordOrgsKey)
	case len(rule.Orgs) == 0:
		fmt.Fprintln(w, "Recording: all repositories.")
	default:
		fmt.Fprintf(w, "Recording: only repositories in %s.\n", tuiutil.SanitizeDisplayText(settings.DisplayKeys(rule.Orgs)))
	}
	if len(rule.TurnedOff) == 0 {
		return
	}
	if !listAll {
		fmt.Fprintf(w, "Turned off: %s — see `entire status --global`.\n", turnedOffCount(rule.TurnedOff))
		return
	}
	fmt.Fprintln(w, "Turned off:")
	for _, key := range rule.TurnedOff {
		fmt.Fprintf(w, "  %s\n", tuiutil.SanitizeDisplayText(settings.DisplayKey(key)))
	}
	fmt.Fprintln(w, "Turn one back on with `entire enable` inside it.")
}

// turnedOffCount is "2 repositories, 1 folder": the repository entries and
// folder rules among keys, each part omitted when zero.
func turnedOffCount(keys []string) string {
	folders := 0
	for _, key := range keys {
		if usersettings.IsFolderKey(key) {
			folders++
		}
	}
	var parts []string
	if repos := len(keys) - folders; repos > 0 {
		parts = append(parts, plural(repos, "repository", "repositories"))
	}
	if folders > 0 {
		parts = append(parts, plural(folders, "folder", "folders"))
	}
	return strings.Join(parts, ", ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// displayHomePath shows a path under the home directory as ~/rest.
func displayHomePath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if rel, err := filepath.Rel(home, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		if rel == "." {
			return "~"
		}
		return "~" + string(filepath.Separator) + rel
	}
	return path
}

// reportGlobalCheckpointBackend says which backend repositories without a
// setting of their own get: --checkpoint-backend's, recorded with the flag in
// path, when given. Without the flag nothing is written: an existing
// preference stays as the user wrote it, and with none each repository
// decides for itself (the legacy branch where it already has one, refs
// otherwise), which a machine-wide refs default would override for every
// repository whose team is still on the legacy branch.
func reportGlobalCheckpointBackend(ctx context.Context, w io.Writer, backendType, path string) {
	if backendType != "" {
		fmt.Fprintf(w, "Checkpoint backend for repositories with no .entire settings file: %s (preferences.checkpoints in %s).\n", backendType, path)
		return
	}
	if existing := settings.UserCheckpointBackend(ctx); existing != "" {
		fmt.Fprintf(w, "Checkpoint backend for repositories with no .entire settings file: %s (your existing preference).\n", existing)
		return
	}
	fmt.Fprintln(w, "Repositories with no .entire settings file keep the legacy entire/checkpoints/v1 branch if they already have it, and use refs otherwise.")
}

// recordGlobalTelemetryChoice asks the telemetry question `entire enable`
// asks, once, and saves the answer to the user settings file's preferences so
// it applies in every repository. An answer already there is never asked
// again; --yes or no terminal asks nothing and saves nothing.
func recordGlobalTelemetryChoice(cmd *cobra.Command, yes bool) error {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	if settings.UserPreferenceSet(ctx, settings.UserPreferenceTelemetry) {
		return nil
	}
	if yes || !interactive.CanPromptInteractively() {
		printTelemetryNotAsked(w)
		return nil
	}
	var choice EntireSettings
	if err := promptGlobalTelemetry(&choice); err != nil {
		return fmt.Errorf("telemetry consent: %w", err)
	}
	path, _, err := settings.SetUserPreference(ctx, settings.UserPreferenceTelemetry, choice.Telemetry, true)
	if err != nil {
		return err //nolint:wrapcheck // usersettings names the file and the reason
	}
	printUserPreferenceSaved(w, path)
	return nil
}

// printTelemetryNotAsked tells a person whose --yes skipped the telemetry
// question where to answer it for themselves.
func printTelemetryNotAsked(w io.Writer) {
	fmt.Fprintf(w, "Telemetry was not asked about; set preferences.%s in %s to choose for every repo.\n",
		settings.UserPreferenceTelemetry, usersettings.Path())
}

// promptGlobalTelemetry is `entire enable`'s telemetry question; a variable
// so tests can answer it.
var promptGlobalTelemetry = func(choice *EntireSettings) error {
	return promptTelemetryConsent(choice, true)
}

// printUserPreferenceSaved says where a choice saved to the user preferences
// went and that it is machine-wide.
func printUserPreferenceSaved(w io.Writer, path string) {
	fmt.Fprintf(w, "Saved to %s; applies to every repo. Change it in that file.\n", path)
}

// userHookInstallResult is one agent's EnsureUserHooks outcome.
type userHookInstallResult struct {
	agent.UserHookInstall

	err error
}

// installUserHooks installs every agent's user-level hooks while wanted
// holds, handing each result to onResult.
func installUserHooks(ctx context.Context, wanted func(context.Context) bool, onResult func(installer agent.UserHookInstaller, result userHookInstallResult)) {
	for _, installer := range userHookInstallers() {
		install, err := installer.EnsureUserHooks(ctx, wanted)
		onResult(installer, userHookInstallResult{UserHookInstall: install, err: err})
	}
}

// userHooksStillWanted is the condition each user-level install re-checks
// under its lock: global enable is still on and the hooks still pin binary
// ("" for none), so neither `entire disable --global` nor an `entire enable
// --global` from another binary is undone by a command that read the old
// state just before.
func userHooksStillWanted(binary string) func(context.Context) bool {
	return func(ctx context.Context) bool {
		if !settings.UserTierEnablesEverywhere(ctx) {
			return false
		}
		current, err := agent.UserHookBinary()
		return err == nil && current == binary
	}
}

// userHookInstallers returns the registered agents whose Entire hooks can
// live in their user-level config, in registry order.
func userHookInstallers() []agent.UserHookInstaller {
	var installers []agent.UserHookInstaller
	for _, name := range agent.List() {
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		if installer, ok := agent.AsUserHookInstaller(ag); ok {
			installers = append(installers, installer)
		}
	}
	return installers
}

// reportUserHookInstall reports one agent's user-level hook install for `entire
// enable --global` and says what happened.
func reportUserHookInstall(cmd *cobra.Command, installer agent.UserHookInstaller, result userHookInstallResult) {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	name := string(installer.Type())
	switch {
	case errors.Is(result.err, agent.ErrUserHooksNotInUse):
		fmt.Fprintf(w, "%s is not set up here (%s not found); its hooks will be added the next time you run entire after it is.\n",
			name, agent.UserHooksMissingDir(result.err))
		return
	case result.err != nil:
		fmt.Fprintf(cmd.ErrOrStderr(), "Could not add Entire's hooks to %s: %v\nThey will be added the next time you run entire.\n", result.Path, result.err)
		return
	case result.Changed > 0 && result.Updated:
		fmt.Fprintf(w, "Updated Entire's hooks in %s's user-level config: %s\n", name, result.Path)
	case result.Changed > 0:
		fmt.Fprintf(w, "Added Entire's hooks to %s's user-level config: %s\n", name, result.Path)
	default:
		fmt.Fprintf(w, "%s's user-level config already has Entire's hooks: %s\n", name, result.Path)
	}
	for _, note := range installer.InspectUserHooks(ctx).Notes {
		fmt.Fprintf(w, "  %s\n", note)
	}
}

// runEnableGlobalOr is the enable command's RunE: with --global it runs
// runEnableGlobal instead of run, so none of run's defers fire. They report
// the current repository as enabled, and --global does not enable it.
func runEnableGlobalOr(global, yes *bool, checkpointBackend *string, run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if *global {
			return runEnableGlobal(cmd, *yes, *checkpointBackend)
		}
		if cmd.Flags().Changed(flagRecordOrg) || cmd.Flags().Changed(flagRecordAll) {
			cmd.SilenceUsage = true
			return errors.New("--org and --all apply only with --global")
		}
		return run(cmd, args)
	}
}

// runDisableGlobal sets `global_enable: false` and then takes Entire's hooks
// out of every agent's user-level config. In that order: a command that
// read the flag as on re-checks it under the hooks file's lock before
// installing, so once the flag is off the removal cannot be undone.
// Repositories enabled with `entire enable` stay enabled, with their own
// project hooks.
func runDisableGlobal(cmd *cobra.Command) error {
	if err := rejectFlagsWithGlobal(cmd); err != nil {
		return err
	}
	ctx := cmd.Context()
	if err := userSettingsWritable(cmd); err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	wasOn := settings.UserTierEnablesEverywhere(ctx)
	if wasOn {
		path, err := usersettings.SetGlobalEnable(ctx, false)
		if err != nil {
			return err //nolint:wrapcheck // usersettings names the file and the reason
		}
		fmt.Fprintf(w, "Entire is no longer enabled in every repository (global_enable in %s).\n", path)
	} else {
		// Nothing to turn off, so no file to create; hooks an earlier
		// global enable left are still removed below.
		fmt.Fprintf(w, "Entire was not enabled in every repository (global_enable is not set in %s).\n", usersettings.Path())
	}
	for _, installer := range userHookInstallers() {
		removed, hooksPath, err := installer.RemoveUserHooks(ctx)
		switch {
		case err != nil:
			fmt.Fprintf(cmd.ErrOrStderr(), "Could not remove Entire's hooks from %s: %v\nRemove them by hand, or run `entire disable --global` again.\n", hooksPath, err)
		case removed:
			fmt.Fprintf(w, "Removed Entire's hooks from %s's user-level config: %s\n", installer.Type(), hooksPath)
		}
	}
	if err := strategy.ClearCrossRepoPointers(); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Could not remove the cross-repository session pointers: %v\n", err)
	}
	stillOff := func(ctx context.Context) bool { return !settings.UserTierEnablesEverywhere(ctx) }
	if err := agent.ClearUserHookBinary(ctx, stillOff); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not forget the entire binary user-level hooks ran: %v\n", err)
	}
	if !wasOn {
		return nil
	}
	fmt.Fprintln(w, "Repositories you enabled with `entire enable` stay enabled.")
	fmt.Fprintln(w, "Repositories set up only through global enable keep Entire's git hooks, which do nothing now; run `entire disable --uninstall` in one to remove them.")
	if settings.UserReposEnableAny(ctx) {
		fmt.Fprintln(w, "A repository you ran `entire enable` in while global enable was on has no agent hooks of its own; run `entire enable --agent <name>` there to keep recording sessions.")
	}
	return nil
}

// userSettingsWritable refuses a user settings file that cannot be read,
// which the global_enable write would refuse too.
func userSettingsWritable(cmd *cobra.Command) error {
	if err := settings.UserSettingsReadError(cmd.Context()); err != nil {
		cmd.SilenceUsage = true
		return err //nolint:wrapcheck // usersettings names the file and the reason
	}
	return nil
}

// globalEnableDisclosure is what `entire enable --global` asks the developer
// to agree to.
const globalEnableDisclosure = "With global enable on, Entire records your coding agent sessions (Claude Code, Codex, Pi and OpenCode) " +
	"in every git repository you work in, not just ones you ran `entire enable` in. " +
	"Its session checkpoints are pushed with your git pushes, as in any repository you enabled, and may later leave this machine without a commit as your Entire settings allow. " +
	"When a session starts in a repository, Entire asks the Entire API whether that repository uses Trails, sending its host, owner and name. " +
	"Run `entire disable` in a repository to stop it there, or `entire disable --global` to turn this off."

// confirmGlobalEnable asks the developer to agree to disclosure. --yes
// accepts, and still prints what was accepted; with no terminal to ask in it
// refuses, since the answer must be the developer's.
func confirmGlobalEnable(cmd *cobra.Command, yes bool, disclosure string) (bool, error) {
	if yes {
		fmt.Fprintf(cmd.ErrOrStderr(), "Accepted with --yes: %s\n", disclosure)
		return true, nil
	}
	if !interactive.CanPromptInteractively() {
		cmd.SilenceUsage = true
		return false, errors.New("refusing to enable Entire in every repository without confirmation; run it in a terminal or pass --yes")
	}
	return confirmPrompt(cmd, "Global enable", "Enable Entire in every repository you work in?", "",
		func(w io.Writer) error {
			_, err := fmt.Fprintf(w, "%s\n\n", disclosure)
			return err //nolint:wrapcheck // a write to the prompt's own terminal
		})
}

// claimRepoFromGlobalEnable records, after a successful `entire enable`, that
// the developer enabled this repository themselves when it was on only through
// global enable (see enableInUserSettings). Best effort: enable already
// succeeded, so a failure here is a warning.
func claimRepoFromGlobalEnable(ctx context.Context, w, errW io.Writer, scoped bool) {
	if _, err := enableInUserSettings(ctx, w, false, !scoped); err != nil {
		fmt.Fprintf(errW, "Warning: Entire stays enabled here only through global enable: %v\n", err)
	}
}

// enableInUserSettings is `entire enable` in a repository the user settings
// file decides (global enable, a folder rule, or its own entry): when the
// repository is on only through global enable or a folder rule, or (with
// includeDisabled) off, it writes `enabled: true` to the repository's `repos`
// entry in the user settings file. That claims every clone and worktree, lets
// the committed settings global enable set aside apply, and never edits the
// team's committed file. It reports whether it handled the enable. An agent
// cannot enable a repository for the developer; for a repository that is off,
// it is told so and nothing changes.
//
// repairExact (an enable that named no settings file) lets it flip this
// repository's own `enabled: false` entry that a local file outranked.
func enableInUserSettings(ctx context.Context, w io.Writer, includeDisabled, repairExact bool) (bool, error) {
	s, err := LoadEntireSettings(ctx)
	if err != nil {
		return false, nil //nolint:nilerr // the regular enable path reports a settings error
	}
	// Without global enable, only a folder rule or this repository's own
	// entry can keep it off over the settings files the regular path writes.
	rule := s.RepoRule()
	// After the regular path rewrote a local file that outranks this
	// repository's own `enabled: false` entry, the entry still turns every
	// other clone off: flip it as well, as `entire disable` wrote it.
	staleExactOff := repairExact && !includeDisabled && rule.Source == settings.RuleLocal && rule.ExactEntryOff()
	if !settings.UserTierEnablesEverywhere(ctx) && rule.Source != settings.RuleFolder && rule.Source != settings.RuleExact && !staleExactOff {
		return false, nil
	}
	onlyByGlobal := s.UnclaimedByDeveloper()
	// A local file that turned this worktree off outranks a repos entry; the
	// regular path rewrites it.
	off := includeDisabled && !s.Enabled && !scopeExplicitlyDisabled(ctx, false)
	if !onlyByGlobal && !off && !staleExactOff {
		return false, nil
	}
	// An agent session never writes here. Whether it is told so is the same
	// decision refuseAgentEnable makes before any enable path, kept here as
	// the second layer, so the two cannot drift apart.
	if caller, heldRule, heldOff, held := agentEnableHeld(ctx); caller != "" {
		if !held {
			return false, nil // the agent cannot turn other clones on; this worktree's enable stands
		}
		printAgentCannotEnable(w, caller, heldRule, heldOff)
		return true, nil
	}
	keys, err := setRepoEnabledHere(ctx, true)
	if err != nil {
		return false, err
	}
	fmt.Fprintf(w, "Entire is now enabled in %s (repos in %s).\n", describeRepoKeys(keys), usersettings.Path())
	return true, nil
}

// printAgentCannotEnable explains that an enable did not claim or turn on the
// repository because an agent session ran it.
func printAgentCannotEnable(w io.Writer, caller string, rule settings.RepoRule, off bool) {
	state := "enabled here only through global enable"
	if rule.Source == settings.RuleFolder {
		state = "enabled here only through a folder rule"
	}
	if off {
		state = "disabled here"
	}
	fmt.Fprintf(w, "Entire stays %s: %s cannot enable a repository for the user; ask the user to run `entire enable` here themselves.\n",
		state, caller)
}

// errAgentEnableRefused is returned once refuseAgentEnable has printed its
// refusal. It stays an error through the command's own deferred steps, so
// none of them runs or reports as if the enable succeeded, and
// agentRefusalIsNotAnError turns it into success at the end: the refusal is
// the answer.
var errAgentEnableRefused = errors.New("agent session cannot enable this repository")

// agentRefusalIsNotAnError wraps a command's RunE so a printed agent refusal
// exits successfully.
func agentRefusalIsNotAnError(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if err := run(cmd, args); !errors.Is(err, errAgentEnableRefused) {
			return err
		}
		return nil
	}
}

// agentEnableHeld reports whether an agent session's enable must change
// nothing here: the user settings file decides this repository (global
// enable, a folder rule, or its own `repos` entry), and the repository is
// either on only through a broad rule the user never claimed, or off. Every
// `enabled: true` an enable can write, in the local file or the committed
// one, would claim it or turn it on for the user, so all of them are
// refused: --local, --project, --agent, `entire agent add` and a bare
// enable alike. Nothing lifts this for an agent session. A user's own
// enable, and a repository the user settings file does not decide, are
// unaffected.
func agentEnableHeld(ctx context.Context) (caller string, rule settings.RepoRule, off, held bool) {
	caller = review.DetectAgentSession()
	if caller == "" {
		return "", settings.RepoRule{}, false, false
	}
	s, err := LoadEntireSettings(ctx)
	if err != nil {
		return caller, settings.RepoRule{}, false, false // the enable path reports a settings error
	}
	rule = s.RepoRule()
	if !settings.UserTierEnablesEverywhere(ctx) && rule.Source != settings.RuleFolder && rule.Source != settings.RuleExact {
		return caller, rule, false, false
	}
	// Unlike enableInUserSettings, which leaves a worktree that its own local
	// file turned off to the regular path so the user's enable rewrites that
	// file, any off counts here: a local `enabled: false` under a rule the
	// user settings decide is the user's choice too, and an agent cannot
	// undo it.
	off = !s.Enabled
	return caller, rule, off, off || s.UnclaimedByDeveloper()
}

// refuseAgentEnable prints the refusal and returns errAgentEnableRefused
// when agentEnableHeld, before an enable writes anything: no settings, no
// hooks, no checkpoint remote.
func refuseAgentEnable(ctx context.Context, w io.Writer) error {
	caller, rule, off, held := agentEnableHeld(ctx)
	if !held {
		return nil
	}
	printAgentCannotEnable(w, caller, rule, off)
	return errAgentEnableRefused
}

// checkAgentMayWriteEnabled is the writers' backstop for refuseAgentEnable:
// a path that missed the early refusal still cannot write `enabled: true`
// for an agent session where agentEnableHeld. It fails loudly rather than
// skipping the write, so the missed path shows.
func checkAgentMayWriteEnabled(ctx context.Context) error {
	if caller, _, _, held := agentEnableHeld(ctx); held {
		return fmt.Errorf("%s cannot enable this repository for the user; ask the user to run `entire enable` here themselves", caller)
	}
	return nil
}

// setRepoEnabledHere writes `enabled` to this repository's `repos` entries in
// the user settings file and returns every key it wrote.
func setRepoEnabledHere(ctx context.Context, enabled bool) ([]string, error) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolving the repository: %w", err)
	}
	keys, err := settings.SetRepoEnabled(ctx, root, enabled)
	if err != nil {
		return nil, err //nolint:wrapcheck // settings names the file and the reason
	}
	return keys, nil
}

// describeRepoKeys names what the written `repos` keys cover, joined.
func describeRepoKeys(keys []string) string {
	described := make([]string, 0, len(keys))
	for _, key := range keys {
		described = append(described, describeRepoKey(key))
	}
	return strings.Join(described, " and ")
}

// describeRepoKey names what a `repos` key covers: every clone of an origin,
// or every worktree of the clone at a path. It classifies keys exactly as the
// matcher does, so a "~/..." key reads as a path.
func describeRepoKey(key string) string {
	if settings.IsPathKey(key) {
		return "every worktree of " + tuiutil.SanitizeDisplayText(key)
	}
	return "every clone of " + tuiutil.SanitizeDisplayText(settings.DisplayKey(key))
}

// rejectFlagsWithGlobal refuses any other flag of this command beside
// --global and allowed: they all configure one repository, and --global covers
// every one. Changed, not value, so a default-true flag such as --telemetry
// still counts.
func rejectFlagsWithGlobal(cmd *cobra.Command, allowed ...string) error {
	var others []string
	inherited := cmd.InheritedFlags()
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if f.Name != flagGlobal && !slices.Contains(allowed, f.Name) && inherited.Lookup(f.Name) == nil {
			others = append(others, "--"+f.Name)
		}
	})
	if len(others) == 0 {
		return nil
	}
	cmd.SilenceUsage = true
	return fmt.Errorf("--global applies to every repository and cannot be combined with %s", strings.Join(others, ", "))
}

// ensureGlobalEnableHooks makes `global_enable` effective in repositories that
// were never enabled. Everything else already follows the flag once Entire is
// called (settings resolve as enabled, and the first hook installs the git
// hooks lazily), but an agent only calls Entire if its hooks are installed,
// and a never-enabled repository has no project hooks. So whenever Entire runs
// with the flag on, it makes sure its hooks are in every in-use agent's
// user-level config (Claude Code, Codex, Pi, OpenCode). Best effort: this
// never fails a command.
//
// Only the binary the hooks run keeps them up to date: any other `entire`
// (an older install, a dev build) leaves them alone rather than rewrite them
// in its own format for a binary that may not understand it, or point them at
// itself. Hooks from an earlier global enable pin nothing and are kept up to
// date by every `entire`, as before; status and doctor say to pin them.
func ensureGlobalEnableHooks(cmd *cobra.Command) {
	ctx := cmd.Context()
	if skipsGlobalEnableHooks(cmd) || !settings.UserTierEnablesEverywhere(ctx) {
		return
	}
	binary, err := agent.UserHookBinary()
	if err != nil {
		logging.Debug(ctx, "global enable: cannot read the pinned entire binary", slog.String("error", err.Error()))
		return
	}
	if binary != "" && !isRunningBinary(binary) {
		return
	}
	installUserHooks(ctx, userHooksStillWanted(binary), func(installer agent.UserHookInstaller, result userHookInstallResult) {
		switch {
		case errors.Is(result.err, agent.ErrUserHooksNotInUse):
		case result.err != nil:
			logging.Debug(ctx, "global enable: could not install user-level hooks",
				slog.String("agent", string(installer.Name())), slog.String("error", result.err.Error()))
		case result.Changed > 0 && result.Updated:
			fmt.Fprintf(cmd.ErrOrStderr(), "Global enable is on; updated Entire's %s hooks in %s\n", installer.Type(), result.Path)
		case result.Changed > 0:
			fmt.Fprintf(cmd.ErrOrStderr(), "Global enable is on; added Entire's %s hooks to %s\n", installer.Type(), result.Path)
		}
		// Hooks added here, after `enable --global`, still need whatever the
		// agent asks of them (Codex: approval in /hooks), so say so here too.
		if result.err == nil && result.Changed > 0 {
			for _, note := range installer.InspectUserHooks(ctx).Notes {
				fmt.Fprintf(cmd.ErrOrStderr(), "  %s\n", note)
			}
		}
	})
}

// skipGlobalEnableHooksAnnotation marks a command, and everything under it,
// that must not (re)install the user-level hooks: `entire enable`, which
// installs hooks itself, and `entire disable`, which is removing Entire rather
// than using it.
const (
	skipGlobalEnableHooksAnnotation = "entire_skip_global_enable_hooks"
	skipGlobalEnableHooksEnabled    = "true"
)

// skipsGlobalEnableHooks reports commands that must not (re)install the
// user-level hooks: hidden commands, including the agent and git hook
// invocations that run on every turn, and annotated ones.
func skipsGlobalEnableHooks(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Hidden || c.Annotations[skipGlobalEnableHooksAnnotation] == skipGlobalEnableHooksEnabled {
			return true
		}
	}
	return false
}
