package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// `entire enable --global --claude-capture=hooks|plugin` picks what records
// Claude Code sessions under global enable: Entire's user-level hooks in
// Claude Code's settings (the default), or the Entire plugin for Claude Code.
// The choice is per Claude Code profile (the resolved Claude config
// directory), in claude-plugin.json beside the user settings.
const (
	flagClaudeCapture   = "claude-capture"
	claudeCaptureHooks  = "hooks"
	claudeCapturePlugin = claudecode.ClaudeCapturePlugin

	claudeCaptureFlagUsage = "With --global, what records Claude Code sessions: hooks (Entire's user-level hooks in Claude Code's settings) or plugin (the Entire plugin for Claude Code; removes those hooks)"

	// claudePluginInstallHint is how to install the plugin.
	claudePluginInstallHint = "`claude plugin marketplace add entireio/cli` then `claude plugin install entire@entire`"

	// claudePluginSeenWindow is how recently a plugin hook must have run for
	// doctor to offer the switch to it, and how long the plugin may go unseen
	// after the switch before doctor and status warn.
	claudePluginSeenWindow = claudecode.PluginSeenWindow
)

// claudeCaptureFlag returns --claude-capture's value, "" when not given,
// refusing any other value.
func claudeCaptureFlag(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed(flagClaudeCapture) {
		return "", nil
	}
	mode, _ := cmd.Flags().GetString(flagClaudeCapture) //nolint:errcheck // defined on this command
	switch mode {
	case claudeCaptureHooks:
		return mode, nil
	case claudeCapturePlugin:
		if err := claudePluginHooksCanRun(); err != nil {
			cmd.SilenceUsage = true
			return "", err
		}
		return mode, nil
	default:
		cmd.SilenceUsage = true
		return "", fmt.Errorf("invalid --%s %q: use %s or %s", flagClaudeCapture, mode, claudeCaptureHooks, claudeCapturePlugin)
	}
}

// claudeHostIsWindows reports a Windows host; a variable so tests can stand
// in for one.
var claudeHostIsWindows = agent.HookHostIsWindows

// claudePluginHooksCanRun refuses the switch to the plugin where its capture
// hooks cannot run: they are sh scripts, which Claude Code runs on Windows
// through Git Bash, and hands to PowerShell when it finds none, so every
// prompt, tool call and stop would fail to record.
func claudePluginHooksCanRun() error {
	if !claudeHostIsWindows() || claudeGitBashFound() {
		return nil
	}
	return fmt.Errorf("--%s=%s needs Git Bash on Windows: the Entire plugin's capture hooks are sh scripts, and without Git Bash Claude Code runs them in PowerShell, where they fail; install Git for Windows (or set CLAUDE_CODE_GIT_BASH_PATH to its bash.exe), or keep --%s=%s",
		flagClaudeCapture, claudeCapturePlugin, flagClaudeCapture, claudeCaptureHooks)
}

// claudeGitBashFound is findClaudeGitBash; a variable so tests on any host
// can answer it.
var claudeGitBashFound = findClaudeGitBash

// findClaudeGitBash reports whether Claude Code would find a Git Bash to run
// hooks with, looking where Claude Code looks: CLAUDE_CODE_GIT_BASH_PATH; the
// bin\bash.exe of the Git for Windows a git.exe in an absolute PATH entry
// belongs to (`Git\cmd\git.exe` → `Git\bin\bash.exe`, which the default
// install leaves off PATH); then the default install locations. A bare
// bash.exe on PATH does not count: Claude Code does not run hooks with it,
// and the one Windows itself puts there is WSL's launcher. It checks files
// only; it runs nothing.
func findClaudeGitBash() bool {
	if path := os.Getenv("CLAUDE_CODE_GIT_BASH_PATH"); path != "" && filepath.IsAbs(path) && isExecutableFile(path) {
		return true
	}
	for _, dir := range execx.PathScanDirs() {
		if isExecutableFile(filepath.Join(dir, "git.exe")) && isExecutableFile(filepath.Join(dir, "..", "bin", "bash.exe")) {
			return true
		}
	}
	return slices.ContainsFunc(claudeGitBashDefaultPaths, isExecutableFile)
}

