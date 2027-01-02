package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// userLevelHookSessionStartWarning is the SessionStart notice for an agent
// whose user-level hooks need the user's attention, such as Codex hooks
// awaiting approval in /hooks. Only with global enable on: otherwise there
// are no user-level hooks to report.
func userLevelHookSessionStartWarning(ctx context.Context, ag agent.Agent) string {
	installer, ok := agent.AsUserHookInstaller(ag)
	if !ok || !settings.UserTierEnablesEverywhere(ctx) {
		return ""
	}
	report := installer.InspectUserHooks(ctx)
	if report.State != agent.UserHooksCurrent && report.State != agent.UserHooksOutdated {
		return ""
	}
	return strings.Join(report.Notes, " ")
}

// checkUserLevelHooks is doctor's report of every agent's user-level hooks,
// which global enable installs: where they are, whether they match this CLI,
// and agent-specific findings (Codex approval in /hooks). Report-only: the
// next command with global enable on rewrites an outdated user-level copy.
func checkUserLevelHooks(cmd *cobra.Command) {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	if err := settings.UserSettingsReadError(ctx); err != nil {
		fmt.Fprintf(w, "Entire user settings: UNREADABLE: %v\n", err)
		fmt.Fprintln(w, "  global_enable and repos entries there are ignored, and its user_redaction rules are not applied, until the file is fixed.")
		return
	}
	if !settings.UserTierEnablesEverywhere(ctx) {
		return
	}
	rewriter := userHookRewriter()
	installed := false
	for _, installer := range userHookInstallers() {
		report := installer.InspectUserHooks(ctx)
		if report.State == agent.UserHooksViaPlugin {
			if state, ok := pluginCaptureState(ctx, installer, false); ok {
				writeUserHooksViaPluginReport(w, installer, report, state)
			}
			continue
		}
		if userHooksBesidePlugin(installer, report) {
			writeUserHooksBesidePluginReport(w, installer, report)
			installed = true
			continue
		}
		writeUserHookReport(w, installer, report, rewriter)
		installed = installed || report.State == agent.UserHooksCurrent || report.State == agent.UserHooksOutdated
	}
	if installed {
		writeHookBinaryReport(w, inspectHookBinary(ctx, true))
	}
}

// userHookRewriter names what rewrites outdated user-level hooks: any entire
// command, or, when they pin a binary that is not this one, a command of that
// binary (ensureGlobalEnableHooks).
func userHookRewriter() string {
	binary, err := agent.UserHookBinary()
	if err == nil && binary != "" && !isRunningBinary(binary) {
		return "the next command of " + binary
	}
	return "the next entire command"
}

// writeHookBinaryReport is doctor's line on the binary user-level hooks run.
func writeHookBinaryReport(w io.Writer, report hookBinaryReport) {
	if report.problem == "" {
		fmt.Fprintf(w, "✓ User-level hooks run %s\n", report.binary)
		return
	}
	fmt.Fprintf(w, "User-level hooks: %s\n  %s\n", report.problem, report.fix)
}

func writeUserHookReport(w io.Writer, installer agent.UserHookInstaller, report agent.UserHookReport, rewriter string) {
	name := installer.Type()
	switch report.State {
	case agent.UserHooksNotInUse:
		return
	case agent.UserHooksCurrent:
		fmt.Fprintf(w, "✓ %s user-level hooks: INSTALLED (version %d)\n", name, report.Version)
	case agent.UserHooksOutdated:
		fmt.Fprintf(w, "%s user-level hooks: OUT OF DATE (version %d); %s rewrites them\n", name, report.Version, rewriter)
	case agent.UserHooksAbsent:
		fmt.Fprintf(w, "%s user-level hooks: MISSING; %s adds them\n", name, rewriter)
	case agent.UserHooksUnavailable:
		fmt.Fprintf(w, "%s user-level hooks: NOT INSTALLED: %v\n", name, report.Err)
	case agent.UserHooksViaPlugin:
		// writeUserHooksViaPluginReport: the state alone proves nothing.
		return
	}
	writeUserHookReportDetail(w, report)
}

func writeUserHookReportDetail(w io.Writer, report agent.UserHookReport) {
	fmt.Fprintf(w, "  %s\n", report.Path)
	for _, note := range report.Notes {
		fmt.Fprintf(w, "  %s\n", note)
	}
}

// writeUserHooksViaPluginReport is doctor's line on an agent global enable
// set to record through its Entire plugin: checked only when the plugin
// records, judged for every project (checkClaudePluginCapture says more).
func writeUserHooksViaPluginReport(w io.Writer, installer agent.UserHookInstaller, report agent.UserHookReport, state agent.PluginCaptureState) {
	if state.Recording() {
		fmt.Fprintf(w, "✓ %s user-level hooks: NONE; the Entire plugin records its sessions\n", installer.Type())
	} else {
		fmt.Fprintf(w, "%s user-level hooks: NONE; set to record through the Entire plugin, %s (see Claude Code capture below)\n", installer.Type(), pluginCaptureProblem(state))
	}
	writeUserHookReportDetail(w, report)
}