// claudeGitBashDefaultPaths are the Git Bash locations Claude Code falls back
// to when neither CLAUDE_CODE_GIT_BASH_PATH nor PATH leads to one; a variable
// so tests can point them elsewhere.
var claudeGitBashDefaultPaths = []string{
	`C:\Program Files\Git\bin\bash.exe`,
	`C:\Program Files (x86)\Git\bin\bash.exe`,
}

// isExecutableFile reports whether path names a file exec would run: on
// Windows one with an executable extension, elsewhere one with an execute
// bit. A path with a separator makes exec.LookPath check just that file.
func isExecutableFile(path string) bool {
	_, err := exec.LookPath(path)
	return err == nil
}

// errClaudeHooksStillInstalled is a switch to the plugin that was recorded
// but could not remove Claude Code's user-level hooks: they keep recording,
// and the plugin steps aside for them.
var errClaudeHooksStillInstalled = errors.New("user-level hooks still in Claude Code's settings")

// claudeCaptureChange is one `entire enable --global --claude-capture` run:
// what it changed, and whether it failed, for the report after the install.
type claudeCaptureChange struct {
	// wantHooks: --claude-capture=hooks, with no plugin record left (cleared
	// now or by an earlier run), so the install that follows must add Claude
	// Code's user-level hooks; the command fails when it does not, including
	// on the retry after a run that cleared the record and failed the install.
	wantHooks bool
	// toHooks: this run moved the record from the plugin back to hooks.
	toHooks bool
	// err is why the requested change did not take effect; its message was
	// printed.
	err error
}

// applyClaudeCapture records the --claude-capture choice for `entire enable
// --global`. plugin removes Claude Code's user-level hooks; hooks only
// clears the record (if any), and the install that follows adds the hooks
// back (reportInstall says whether it did).
func applyClaudeCapture(ctx context.Context, w, errW io.Writer, mode string) claudeCaptureChange {
	var change claudeCaptureChange
	switch mode {
	case claudeCapturePlugin:
		change.err = switchClaudeCaptureToPlugin(ctx, w, errW)
	case claudeCaptureHooks:
		if !claudecode.CapturesThroughPlugin() {
			change.wantHooks = true
			return change
		}
		if err := claudecode.SetClaudeCapture(ctx, ""); err != nil {
			change.err = fmt.Errorf("record Claude Code capture: %w", err)
		} else {
			change.wantHooks, change.toHooks = true, true
		}
	}
	if change.err != nil && !errors.Is(change.err, errClaudeHooksStillInstalled) {
		fmt.Fprintf(errW, "Warning: --%s not applied: %v\n", flagClaudeCapture, change.err)
	}
	return change
}

// reportInstall finishes an explicit --claude-capture=hooks once the install
// of the agent whose capture it picks (the one with plugin capture,
// agent.PluginCaptureReporter: Claude Code) ran: the hooks record only once
// they are in, and an install that fails fails the command even when the
// record was cleared by an earlier run. Other agents' installs stay
// best-effort.
func (c *claudeCaptureChange) reportInstall(w, errW io.Writer, installer agent.UserHookInstaller, result userHookInstallResult) {
	if _, plugin := agent.AsPluginCaptureReporter(installer); !c.wantHooks || !plugin {
		return
	}
	if errors.Is(result.err, agent.ErrUserHooksNotInUse) {
		// The agent is not set up here: its hooks go in once it is.
		return
	}
	name := installer.Type()
	if result.err != nil {
		fmt.Fprintf(errW, "%s's user-level hooks were not added, so they do not record its sessions yet; run `entire enable --global --%s=%s` again.\n", name, flagClaudeCapture, claudeCaptureHooks)
		c.err = fmt.Errorf("add %s's user-level hooks: %w", name, result.err)
		return
	}
	if c.toHooks {
		fmt.Fprintf(w, "%s sessions are recorded by Entire's user-level hooks again, not the Entire plugin.\n", name)
	}
}

// exitErr is the error `entire enable --global` returns for an explicit
// --claude-capture that did not take effect, after the rest of the command
// ran: its message was printed already.
func (c *claudeCaptureChange) exitErr() error {
	if c.err == nil {
		return nil
	}
	return NewSilentError(c.err)
}

// switchClaudeCaptureToPlugin moves the current Claude Code profile's capture
// to the Entire plugin: it writes the record first, so no command re-adds the
// hooks after they go (see ClaudeCodeAgent.EnsureUserHooks), then removes
// Claude Code's user-level hooks. A removal that fails leaves the hooks
// capturing, with the plugin stepping aside for them, so nothing is lost; it
// returns errClaudeHooksStillInstalled, having said so.
func switchClaudeCaptureToPlugin(ctx context.Context, w, errW io.Writer) error {
	if err := claudecode.SetClaudeCapture(ctx, claudecode.ClaudeCapturePlugin); err != nil {
		return fmt.Errorf("record Claude Code capture: %w", err)
	}
	installer, ok := claudeUserHookInstaller()
	if !ok {
		fmt.Fprintf(w, "Claude Code sessions are now recorded by the Entire plugin (claude_capture in %s).\n", claudePluginRecordPath())
		return nil
	}
	removed, hooksPath, err := installer.RemoveUserHooks(ctx)
	if err != nil {
		fmt.Fprintf(errW, "Could not remove Entire's hooks from %s: %v\nThey keep recording Claude Code sessions, and the plugin steps aside for them; run `entire enable --global --%s=%s` again to remove them.\n",
			hooksPath, err, flagClaudeCapture, claudeCapturePlugin)
		return fmt.Errorf("%w: %s", errClaudeHooksStillInstalled, hooksPath)
	}
	fmt.Fprintf(w, "Claude Code sessions are now recorded by the Entire plugin (claude_capture in %s).\n", claudePluginRecordPath())
	if removed {
		fmt.Fprintf(w, "Removed Entire's hooks from Claude Code's user-level config: %s\n", hooksPath)
	}
	return nil
}

// claudeUserHookInstaller returns Claude Code's user-level installer; a
// variable so tests can make its removal fail.
var claudeUserHookInstaller = func() (agent.UserHookInstaller, bool) {
	ag, err := agent.Get(agent.AgentNameClaudeCode)
	if err != nil {
		return nil, false
	}
	return agent.AsUserHookInstaller(ag)
}

// claudePluginRecordPath names claude-plugin.json for messages.
func claudePluginRecordPath() string {
	dir, err := userdirs.ConfigDirChecked()
	if err != nil {
		return claudecode.PluginPresenceFile
	}
	return displayHomePath(filepath.Join(dir, claudecode.PluginPresenceFile))
}

// reportUserHooksViaPlugin is `entire enable --global`'s line for an agent
// whose capture runs through its plugin, warning when no plugin hook ran for
// this profile lately (or ever), or when Claude Code's user settings do not
// turn the plugin on (it then runs only in the projects that do).
func reportUserHooksViaPlugin(ctx context.Context, w io.Writer, installer agent.UserHookInstaller) {
	fmt.Fprintf(w, "%s sessions are recorded by the Entire plugin, so its user-level hooks are not added; `entire enable --global --%s=%s` switches back.\n",
		installer.Type(), flagClaudeCapture, claudeCaptureHooks)
	state, ok := pluginCaptureState(ctx, installer, false)
	if !ok {
		return
	}
	switch state {
	case agent.PluginCaptureNotSeen:
		if profile, err := claudecode.ReadPluginProfile(); err == nil && profile.LastSeen.IsZero() {
			fmt.Fprintf(w, "Warning: the Entire plugin has not run for this Claude Code profile yet; Claude Code sessions are recorded only once it is installed: %s.\n", claudePluginInstallHint)
		} else {
			fmt.Fprintf(w, "Warning: the Entire plugin has not run for this Claude Code profile lately; Claude Code sessions are recorded only while it is installed: %s.\n", claudePluginInstallHint)
		}
	case agent.PluginCaptureOffForUser:
		fmt.Fprintf(w, "Warning: %s.\n", claudePluginNotUserEnabled)
	case agent.PluginCaptureRecording, agent.PluginCaptureOffInProject:
	}
}

// reportUserHooksLeftBesidePlugin is `entire enable --global`'s line for
// user-level hooks still installed after capture moved to the plugin.
func reportUserHooksLeftBesidePlugin(w io.Writer, installer agent.UserHookInstaller, path string) {
	fmt.Fprintf(w, "Warning: Entire's hooks are still installed in %s's user-level config beside the Entire plugin: %s\n  %s\n",
		installer.Type(), path, claudeHooksBesidePluginFix)
}