// userHooksBesidePlugin reports user-level hooks installed for an agent whose
// capture moved to its Entire plugin (agent.PluginCaptureReporter): a removal
// failed, or another entire put them back. They record, and nothing rewrites
// them.
func userHooksBesidePlugin(installer agent.UserHookInstaller, report agent.UserHookReport) bool {
	reporter, ok := agent.AsPluginCaptureReporter(installer)
	return ok && reporter.CapturesThroughPlugin() &&
		(report.State == agent.UserHooksCurrent || report.State == agent.UserHooksOutdated)
}

// writeUserHooksBesidePluginReport is doctor's line on user-level hooks left
// beside the plugin (userHooksBesidePlugin).
func writeUserHooksBesidePluginReport(w io.Writer, installer agent.UserHookInstaller, report agent.UserHookReport) {
	fmt.Fprintf(w, "%s user-level hooks: STILL INSTALLED BESIDE THE ENTIRE PLUGIN (version %d); %s\n", installer.Type(), report.Version, claudeHooksBesidePluginFix)
	writeUserHookReportDetail(w, report)
}

// claudeHooksBesidePluginFix is what to do about Claude Code user-level hooks
// left beside the plugin.
const claudeHooksBesidePluginFix = "they keep recording and are not updated; run `entire enable --global --" + flagClaudeCapture + "=" + claudeCapturePlugin + "` to remove them"

// pluginCaptureState judges an agent global enable set to record through its
// Entire plugin; inRepo judges for the working directory's repository too.
// ok is false for an agent without plugin capture (no
// agent.PluginCaptureReporter): there is no plugin to judge, so callers
// report no plugin capture for it, whatever its user-level report says.
func pluginCaptureState(ctx context.Context, installer agent.UserHookInstaller, inRepo bool) (agent.PluginCaptureState, bool) {
	reporter, ok := agent.AsPluginCaptureReporter(installer)
	if !ok {
		return "", false
	}
	return reporter.PluginCaptureStatus(ctx, inRepo), true
}

// pluginCaptureProblem says why a plugin set to record does not.
func pluginCaptureProblem(state agent.PluginCaptureState) string {
	switch state {
	case agent.PluginCaptureNotSeen:
		return "which has not run lately"
	case agent.PluginCaptureOffForUser:
		return "which is off for your user"
	case agent.PluginCaptureOffInProject:
		return "which is turned off in this project"
	case agent.PluginCaptureRecording:
	}
	return "which records its sessions"
}

// statusAgents is what status lists: the agents with this repository's own
// Entire hooks, and, with global enable on, those with user-level hooks,
// those of them whose project hooks here take over (shadowed), those global
// enable records through the agent's own Entire plugin instead, and those set
// to record through it whose plugin does not (pluginIdle).
type statusAgents struct {
	project, userLevel, shadowed, plugin []string
	pluginIdle                           []statusPluginIdle
}

// statusPluginIdle is an agent set to record through its plugin that does
// not, as a display name, and why; coveredByProject as in pluginIdleAgent.
type statusPluginIdle struct {
	name             string
	state            agent.PluginCaptureState
	coveredByProject bool
}

// resolveStatusAgents finds status's agents, as display names.
func resolveStatusAgents(ctx context.Context) statusAgents {
	scopes := withGrokBot(ctx, resolveAgentHookScopes(ctx))
	return statusAgents{
		project:    agentDisplayNames(scopes.project),
		userLevel:  agentDisplayNames(scopes.userLevel),
		shadowed:   agentDisplayNames(scopes.shadowed(ctx)),
		plugin:     agentDisplayNames(scopes.plugin),
		pluginIdle: scopes.pluginIdleDisplay(),
	}
}

// pluginIdleDisplay is pluginIdle with display names.
func (s agentHookScopes) pluginIdleDisplay() []statusPluginIdle {
	var idle []statusPluginIdle
	for _, a := range s.pluginIdle {
		idle = append(idle, statusPluginIdle{name: agentDisplayName(a.name), state: a.state, coveredByProject: a.coveredByProject})
	}
	return idle
}

// pluginCaptureStates is status --json's plugin_capture_state: each agent
// set to record through its plugin, by display name, with whether it does.
func (a statusAgents) pluginCaptureStates() map[string]string {
	if len(a.plugin) == 0 && len(a.pluginIdle) == 0 {
		return nil
	}
	states := make(map[string]string, len(a.plugin)+len(a.pluginIdle))
	for _, name := range a.plugin {
		states[name] = string(agent.PluginCaptureRecording)
	}
	for _, idle := range a.pluginIdle {
		states[idle.name] = string(idle.state)
	}
	return states
}

// agentHookScopes is which agents have this repository's own Entire hooks
// (project), which have user-level ones that global enable installed, which
// global enable records through the agent's Entire plugin (plugin; they have
// no user-level hooks), and which it is set to record through the plugin
// that does not record them (pluginIdle: the plugin has not run lately, or is
// off for the user or in this project).
type agentHookScopes struct {
	project, userLevel, plugin []types.AgentName
	pluginIdle                 []pluginIdleAgent
}