// claudePluginNotUserEnabled explains a plugin Claude Code's user settings
// do not turn on.
const claudePluginNotUserEnabled = "Claude Code's user settings do not turn the Entire plugin on (enabledPlugins), so only projects that turn it on themselves are recorded; install it for your user: " + claudePluginInstallHint

// globalEnableAgentLabel names an agent global enable covers, noting when its
// capture runs through its plugin (agent.PluginCaptureReporter; not while its
// user-level hooks are still installed beside the plugin: they record).
func globalEnableAgentLabel(ctx context.Context, installer agent.UserHookInstaller) string {
	name := string(installer.Type())
	if _, plugin := agent.AsPluginCaptureReporter(installer); plugin &&
		installer.InspectUserHooks(ctx).State == agent.UserHooksViaPlugin {
		return name + " (through the Entire plugin)"
	}
	return name
}

// confirmClaudePluginSwitch asks doctor's question; a variable so tests can
// answer it.
var confirmClaudePluginSwitch = confirmDoctorFix

// checkClaudePluginCapture is doctor's check of where global enable records
// Claude Code sessions. With the user-level hooks installed, the plugin seen
// lately, and turned on in Claude Code's user settings, it offers the switch
// to the plugin (asked in a terminal, the command printed otherwise; --force
// does not switch, since this is a choice rather than a fix; never on
// Windows without Git Bash, where the plugin's hooks cannot run). With
// capture moved to the plugin, it warns when no plugin hook has run lately,
// when the user settings do not turn the plugin on, when this project turns
// it off (with a check mark instead when the project's own hooks record every
// event), and when the user-level hooks are still installed beside it.
func checkClaudePluginCapture(cmd *cobra.Command, force bool) {
	ctx := cmd.Context()
	if !settings.UserTierEnablesEverywhere(ctx) {
		return
	}
	installer, ok := claudeUserHookInstaller()
	if !ok {
		return
	}
	profile, err := claudecode.ReadPluginProfile()
	if err != nil {
		return
	}
	w := cmd.OutOrStdout()
	report := installer.InspectUserHooks(ctx)
	hooksInstalled := report.State == agent.UserHooksCurrent || report.State == agent.UserHooksOutdated
	now := time.Now()
	if profile.CapturesThroughPlugin() {
		writeClaudePluginCaptureHealth(ctx, w, installer, profile, hooksInstalled, now)
		return
	}
	// A plugin some project turns on also writes the record, but only one
	// turned on for the user runs everywhere the hooks do.
	if !hooksInstalled || !profile.SeenWithin(now, claudePluginSeenWindow) || !claudecode.PluginEnabledForUser() {
		return
	}
	if claudePluginHooksCanRun() != nil {
		return
	}
	offerClaudePluginSwitch(ctx, w, cmd.ErrOrStderr(), force)
}

// writeClaudePluginCaptureHealth is doctor's report on a profile whose
// capture moved to the plugin.
func writeClaudePluginCaptureHealth(ctx context.Context, w io.Writer, installer agent.UserHookInstaller, profile claudecode.PluginProfile, hooksInstalled bool, now time.Time) {
	if hooksInstalled {
		fmt.Fprintln(w, "Claude Code capture: USER-LEVEL HOOKS STILL INSTALLED BESIDE THE PLUGIN")
		fmt.Fprintln(w, "  Capture moved to the Entire plugin, but Entire's user-level hooks are still in Claude Code's settings (a removal failed, or another entire added them back); they record the sessions, the plugin steps aside, and nothing updates them.")
		fmt.Fprintf(w, "  Run `entire enable --global --%s=%s` to remove them.\n", flagClaudeCapture, claudeCapturePlugin)
		return
	}
	switchBack := fmt.Sprintf("`entire enable --global --%s=%s`", flagClaudeCapture, claudeCaptureHooks)
	switch claudecode.PluginCaptureStatus(ctx, now, true) {
	case agent.PluginCaptureNotSeen:
		fmt.Fprintln(w, "Claude Code capture: PLUGIN NOT SEEN")
		if profile.LastSeen.IsZero() {
			fmt.Fprintln(w, "  Claude Code sessions are set to be recorded by the Entire plugin, but it has never run for this Claude Code profile.")
		} else {
			fmt.Fprintf(w, "  Claude Code sessions are set to be recorded by the Entire plugin, but it last ran %s.\n", profile.LastSeen.Local().Format("2006-01-02"))
		}
		fmt.Fprintf(w, "  Install it (%s), or run %s to record with user-level hooks again.\n", claudePluginInstallHint, switchBack)
	case agent.PluginCaptureOffForUser:
		fmt.Fprintln(w, "Claude Code capture: PLUGIN NOT ON FOR EVERY PROJECT")
		fmt.Fprintln(w, "  Claude Code sessions are set to be recorded by the Entire plugin, but Claude Code's user settings do not turn it on (enabledPlugins), so only projects that turn it on themselves are recorded.")
		fmt.Fprintf(w, "  Install it for your user (%s), or run %s to record with user-level hooks again.\n", claudePluginInstallHint, switchBack)
	case agent.PluginCaptureOffInProject:
		writeClaudePluginOffInProject(ctx, w, installer, switchBack)
	case agent.PluginCaptureRecording:
		fmt.Fprintln(w, "✓ Claude Code capture: through the Entire plugin")
	}
}

// writeClaudePluginOffInProject is doctor's report on a project whose Claude
// Code settings turn the Entire plugin off: what records its sessions then is
// the project's own Entire hooks, in full when they are every hook the plugin
// would run (agent.PluginCaptureReporter.ProjectHooksComplete), in part when
// they miss some, or nothing.
func writeClaudePluginOffInProject(ctx context.Context, w io.Writer, installer agent.UserHookInstaller, switchBack string) {
	switch {
	case projectHooksComplete(ctx, installer):
		fmt.Fprintln(w, "✓ Claude Code capture: this project's own Entire hooks (the Entire plugin is turned off here)")
	case claudecode.ProjectHasEntireHooks(ctx):
		fmt.Fprintln(w, "Claude Code capture: PLUGIN TURNED OFF IN THIS PROJECT")
		fmt.Fprintln(w, "  This project's Claude Code settings turn the Entire plugin off (enabledPlugins), and its own Entire hooks miss some of the hooks Entire installs, so its Claude Code sessions are only partly recorded.")
		fmt.Fprintln(w, "  Run `entire agent add claude-code` here to add the missing hooks, or remove that enabledPlugins entry.")
	default:
		fmt.Fprintln(w, "Claude Code capture: PLUGIN TURNED OFF IN THIS PROJECT")
		fmt.Fprintln(w, "  This project's Claude Code settings turn the Entire plugin off (enabledPlugins), and it has no Entire hooks of its own, so its Claude Code sessions are not recorded.")
		fmt.Fprintf(w, "  Remove that enabledPlugins entry, run `entire enable --agent claude-code` here, or run %s.\n", switchBack)
	}
}

// offerClaudePluginSwitch offers doctor's switch to the plugin.
func offerClaudePluginSwitch(ctx context.Context, w, errW io.Writer, force bool) {
	command := fmt.Sprintf("entire enable --global --%s=%s", flagClaudeCapture, claudeCapturePlugin)
	fmt.Fprintln(w, "Claude Code capture: PLUGIN AVAILABLE")
	fmt.Fprintln(w, "  The Entire plugin for Claude Code is installed, and Entire's user-level hooks also record Claude Code sessions (the plugin steps aside for them).")
	fmt.Fprintln(w, "  Switching removes those hooks, and the plugin records the sessions instead.")
	if force || !interactive.CanPromptInteractively() {
		fmt.Fprintf(w, "  Run `%s` to switch.\n", command)
		return
	}
	proceed, err := confirmClaudePluginSwitch(ctx, w, "Record Claude Code sessions with the Entire plugin instead of user-level hooks?")
	if err != nil {
		fmt.Fprintf(errW, "  Could not ask: %v\n  Run `%s` to switch.\n", err, command)
		return
	}
	if !proceed {
		return
	}
	switch err := switchClaudeCaptureToPlugin(ctx, w, errW); {
	case errors.Is(err, errClaudeHooksStillInstalled):
		fmt.Fprintf(w, "  Partly switched: Entire's user-level hooks are still installed and keep recording; run `%s` again.\n", command)
	case errors.Is(err, context.Canceled):
	case err != nil:
		fmt.Fprintf(errW, "  Could not switch: %v\n", err)
	default:
		fmt.Fprintln(w, "  ✓ Fixed: Claude Code sessions are recorded by the Entire plugin")
	}
}