// pluginIdleAgent is an agent set to record through its plugin that does
// not, and why. coveredByProject marks a plugin this project turns off
// (PluginCaptureOffInProject) whose own Entire hooks here are every hook the
// plugin would run (agent.PluginCaptureReporter.ProjectHooksComplete), so
// the project's sessions are still recorded in full, by those hooks, and the agent is listed among the
// project's (addPluginAgent); the state stays the plugin's own.
type pluginIdleAgent struct {
	name             types.AgentName
	state            agent.PluginCaptureState
	coveredByProject bool
}

// shadowed lists the agents with user-level hooks whose project hooks here
// take over from them: the agent's own ProjectHooksSupersede (or, for a
// generated file that steps aside itself, ProjectCopySupersedes), the predicate
// its user-level hooks step aside on, not merely a project install existing
// (a Claude Code project install missing some events leaves the user-level
// hooks running for those).
func (s agentHookScopes) shadowed(ctx context.Context) []types.AgentName {
	var shadowed []types.AgentName
	for _, name := range s.userLevel {
		if !slices.Contains(s.project, name) {
			continue
		}
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		if installer, ok := agent.AsUserHookInstaller(ag); ok && installer.ProjectHooksSupersede(ctx) {
			shadowed = append(shadowed, name)
		} else if copier, ok := agent.AsProjectCopySuperseder(ag); ok && copier.ProjectCopySupersedes(ctx) {
			shadowed = append(shadowed, name)
		}
	}
	return shadowed
}

// resolveAgentHookScopes finds every scope, for the repository the command
// runs in. User-level hooks are inspected only with global enable on. In a
// repository at the home directory an agent's user-level hook file can be the
// very file its project hooks would be in; that install is the user-level
// one, not the repository's.
func resolveAgentHookScopes(ctx context.Context) agentHookScopes {
	return resolveAgentHookScopesIn(ctx, true)
}

// resolveAgentHookScopesIn is resolveAgentHookScopes; inRepo false judges
// plugin capture for every project rather than this repository (`entire
// status --global`, which scans no repository).
func resolveAgentHookScopesIn(ctx context.Context, inRepo bool) agentHookScopes {
	scopes := agentHookScopes{project: GetAgentsWithHooksInstalled(ctx)}
	if !settings.UserTierEnablesEverywhere(ctx) {
		return scopes
	}
	root, rootErr := paths.WorktreeRoot(ctx)
	for _, installer := range userHookInstallers() {
		report := installer.InspectUserHooks(ctx)
		if report.State == agent.UserHooksViaPlugin {
			if state, ok := pluginCaptureState(ctx, installer, inRepo && rootErr == nil); ok {
				addPluginAgent(ctx, &scopes, installer, state)
			}
			continue
		}
		if report.State != agent.UserHooksCurrent && report.State != agent.UserHooksOutdated {
			continue
		}
		scopes.userLevel = append(scopes.userLevel, installer.Name())
		if locator, ok := agent.AsHookConfigLocator(installer); ok && rootErr == nil &&
			sameFile(filepath.Join(root, locator.HookConfigRelPath()), report.Path) {
			scopes.project = slices.DeleteFunc(slices.Clone(scopes.project), func(n types.AgentName) bool { return n == installer.Name() })
		}
	}
	return scopes
}

// addPluginAgent files an agent set to record through its plugin by whether
// the plugin records it, noting for a plugin this project turns off whether
// the project's own hooks are the full set the plugin would run
// (agent.PluginCaptureReporter.ProjectHooksComplete). Such an agent is also
// listed among the project's: the project install scan
// (GetAgentsWithHooksInstalled) reads only the repository's own hook file, so
// a full set in a personal settings file (Claude Code's
// .claude/settings.local.json) or the launch directory's would otherwise
// appear nowhere, while doctor, which asks the same question, gives it a
// check mark.
func addPluginAgent(ctx context.Context, s *agentHookScopes, installer agent.UserHookInstaller, state agent.PluginCaptureState) {
	name := installer.Name()
	if state.Recording() {
		s.plugin = append(s.plugin, name)
		return
	}
	covered := state == agent.PluginCaptureOffInProject && projectHooksComplete(ctx, installer)
	if covered && !slices.Contains(s.project, name) {
		s.project = append(slices.Clone(s.project), name)
	}
	s.pluginIdle = append(s.pluginIdle, pluginIdleAgent{name: name, state: state, coveredByProject: covered})
}

// projectHooksComplete reports whether the project's own hooks for the agent
// are the full set its plugin would run; false for an agent without plugin
// capture.
func projectHooksComplete(ctx context.Context, installer agent.UserHookInstaller) bool {
	reporter, ok := agent.AsPluginCaptureReporter(installer)
	return ok && reporter.ProjectHooksComplete(ctx)
}

// sameFile reports whether a and b name one existing file, however spelled
// (a symlinked temp or home directory included).
func sameFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}
