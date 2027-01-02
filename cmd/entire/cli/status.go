package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	checkpointremote "github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/stringutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"

	"github.com/spf13/cobra"
)

type headLinkage struct {
	commitHash    string
	checkpointIDs []string
}

func newStatusCmd() *cobra.Command {
	var detailed bool
	var jsonFlag bool
	var global bool

	cmd := &cobra.Command{
		Use:   cmdStatus,
		Short: "Show Entire status",
		Long:  "Show whether Entire is currently enabled or disabled",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if global {
				return runStatusGlobal(cmd.Context(), cmd.OutOrStdout(), jsonFlag)
			}
			return runStatus(cmd.Context(), cmd.OutOrStdout(), detailed, jsonFlag)
		},
	}

	cmd.Flags().BoolVar(&detailed, "detailed", false, "Show detailed status for each settings file")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&global, flagGlobal, false, "Show global enable: the agents it records, which repositories it records, and what you turned off (from your user settings)")
	cmd.MarkFlagsMutuallyExclusive("detailed", "json")
	cmd.MarkFlagsMutuallyExclusive("detailed", flagGlobal)

	return cmd
}

// noWorkTreeStatus is status's report for a bare repository, such as the root
// of a bare-clone layout: agent hooks fired there record only for a session
// that started in one of the repository's worktrees.
const noWorkTreeStatus = "repository has no work tree (a bare repository): sessions started here are not recorded; run from a worktree"

func runStatus(ctx context.Context, w io.Writer, detailed, jsonOutput bool) error {
	if jsonOutput {
		return runStatusJSON(ctx, w)
	}

	// Check if we're in a git repository
	if _, repoErr := paths.WorktreeRoot(ctx); repoErr != nil {
		if errors.Is(repoErr, paths.ErrNoWorkTree) {
			fmt.Fprintln(w, "✕ "+noWorkTreeStatus)
			return nil
		}
		fmt.Fprintln(w, "✕ not a git repository")
		return nil
	}

	if err := settings.UserSettingsReadError(ctx); err != nil {
		fmt.Fprintf(w, "  ignoring user settings: %v\n", err)
	}

	// Get absolute paths for settings files
	settingsPath, err := paths.AbsPath(ctx, EntireSettingsFile)
	if err != nil {
		settingsPath = EntireSettingsFile
	}
	localSettingsPath, err := paths.AbsPath(ctx, EntireSettingsLocalFile)
	if err != nil {
		localSettingsPath = EntireSettingsLocalFile
	}

	// Check which settings files exist
	projectExists, localExists, err := settings.FilesPresent(ctx)
	if err != nil {
		return err //nolint:wrapcheck // already contextual; a bare %w only changes the concrete type
	}

	if !projectExists && !settings.IsSetUpAny(ctx) {
		fmt.Fprintln(w, "○ not set up (run `entire enable` to get started)")
		if strategy.AnyGitHookInstalled(ctx) {
			fmt.Fprintln(w, "  "+leftoverGitHooksHint)
		}
		return nil
	}

	sty := newStatusStyles(w)

	if detailed {
		return runStatusDetailed(ctx, w, sty, settingsPath, localSettingsPath, projectExists, localExists)
	}

	// Short output: just show the effective/merged state
	s, err := LoadEntireSettings(ctx)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	fmt.Fprintln(w, formatSettingsStatusShort(ctx, s, sty))
	writeRefusedAgentHomes(w)
	writeUserSettingsRejections(w, s)
	writeEffectiveRedaction(w, s, settings.LoadUserRedactionHere(ctx), "  ")
	writeRepoEnabledConflict(ctx, w)
	writeCommittedKeysIgnoredForGlobalEnable(w, s)
	writeUncoveredAgents(ctx, w, s)
	if s.Enabled {
		writeActiveSessions(ctx, w, sty)
	}
	writeAgentHelpHint(w, sty)

	return nil
}

// enabledByGlobal is status --json's enabled_by for a repository on only
// through global enable.
const enabledByGlobal = "global"

// writeUserSettingsRejections names each part of the user settings file that
// was dropped. Nothing else says so, and the user can see the setting in their
// own file.
func writeUserSettingsRejections(w io.Writer, s *settings.EntireSettings) {
	for _, reason := range s.UserLayerRejections() {
		fmt.Fprintf(w, "  ignoring user setting: %s\n", reason)
	}
}

// writeUncoveredAgents names, in a repository on only through global enable,
// the detected agents global enable does not record.
func writeUncoveredAgents(ctx context.Context, w io.Writer, s *EntireSettings) {
	if uncovered := statusUncoveredAgents(ctx, s); len(uncovered) > 0 {
		fmt.Fprintln(w, "  ! "+uncoveredAgentsAdvice(uncovered))
	}
}

// statusUncoveredAgents is uncoveredDetectedAgents for a repository on only
// through global enable, and nil anywhere else: a repository the developer
// enabled has the agents they chose.
func statusUncoveredAgents(ctx context.Context, s *EntireSettings) []string {
	if !s.Enabled || !s.EnabledOnlyByGlobal() {
		return nil
	}
	return uncoveredDetectedAgents(ctx)
}

// writeRepoEnabledConflict warns when an origin-keyed and a path-keyed `repos`
// entry both name this repository and disagree on `enabled`. The path entry
// wins, which a developer who wrote both may not expect.
func writeRepoEnabledConflict(ctx context.Context, w io.Writer) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	originKey, pathKey, ok := settings.RepoEnabledConflict(ctx, root)
	if !ok {
		return
	}
	fmt.Fprintf(w, "  ! user settings: repos[%q] and repos[%q] disagree on enabled; the path entry %q applies\n",
		originKey, pathKey, pathKey)
}

// writeRefusedAgentHomes names every agent relocation variable Entire refuses.
// Printed in the short output too, not only --detailed: the refusal breaks
// resume and attach for that agent and silently drops it from transcript-owner
// matching, and nothing else in a default run says so.
func writeRefusedAgentHomes(w io.Writer) {
	for _, err := range agent.RefusedRelocationEnvVars() {
		fmt.Fprintf(w, "  ignoring agent home: %v\n", err)
	}
}

// writeCommittedKeysIgnoredForGlobalEnable names the committed settings a
// repository the developer never claimed (on through global enable) does not
// apply. Without it a
// setting the user can read in .entire/settings.json is silently inert.
func writeCommittedKeysIgnoredForGlobalEnable(w io.Writer, s *EntireSettings) {
	if keys := s.CommittedKeysIgnoredForGlobalEnable(); len(keys) > 0 {
		fmt.Fprintf(w, "  ignoring %s from %s: you have not enabled this repository yourself (run 'entire enable' here to use them)\n",
			strings.Join(keys, ", "), EntireSettingsFile)
	}
}

// agentHelpCommand is the invocation a coding agent runs to get machine-readable
// usage. It is surfaced both in the human status footer (writeAgentHelpHint) and
// in `entire status --json` (statusJSON.AgentHelp), so no-channel agents (Cursor,
// Copilot CLI, Factory Droid) can discover entire's surface by reading
// either output.
const agentHelpCommand = "entire agent-help"

// writeAgentHelpHint prints a one-line pointer at `entire agent-help` for coding
// agents that have no context-injection channel (Cursor, Copilot CLI, Factory
// Droid) and so discover entire's surface only by reading command output.
func writeAgentHelpHint(w io.Writer, sty statusStyles) {
	fmt.Fprintln(w, sty.render(sty.dim, "Agents: run `"+agentHelpCommand+"` for machine-readable usage."))
}

// runStatusDetailed shows the effective status plus detailed status for each settings file.
func runStatusDetailed(ctx context.Context, w io.Writer, sty statusStyles, settingsPath, localSettingsPath string, projectExists, localExists bool) error {
	// First show the effective/merged status
	effectiveSettings, err := LoadEntireSettings(ctx)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}
	fmt.Fprintln(w, formatSettingsStatusShort(ctx, effectiveSettings, sty))
	writeRefusedAgentHomes(w)
	writeUserSettingsRejections(w, effectiveSettings)
	writeEffectiveRedaction(w, effectiveSettings, settings.LoadUserRedactionHere(ctx), "  ")
	writeRepoEnabledConflict(ctx, w)
	writeCommittedKeysIgnoredForGlobalEnable(w, effectiveSettings)
	writeUncoveredAgents(ctx, w, effectiveSettings)
	fmt.Fprintln(w) // blank line

	// Show project settings if it exists
	if projectExists {
		projectSettings, err := settings.LoadFromFile(settingsPath)
		if err != nil {
			return fmt.Errorf("failed to load project settings: %w", err)
		}
		fmt.Fprintln(w, formatSettingsStatus("Project", projectSettings, sty))
	}

	// An external_agents grant the loader refused. The user can see the
	// setting in their file and has no other way to learn it is inert:
	// discovery simply does not run, and the agent never appears.
	if reason, rejected := effectiveSettings.ExternalAgentsRejection(); rejected {
		fmt.Fprintf(w, "  external_agents is ignored: %s\n  move it to %s, and keep that file out of version control\n",
			reason, settings.EntireSettingsLocalFile)
	}

	// Same reasoning for allow_symlinked_agent_dirs: a refused grant and a
	// setting nobody wrote both end in Entire refusing the link, so without
	// this the two are indistinguishable from the outside.
	if reason, rejected := effectiveSettings.SymlinkedAgentDirsRejection(); rejected {
		fmt.Fprintf(w, "  allow_symlinked_agent_dirs is ignored: %s\n  move it to %s, and keep that file out of version control\n",
			reason, settings.EntireSettingsLocalFile)
	}

	// And say what IS being followed. A link Entire writes through is worth
	// stating plainly every time, not only when something is wrong with it.
	//
	// FollowedSymlinkedDirs, not VouchedSymlinkedDirs: the latter is the
	// configuration, and a vouched path that is an ordinary directory, absent,
	// or a dangling link is not something Entire is following. Scoped to this
	// worktree too, so the report can never name links followed somewhere else.
	if repoRoot, rootErr := paths.WorktreeRoot(ctx); rootErr == nil {
		if followed := agent.FollowedSymlinkedDirs(repoRoot); len(followed) > 0 {
			fmt.Fprintf(w, "  Following symlinked agent directories: %s\n", strings.Join(followed, ", "))
		}
	}

	// Show local settings if it exists. LoadFromFile is ungated, so this
	// renders the file's own contents — say so when the loader ignored them,
	// or the display contradicts the settings actually in effect.
	if localExists {
		localSettings, err := settings.LoadFromFile(localSettingsPath)
		if err != nil {
			return fmt.Errorf("failed to load local settings: %w", err)
		}
		label := "Local"
		if effectiveSettings.LocalLayerRejection() != "" {
			label = "Local (ignored)"
		}
		fmt.Fprintln(w, formatSettingsStatus(label, localSettings, sty))
		if reason := effectiveSettings.LocalLayerRejection(); reason != "" {
			fmt.Fprintf(w, "  %s\n  fix with: git rm --cached %s\n", reason, settings.EntireSettingsLocalFile)
		}
	}

	if effectiveSettings.Enabled {
		writeActiveSessions(ctx, w, sty)
	}
	writeAgentHelpHint(w, sty)

	return nil
}

// writeCheckpointBackendLine writes the checkpoint backend in effect and where
// it came from, when it resolves.
func writeCheckpointBackendLine(ctx context.Context, b *strings.Builder, sty statusStyles) {
	if backend, source, ok := checkpointBackendInEffect(ctx); ok {
		b.WriteString("\n")
		b.WriteString(sty.render(sty.dim, "  Checkpoint backend · "))
		b.WriteString(backend + " (" + checkpointBackendSourceText(source) + ")")
	}
}

// formatSettingsStatusShort formats a short settings status line.
// Output format: "● Enabled · branch main" or "○ Disabled · branch main"
// (the branch segment is appended whenever it can be resolved).
func formatSettingsStatusShort(ctx context.Context, s *EntireSettings, sty statusStyles) string {
	var b strings.Builder

	if s.Enabled {
		b.WriteString(sty.render(sty.green, "●"))
		b.WriteString(" ")
		b.WriteString(sty.render(sty.bold, "Enabled"))
		// A committed `enabled: true` reads as normally enabled under global
		// enable (EnabledOnlyByGlobal); a folder rule is always named.
		if label := broadRuleLabel(s); label != "" && (s.EnabledOnlyByGlobal() || s.RepoRule().Source == settings.RuleFolder) {
			b.WriteString(" (" + label + ")")
		}
	} else if reason := s.NotRecordedReason(); reason != "" {
		b.WriteString(sty.render(sty.red, "○"))
		b.WriteString(" ")
		b.WriteString(sty.render(sty.bold, "Not recorded"))
		b.WriteString(" (" + tuiutil.SanitizeDisplayText(reason) + ")")
	} else {
		b.WriteString(sty.render(sty.red, "○"))
		b.WriteString(" ")
		b.WriteString(sty.render(sty.bold, "Disabled"))
	}

	// Resolve branch from repo root
	if repoRoot, err := paths.WorktreeRoot(ctx); err == nil {
		if branch := resolveWorktreeBranch(ctx, repoRoot); branch != "" {
			b.WriteString(sty.render(sty.dim, " · "))
			b.WriteString("branch ")
			b.WriteString(sty.render(sty.cyan, branch))
		}
	}

	b.WriteString(inspectCodexCloud(ctx, s.Enabled).statusLine())

	// Show enabled agents
	if s.Enabled {
		writeStatusAgentLines(ctx, &b, resolveStatusAgents(ctx), sty)

		// Warn when installed hooks are out of date. Status stays read-only and
		// points to doctor rather than `entire enable --force`: doctor offers to
		// add missing hooks and timeouts in place, while --force rebuilds every
		// Entire hook and drops the timeouts and fields the user set on them.
		for _, name := range OutdatedHookAgents(ctx) {
			ag, err := agent.Get(name)
			if err != nil {
				continue
			}
			b.WriteString("\n")
			b.WriteString(sty.render(sty.yellow, "  ! "+string(ag.Type())+" hooks out of date"))
			b.WriteString(sty.render(sty.dim, " · run 'entire doctor'"))
		}
		if warning := codexStatusWarning(inspectCodexHookIssue(ctx)); warning != "" {
			b.WriteString("\n")
			b.WriteString(sty.render(sty.yellow, "  ! "+warning))
		}
		// Shadow branches older versions left behind hold raw working-tree
		// snapshots and are no longer removed automatically; surface them so
		// they are not pushed or kept by accident.
		if n := legacyShadowBranchCount(ctx); n > 0 {
			b.WriteString("\n")
			b.WriteString(sty.render(sty.yellow, "  ! "+pluralCount(n, "legacy shadow branch", "legacy shadow branches")))
			b.WriteString(sty.render(sty.dim, " · run 'entire doctor'"))
		}
	}

	// The backend in effect, then where checkpoint data syncs (the single
	// elected remote) and how many checkpoints have not reached it yet.
	// Local-only computation.
	if s.Enabled {
		writeCheckpointBackendLine(ctx, &b, sty)
		writeCheckpointSyncLines(ctx, &b, s, sty)
	}

	if s.Enabled {
		writeSecretScannersLine(&b, s, sty)
		writeSessionIntentLine(ctx, &b, s, sty)
		writeOverlapCheckLine(&b, s, sty)
	}

	// Show review status for HEAD's checkpoint, if any.
	if reviewed, meta := headHasReviewCheckpoint(ctx); reviewed {
		b.WriteString("\n")
		b.WriteString(sty.render(sty.dim, "  Review · "))
		b.WriteString("reviewed (")
		b.WriteString(meta)
		b.WriteString(")")
	}

	// Show investigation status for HEAD's checkpoint, if any. Review and
	// investigation can both be true on the same checkpoint, so we render
	// both lines independently rather than gating one on the other.
	if investigated, meta := headHasInvestigateCheckpoint(ctx); investigated {
		b.WriteString("\n")
		b.WriteString(sty.render(sty.dim, "  Investigation · "))
		b.WriteString("investigated (")
		b.WriteString(meta)
		b.WriteString(")")
	}

	return b.String()
}

// nonDefaultSecretScanners reports the enabled engines (betterleaks, then
// goredact) when the selection differs from the default (betterleaks only);
// nil otherwise. Both disabled is unreachable via these callers:
// validateScannerSettings fail-closes merged settings before status loads them.
func nonDefaultSecretScanners(s *EntireSettings) []string {
	if s.BetterleaksEnabled() && !s.GoredactEnabled() {
		return nil
	}
	var parts []string
	if s.BetterleaksEnabled() {
		parts = append(parts, "betterleaks")
	}
	if s.GoredactEnabled() {
		parts = append(parts, "goredact")
	}
	return parts
}

// writeStatusAgentLines is status's agent lines: this repository's own,
// those with user-level hooks, those the Entire plugin records, a warning for
// each set to record through the plugin that it does not (none for a plugin
// this project turns off whose own hooks are every hook it would run), and those whose
// project hooks take over from user-level ones.
func writeStatusAgentLines(ctx context.Context, b *strings.Builder, agents statusAgents, sty statusStyles) {
	writeAgentLine := func(label string, names []string) {
		if len(names) == 0 {
			return
		}
		b.WriteString("\n")
		b.WriteString(sty.render(sty.dim, "  "+label+" · "))
		b.WriteString(strings.Join(names, ", "))
	}
	writeAgentLine("Agents", agents.project)
	if len(agents.userLevel) > 0 {
		writeUserLevelHooksLine(ctx, b, agents.userLevel, sty)
	}
	writeAgentLine("Recorded by the Entire plugin", agents.plugin)
	for _, idle := range agents.pluginIdle {
		if idle.coveredByProject {
			// The project's own hooks are the full set; they are listed
			// under Agents, so the plugin being off here costs nothing.
			continue
		}
		b.WriteString("\n")
		b.WriteString(sty.render(sty.yellow, "  ! "+idle.name+": set to record through the Entire plugin, "+pluginCaptureProblem(idle.state)))
		b.WriteString(sty.render(sty.dim, " · run 'entire doctor'"))
	}
	writeAgentLine("Project hooks take over from user-level hooks", agents.shadowed)
}

// writeUserLevelHooksLine is status's line on the agents with user-level
// hooks and the binary they run, with a warning when that binary is wrong.
func writeUserLevelHooksLine(ctx context.Context, b *strings.Builder, agents []string, sty statusStyles) {
	b.WriteString("\n")
	b.WriteString(sty.render(sty.dim, "  User-level hooks · "))
	b.WriteString(strings.Join(agents, ", "))
	binary := inspectHookBinary(ctx, false)
	if binary.binary != "" {
		b.WriteString(sty.render(sty.dim, " · run "))
		b.WriteString(binary.binary)
	}
	if binary.problem != "" {
		b.WriteString("\n")
		b.WriteString(sty.render(sty.yellow, "  ! user-level hooks: "+binary.summary))
		b.WriteString(sty.render(sty.dim, " · run 'entire doctor'"))
	}
}

func writeSecretScannersLine(b *strings.Builder, s *EntireSettings, sty statusStyles) {
	parts := nonDefaultSecretScanners(s)
	if len(parts) == 0 {
		return
	}
	b.WriteString("\n")
	b.WriteString(sty.render(sty.dim, "  Secret scanners · "))
	b.WriteString(strings.Join(parts, ", "))
}

// writeSessionIntentLine says whether session intent is on, so users who see
// their agent echo an Entire-Session-Intent line can find out why, and users
// who turned it off can confirm it. "On" also names any agent whose hooks
// here cannot send it; the hooks-out-of-date line names the fix.
func writeSessionIntentLine(ctx context.Context, b *strings.Builder, s *EntireSettings, sty statusStyles) {
	b.WriteString("\n")
	b.WriteString(sty.render(sty.dim, "  Session intent · "))
	if !s.IsSessionIntentEnabled() {
		b.WriteString("off")
		if by := s.SessionIntentOffBy(); by != "" {
			b.WriteString(sty.render(sty.dim, " (turned off by "+by+")"))
		}
		return
	}
	b.WriteString("on")
	if unsent := sessionIntentUnsentAgents(ctx); len(unsent) > 0 {
		b.WriteString(", not sent live from " + strings.Join(agentDisplayNames(unsent), ", ") + " (hooks out of date)")
	}
}

// overlapCheckIntentOff is why a chosen overlap check does not run.
const overlapCheckIntentOff = "session intent is off"

// writeOverlapCheckLine says whether the overlap check is on, and what turned
// it off when something did. A check turned on that cannot run because session
// intent is off says so rather than plain "off".
func writeOverlapCheckLine(b *strings.Builder, s *EntireSettings, sty statusStyles) {
	b.WriteString("\n")
	b.WriteString(sty.render(sty.dim, "  Overlap check · "))
	switch {
	case s.IsOverlapCheckEnabled():
		b.WriteString("on")
	case s.OverlapCheckChosen():
		b.WriteString("on, but " + overlapCheckIntentOff)
	default:
		b.WriteString("off")
		if by := s.OverlapCheckBy(); by != "" {
			b.WriteString(sty.render(sty.dim, " (turned off by "+by+")"))
		}
	}
}

// overlapCheckOffBy is what keeps the overlap check from running: the setting
// that turned it off, or session intent being off. "" when it runs, and when
// it is off only by default.
func overlapCheckOffBy(s *EntireSettings) string {
	switch {
	case s.IsOverlapCheckEnabled():
		return ""
	case s.OverlapCheckChosen():
		return overlapCheckIntentOff
	default:
		return s.OverlapCheckBy()
	}
}

// formatSettingsStatus formats a settings status line with source prefix.
// Output format: "Project · enabled" or "Local · disabled"
func formatSettingsStatus(prefix string, s *EntireSettings, sty statusStyles) string {
	var b strings.Builder
	b.WriteString(sty.render(sty.bold, prefix))
	b.WriteString(sty.render(sty.dim, " · "))

	if s.Enabled {
		b.WriteString("enabled")
	} else {
		b.WriteString("disabled")
	}

	return b.String()
}

// checkpointSyncSourceDedicated is synthesized by the status layer when a
// structured checkpoint_remote resolves to a dedicated store. It is never
// returned by strategy.ResolveCheckpointSyncRemote — the resolver's contract
// stays pure "which configured git remote" (spec Unit 1).
const checkpointSyncSourceDedicated = "dedicated"

// checkpointSyncInfo is the single shared computation behind both the text and
// JSON checkpoint-sync sections of `entire status`, so the two outputs cannot
// drift. Everything here reads local state only (settings, .git/config, local
// refs, the push queue) — status must stay network-free.
type checkpointSyncInfo struct {
	// PushDisabled reflects the explicit automatic-push setting, not every
	// possible reason checkpoint sync might fail.
	//
	// It suppresses nothing else in this struct, because nothing else is a
	// push promise: reads keep working (push_sessions gates only the pre-push
	// hook), the unpushed count is the only signal that checkpoint data is
	// not reaching the elected destination, and the remote-configuration
	// diagnostics explain read behavior too.
	//
	// What it does instead is switch the QUESTION these fields answer, from
	// "where would checkpoints go" to "where do they come from" — so it
	// changes more than phrasing. With a checkpoint_remote configured, the
	// verdict behind Remote and Source is then the FETCH side's rather than
	// the push side's, and in a repo whose two URLs have different owners
	// that is a different VALUE, not a different wording. (With none
	// configured both answer the elected remote, and only the wording
	// differs.) ReadFallback and ReadSourceUnknown exist only while it is
	// set.
	PushDisabled bool
	// Remote is the elected git remote name, or the org/repo slug in
	// dedicated checkpoint_remote mode. Empty when nothing resolved: no
	// remotes configured, or the fail-closed case — except that with pushing
	// disabled a failed election can still leave the dedicated slug here,
	// since reads fail open and the store may serve them with nothing
	// elected.
	Remote string
	// Source is config|observed|default|sole|first (resolver values) or
	// "dedicated".
	Source string
	// Err is the fail-closed misconfiguration message from the resolver.
	Err string
	// ReadSourceUnknown reports that the fetch-side probe failed, so nothing
	// is known about where reads resolve and no read source is named. Set
	// only while pushing is disabled, where that probe is consulted at all.
	ReadSourceUnknown bool
	// ReadFallback is the remote checkpoint READS fall open to when the
	// election failed, so Err is set and nothing was elected. Deliberately
	// not folded into Remote: that field means "the elected remote", and on
	// this path there is none — reporting a fallback there would misstate
	// checkpoint_sync_remote to JSON consumers.
	//
	// TWO preconditions, and its absence means whichever did not hold.
	// Pushing must be disabled — with pushing enabled the headline is the
	// broken setting and the user's next move is to fix it, so that output is
	// left as it was. And the dedicated store must not be what serves reads:
	// a configured checkpoint_remote the fetch side confirms is reported
	// through Remote/Source instead (this field names a git remote), and a
	// failed probe through ReadSourceUnknown. So empty does NOT mean "reads
	// fall open to nothing".
	ReadFallback string
	// Unpushed approximates checkpoints not yet on the sync destination; 0
	// when none, when counting failed, or when the count would be a lie
	// (dedicated URL mode on the git-branch backend).
	Unpushed int
	// PushPolicy is the clone's checkpoint push policy, empty when
	// PushPolicyErr reports it could not be read: an unreadable policy is
	// neither value, and git push uploads nothing while it lasts.
	PushPolicy    settings.CheckpointPushPolicy
	PushPolicyErr string
	// IgnoredRemote and IgnoredReason report a configured checkpoint_remote
	// that the ownership check rejected as inherited with the clone. Both
	// reads and pushes then fall back to the elected remote, and status is
	// where a user finds out why.
	IgnoredRemote string
	IgnoredReason string
	// IgnoredDisproved marks a rejection where a remote named a different
	// owner — the fork case, where checkpoints landing on the elected remote is
	// the intended outcome — so it renders as information, not a warning. False
	// for an unprovable owner, which only the user can settle.
	IgnoredDisproved bool
	// IgnoredReasonIsReadSide marks the push-disabled report, which comes from
	// the fetch side's verdict rather than ownership, so it names no verdict.
	IgnoredReasonIsReadSide bool
	// IgnoredRemedy is the command that claims the ignored store for this
	// clone, empty only when the configured entry is too malformed to name
	// one. Carried rather than rebuilt at render time so the text and the
	// JSON cannot offer different fixes.
	IgnoredRemedy string
	// Malformed describes a checkpoint_remote entry that is present but
	// unusable (settings.MalformedCheckpointRemote), so checkpoints use the
	// elected remote as if none were configured. Empty when the entry is
	// absent or usable. Unsanitized: it quotes a repository-controlled value.
	Malformed string
}

// dedicatedCheckpointStoreInUse reports whether the status line should name
// the configured checkpoint_remote, asking the side that line describes: the
// fetch side when pushing is disabled, PushURL otherwise. done means info is
// already complete and the caller returns it as is: the read probe failed
// (ReadSourceUnknown), or pre-push withholds checkpoints (Err).
func dedicatedCheckpointStoreInUse(ctx context.Context, s *EntireSettings, electedName string, info *checkpointSyncInfo) (dedicated, done bool) {
	if info.PushDisabled {
		if !resolveDedicatedReadSource(ctx, s, electedName, info) {
			return false, false
		}
		return !info.ReadSourceUnknown, info.ReadSourceUnknown
	}
	_, enabled, err := checkpointremote.PushURL(ctx, electedName)
	if errors.Is(err, checkpointremote.ErrCheckpointRemoteUnroutable) {
		// Pre-push withholds checkpoints rather than falling soft to the
		// elected remote, so naming that remote would misstate where they go.
		info.Err = err.Error()
		return false, true
	}
	// The push side may fall soft to the elected remote because
	// resolvePushSettings degrades the same way; the read side may not, which
	// is why resolveDedicatedReadSource distinguishes error from false and
	// this path does not need to.
	return err == nil && enabled, false
}

// resolveDedicatedReadSource records where checkpoint READS land when the
// configured checkpoint_remote is what serves them. Used by both paths that
// name a read source, so the two cannot answer the question differently — the
// asymmetry between them is what this function exists to remove.
//
// lead is the read candidate whose PUSH urls join origin in the ownership
// vote (the same identity set the push side uses, so reads land where writes
// went): the elected remote, or "" when the election failed and reads fall
// open to origin alone.
//
// Reports whether it settled the answer — the dedicated store serves reads
// (Remote/Source), or the probe failed so nothing is known
// (ReadSourceUnknown). False means reads resolve to the caller's own
// candidate, which the caller names.
func resolveDedicatedReadSource(ctx context.Context, s *EntireSettings, lead string, info *checkpointSyncInfo) bool {
	cr := s.GetCheckpointRemote()
	if cr == nil {
		return false
	}
	authoritative, err := checkpointremote.ReadsDedicatedStore(ctx, lead)
	switch {
	case err != nil:
		// Not the same as false. False means reads resolve somewhere else,
		// so the caller's candidate is the answer; an error means no read URL
		// resolves at all — reachable with a configured checkpoint_remote and
		// no remote named origin, since the dedicated derivation is from
		// origin. Naming a candidate there would report a working read source
		// for a repo whose checkpoint reads fail.
		logging.Debug(ctx, "checkpoint read source probe failed; status omits the read source",
			slog.String("error", err.Error()))
		info.ReadSourceUnknown = true
		return true
	case authoritative:
		info.Remote = cr.Repo
		info.Source = checkpointSyncSourceDedicated
		return true
	default:
		return false
	}
}

func computeCheckpointSyncInfo(ctx context.Context, s *EntireSettings) checkpointSyncInfo {
	return computeCheckpointSyncInfoCounting(ctx, s, countUnpushedCheckpointsForStatus)
}

// computeCheckpointSyncInfoCounting is computeCheckpointSyncInfo with the
// unpushed counter supplied, so a caller that already listed the outgoing
// checkpoints does not list them again.
func computeCheckpointSyncInfoCounting(ctx context.Context, s *EntireSettings, countUnpushed func(ctx context.Context, remoteName string) int) checkpointSyncInfo {
	info := checkpointSyncInfo{PushDisabled: s.IsPushSessionsDisabled()}
	// Only git-refs delivery reads the policy, so on git-branch it says nothing.
	if refs, err := primaryBackendIsRefsAfter(ctx, ""); err == nil && refs {
		if policy, err := settings.LoadCheckpointPushPolicy(ctx); err != nil {
			info.PushPolicyErr = err.Error()
		} else {
			info.PushPolicy = policy
		}
	}

	// Malformed means "falling back to the git remote", which only a
	// committed entry does. One the developer wrote is withheld instead, on
	// every path below (pushing off, no remotes, a failed election), so it is
	// decided by provenance here rather than by a later push probe. Err names
	// it; with pushing off the text words it as a configuration problem.
	if err := checkpointremote.WithheldMalformedCheckpointRemote(ctx, s); err != nil {
		info.Err = err.Error()
		return info
	}
	if checkpointremote.MalformedCommittedCheckpointRemote(ctx, s) {
		info.Malformed = s.MalformedCheckpointRemote()
	}

	elected, err := strategy.ResolveCheckpointSyncRemote(ctx)
	if err != nil {
		// Fail-closed: election could not confirm a usable checkpoint sync
		// remote. The pre-push gate is silently skipping checkpoint sync, so
		// status is the user's signal.
		// Accepted divergence: if a structured checkpoint_remote is also
		// configured, the gate's dedicated exemption may still sync checkpoint
		// data even while this fail-closed warning is shown, since there is no
		// elected remote left to probe PushURL against here.
		info.Err = err.Error()
		// Reads fail OPEN where the election failed closed (see
		// strategy.CheckpointReadRemotes), so something is probably still
		// serving them: the dedicated store when one is configured and the
		// fetch side owns it, otherwise the fail-open candidate. Each is
		// asked of its own resolver rather than reproduced here. Both re-run
		// the election, which is why this is on the error path only, and both
		// stay local-only like the rest of status.
		if info.PushDisabled && !resolveDedicatedReadSource(ctx, s, "", &info) {
			info.ReadFallback = strategy.LeadCheckpointReadRemote(ctx)
		}
		return info
	}
	if elected.Name == "" {
		return info // no remotes configured: only report disabled pushing, if set
	}

	// Dedicated checkpoint_remote mode is reported only when the direction
	// this line describes actually resolves to it; otherwise the gate applies
	// normal single-remote sync, so status reports that instead.
	//
	// Which direction that is depends on push_sessions, and the two are
	// separate questions. With pushing enabled the line names a push
	// destination, so PushURL decides, mirroring the pre-push exemption
	// (ps.hasCheckpointURL). With pushing disabled it names a READ source,
	// which is the fetch side's call. Both sides vote ownership over the same
	// identity set — origin plus the candidate's PUSH urls, never its fetch
	// url, so reads land where writes went — but the read side can still
	// decline a store for reasons the push side does not consider (an origin
	// URL that will not parse, a protocol with no checkpoint mapping), so
	// asking the wrong side can report a store reads do not use.
	//
	// Both probes are local-only; never call resolvePushSettings here — its
	// follow-up metadata fetch dials, and status must stay network-free.
	// Accepted divergence: a real push to a different named remote may derive
	// PushURL differently than this elected-remote probe does.
	if cr := s.GetCheckpointRemote(); cr != nil {
		dedicated, done := dedicatedCheckpointStoreInUse(ctx, s, elected.Name, &info)
		if done {
			return info
		}
		if dedicated {
			info.Remote = cr.Repo
			info.Source = checkpointSyncSourceDedicated
			// The unpushed counter is meaningful here only on the git-refs
			// backend (push-queue length is local and accurate). The
			// git-branch comparison is omitted: pushes to a raw URL update
			// no remote-tracking ref, so it would permanently read "all
			// unpushed".
			if cpCfg, cfgErr := settings.LoadCheckpointsConfig(ctx); cfgErr == nil && checkpoint.PrimaryIsRefs(cpCfg) {
				info.Unpushed = countUnpushed(ctx, "")
			}
			return info
		}
	}

	info.Remote = elected.Name
	info.Source = string(elected.Source)
	info.Unpushed = countUnpushed(ctx, elected.Name)
	// A configured checkpoint_remote that did not enable above is being
	// ignored. When the ownership check is what rejected it, say so: this is
	// the one trust-gate rejection a user otherwise experiences only as
	// checkpoints vanishing. Local-only, like everything else here.
	// Accepted divergence: this verdict votes on origin plus the elected
	// remote's push URLs, and so does a fetch that names a read candidate —
	// but a fetch with NO candidate votes on origin alone, so a mismatch that
	// lives only in the elected remote's push URL shows "not in use" here
	// even though such a lead-less fetch still resolves the checkpoint remote.
	// With pushing disabled, reaching here means the fetch side already
	// declined the store above (resolveDedicatedReadSource returned false).
	if r, ok := ignoredCheckpointRemote(ctx, s, elected.Name, info.PushDisabled); ok {
		info.IgnoredRemote = r.Repo
		info.IgnoredReason = r.Reason
		info.IgnoredDisproved = r.Verdict == checkpointremote.OwnershipDisproved
		info.IgnoredReasonIsReadSide = r.ReadSide
		info.IgnoredRemedy = r.Remedy
	}
	return info
}

// malformedCheckpointRemoteLine is the status warning for a checkpoint_remote
// entry settings rejects. The reason quotes the committed value, so it is
// stripped of escape sequences before it reaches the terminal.
func malformedCheckpointRemoteLine(reason string) string {
	return "Ignoring checkpoint_remote: " + tuiutil.SanitizeDisplayText(reason) +
		". Checkpoints use the git remote instead; fix or remove strategy_options.checkpoint_remote"
}

// IgnoredVerdict names the ownership verdict behind IgnoredRemote for --json;
// empty when nothing is ignored or the refusal was not an ownership verdict.
func (info checkpointSyncInfo) IgnoredVerdict() string {
	switch {
	case info.IgnoredRemote == "" || info.IgnoredReasonIsReadSide:
		return ""
	case info.IgnoredDisproved:
		return "disproved"
	default:
		return "unprovable"
	}
}

// countUnpushedCheckpointsForStatus counts best-effort: status must never fail
// because counting failed, so errors log at debug and read as "no counter".
func countUnpushedCheckpointsForStatus(ctx context.Context, remoteName string) int {
	n, err := strategy.CountUnpushedCheckpoints(ctx, remoteName)
	if err != nil {
		logging.Debug(ctx, "unpushed checkpoint count failed; omitting from status",
			slog.String("error", err.Error()))
		return 0
	}
	return n
}

// writeCheckpointSyncLines reports the checkpoint sync destination (and the
// unpushed counter, when non-zero) in the enabled status block, prefixed by the
// disabled-pushing line when automatic pushing is off. No remotes configured
// means no destination line either way.
//
// Every phrase that promises a push is conditioned on info.PushDisabled: with
// pushing off the elected remote is still the read source and the counter still
// reports local-only data, so the lines are reworded rather than dropped —
// status is the only surface that names either.
func writeCheckpointSyncLines(ctx context.Context, b *strings.Builder, s *EntireSettings, sty statusStyles) {
	info := computeCheckpointSyncInfo(ctx, s)
	destination := "\n  Checkpoints sync to: "
	if info.PushDisabled {
		b.WriteString("\n  Automatic checkpoint pushing: disabled")
		b.WriteString(sty.render(sty.dim, " (push_sessions=false)"))
		// Names the remote reads resolve to FIRST, not the whole chain:
		// CheckpointReadRemotes also appends origin as a legacy tier when it
		// is configured and is not already the elected remote. Rendering the
		// chain would mean either restating its rule here (which then drifts
		// from the resolver) or a second election call, and the label does
		// not claim exclusivity — "read from", never "only".
		destination = "\n  Checkpoints read from: "
	}
	// The misconfiguration warning is emitted independently of the read
	// source below, not as one arm of the same switch: with pushing disabled
	// a failed election does not stop reads, so the two can both have
	// something to say and one must not shadow the other.
	if info.Err != "" {
		b.WriteString("\n")
		// A fail-closed election is not a push failure when nothing is being
		// pushed: name the misconfiguration without claiming a lost sync.
		if info.PushDisabled {
			b.WriteString(sty.render(sty.yellow, "  ! Checkpoint remote configuration: "+info.Err))
		} else {
			b.WriteString(sty.render(sty.yellow, "  ! Checkpoints NOT syncing: "+info.Err))
		}
	}
	switch {
	case info.ReadSourceUnknown:
		b.WriteString("\n")
		b.WriteString(sty.render(sty.yellow, "  ! Could not determine where checkpoints are read from"))
	case info.Source == checkpointSyncSourceDedicated:
		b.WriteString(destination)
		b.WriteString(sty.render(sty.cyan, "dedicated checkpoint remote ("+info.Remote+")"))
	case info.Remote != "":
		b.WriteString(destination)
		b.WriteString(sty.render(sty.cyan, info.Remote))
		// Both suffixes describe how the remote was ELECTED, which is what
		// picks the read source too, so they hold with pushing disabled.
		switch info.Source {
		case string(strategy.SyncRemoteSourceConfig):
			b.WriteString(sty.render(sty.dim, " (set by checkpoint_push_remote)"))
		case string(strategy.SyncRemoteSourceObserved):
			b.WriteString(sty.render(sty.dim, " (follows your branch's push destination)"))
		}
	case info.ReadFallback != "":
		// Same label as a resolved read source — to the reader it is one
		// question, "where do checkpoints come from" — with the suffix
		// saying this one was not chosen, it was fallen back to.
		b.WriteString(destination)
		b.WriteString(sty.render(sty.cyan, info.ReadFallback))
		b.WriteString(sty.render(sty.dim, " (fallback; nothing was elected)"))
	}
	if info.IgnoredRemote != "" {
		// The repo comes from the committed settings file, so it is stripped
		// of escape sequences before it reaches the terminal.
		repo := tuiutil.SanitizeDisplayText(info.IgnoredRemote)
		line := ignoredCheckpointRemoteSentence(repo, info.IgnoredReason, info.Remote) + " " +
			ignoredCheckpointRemoteFix(repo, info.IgnoredRemedy)
		b.WriteString("\n")
		if info.IgnoredDisproved {
			// Another owner's store: checkpoints on the elected remote is the
			// intended outcome for a fork, so this is information, not a fault.
			b.WriteString(sty.render(sty.dim, "  "+line))
		} else {
			b.WriteString(sty.render(sty.yellow, "  ! "+line))
		}
	}
	// Set only for an entry that falls back (a withheld one is reported
	// through info.Err instead), so it prints whenever --json emits
	// checkpoint_remote_malformed, an election failure included.
	if info.Malformed != "" {
		b.WriteString("\n")
		b.WriteString(sty.render(sty.yellow, "  ! "+malformedCheckpointRemoteLine(info.Malformed)))
	}
	if info.Unpushed > 0 {
		if cloudsession.CodexCloudHint() {
			b.WriteString("\n" + sty.render(sty.yellow, "  ! Verify checkpoint delivery before discarding this workspace."))
		}
		line := formatUnpushedCheckpointsLine(info)
		// --outgoing lists the git-refs push queue; git-branch has no
		// per-checkpoint answer to point at.
		if cpCfg, cfgErr := settings.LoadCheckpointsConfig(ctx); cfgErr == nil && checkpoint.PrimaryIsRefs(cpCfg) {
			line += " · see 'entire checkpoint list --outgoing'"
		}
		b.WriteString("\n  ")
		b.WriteString(sty.render(sty.dim, line))
	}
	if info.PushPolicyErr != "" {
		b.WriteString("\n")
		b.WriteString(sty.render(sty.yellow, "  ! git push uploads no checkpoints until the checkpoint push policy can be read: "+info.PushPolicyErr))
	}
}

// formatUnpushedCheckpointsLine phrases the unpushed counter. Dedicated URL
// mode has no git remote to name (and only reaches here on the git-refs
// backend), so it drops the remote-name phrasing.
//
// With pushing disabled the count is not pending anything, so the future tense
// goes — but the phrasing must not overclaim in the other direction either.
// Unpushed is measured against the ELECTED destination only (a tracking-ref
// comparison on git-branch, the push queue on git-refs), which says nothing
// about whether these checkpoints reached some other remote earlier; the read
// chain's legacy origin tier is exactly that case, and stale tracking state
// over-reports too. So it says what the number supports — not on that one
// destination — and never that the data exists nowhere else. Getting this
// backwards would falsely reassure someone asking whether checkpoint data has
// left the machine.
func formatUnpushedCheckpointsLine(info checkpointSyncInfo) string {
	noun := nounCheckpoints
	pronoun := "they sync"
	if info.Unpushed == 1 {
		noun = nounCheckpoint
		pronoun = "it syncs"
	}
	if info.PushDisabled {
		if info.Source == checkpointSyncSourceDedicated {
			return fmt.Sprintf("%d %s not pushed to the checkpoint remote", info.Unpushed, noun)
		}
		return fmt.Sprintf("%d %s not on %s", info.Unpushed, noun, info.Remote)
	}
	manual := info.PushPolicy == settings.CheckpointPushPolicyManual
	const manualHint = "; upload with 'entire checkpoint push --all'"
	if info.Source == checkpointSyncSourceDedicated {
		line := fmt.Sprintf("%d %s not yet pushed", info.Unpushed, noun)
		if manual {
			line += manualHint
		}
		return line
	}
	line := fmt.Sprintf("%d %s not yet on %s", info.Unpushed, noun, info.Remote)
	if manual {
		return line + manualHint
	}
	return fmt.Sprintf("%s — %s with your next 'git push %s'", line, pronoun, info.Remote)
}

// timeAgo formats a time as a human-readable relative duration.
func timeAgo(t time.Time) string {
	return formatRelativeDuration(time.Since(t))
}

// formatRelativeDuration renders a signed duration relative to now: "just now"
// near zero, "Xm ago" / "Xh ago" / "Xd ago" / "Xmo ago" in the past, and "in Xm"
// … "in Xmo" in the future. Shared between `entire status` and `entire auth
// status` so the bucket thresholds and labels stay consistent.
//
// The sign test comes first on purpose: a future duration is negative, so it
// would otherwise satisfy d < time.Minute and report "just now" for a session
// that expires in a month.
func formatRelativeDuration(d time.Duration) string {
	if d > -time.Minute && d < time.Minute {
		// Also absorbs the small negative durations that clock skew produces
		// for a timestamp the server stamped moments ago.
		return lastUsedJustNow
	}
	if d < 0 {
		return "in " + humanizeDuration(-d)
	}
	return humanizeDuration(d) + " ago"
}

// humanizeDuration renders a positive duration as a single coarse unit. It
// holds the bucket ladder that formatRelativeDuration wraps with tense, so past
// and future can never drift apart.
//
// Each unit's band starts at 1 — 1m, 1h, 1d, 1mo — which is why days stop at 30
// rather than running to 60. A wider day band would make the first reachable
// month "2mo", so a value ticking past the boundary would read 59d then 2mo and
// look like it had doubled.
func humanizeDuration(d time.Duration) string {
	const (
		day   = 24 * time.Hour
		month = 30 * day
	)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < day:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < month:
		return fmt.Sprintf("%dd", int(d/day))
	default:
		return fmt.Sprintf("%dmo", int(d/month))
	}
}

// worktreeGroup groups sessions by worktree path for display.
type worktreeGroup struct {
	path     string
	branch   string
	sessions []*session.State
}

const (
	unknownPlaceholder  = "(unknown)"
	detachedHEADDisplay = "HEAD"
)

// writeActiveSessions writes active session information grouped by worktree.
func writeActiveSessions(ctx context.Context, w io.Writer, sty statusStyles) {
	store, err := session.NewStateStore(ctx)
	if err != nil {
		return
	}

	// ListReadOnly, not List: asking what is happening must not change what is
	// happening. List deletes stale records as it reads them, and status is the
	// command people run to look. Cleanup stays with doctor and the sweeper,
	// which still call List.
	states, err := store.ListReadOnly(ctx)
	if err != nil || len(states) == 0 {
		return
	}

	// Filter to active sessions only, per session.State.IsEnded — the same rule
	// `entire session stop` filters on, so status can't advertise a session that
	// stop then refuses to list. EndedAt alone is not it: `entire session attach`
	// sets Phase to ended without stamping EndedAt.
	var active []*session.State
	for _, s := range states {
		if !s.IsEnded() {
			active = append(active, s)
		}
	}
	if len(active) == 0 {
		return
	}

	repoRoot, head, headErr := currentHeadLinkage(ctx)
	divergenceWarnings := make(map[string]string)
	if headErr == nil && repoRoot != "" && head.commitHash != "" {
		divergenceWarnings = computeSessionDivergenceWarnings(repoRoot, active, head)
	}

	// Group by worktree path
	groups := make(map[string]*worktreeGroup)
	for _, s := range active {
		wp := s.WorktreePath
		if wp == "" {
			wp = unknownPlaceholder
		}
		g, ok := groups[wp]
		if !ok {
			g = &worktreeGroup{path: wp}
			groups[wp] = g
		}
		g.sessions = append(g.sessions, s)
	}

	// Resolve branch names for each worktree (skip for unknown paths)
	for _, g := range groups {
		if g.path != unknownPlaceholder {
			g.branch = resolveWorktreeBranch(ctx, g.path)
		}
	}

	// Sort groups: alphabetical by path
	sortedGroups := make([]*worktreeGroup, 0, len(groups))
	for _, g := range groups {
		sortedGroups = append(sortedGroups, g)
	}
	sort.Slice(sortedGroups, func(i, j int) bool {
		return sortedGroups[i].path < sortedGroups[j].path
	})

	// Sort sessions within each group by StartedAt (newest first)
	for _, g := range sortedGroups {
		sort.Slice(g.sessions, func(i, j int) bool {
			return g.sessions[i].StartedAt.After(g.sessions[j].StartedAt)
		})
	}

	// Track aggregate totals
	var totalSessions int

	fmt.Fprintln(w)
	printedHeader := false
	for _, g := range sortedGroups {
		if !printedHeader {
			fmt.Fprintln(w, sty.sectionRule("Active Sessions", sty.width))
			fmt.Fprintln(w)
			printedHeader = true
		}

		for _, st := range g.sessions {
			totalSessions++

			agentLabel := tuiutil.SanitizeDisplayLine(string(st.AgentType))
			if agentLabel == "" {
				agentLabel = unknownPlaceholder
			}
			sessionID := tuiutil.SanitizeDisplayLine(st.SessionID)

			// Line 1: Agent (model) · sessionID
			if st.ModelName != "" {
				fmt.Fprintf(w, "%s %s %s %s\n",
					sty.render(sty.agent, agentLabel),
					sty.render(sty.dim, "("+tuiutil.SanitizeDisplayLine(st.ModelName)+")"),
					sty.render(sty.dim, "·"),
					sessionID)
			} else {
				fmt.Fprintf(w, "%s %s %s\n",
					sty.render(sty.agent, agentLabel),
					sty.render(sty.dim, "·"),
					sessionID)
			}

			// Line 2: > "first prompt" (chevron + quoted, truncated)
			if st.LastPrompt != "" {
				prompt := stringutil.TruncateRunes(tuiutil.SanitizeDisplayLine(st.LastPrompt), 60, "...")
				fmt.Fprintf(w, "%s \"%s\"\n", sty.render(sty.dim, ">"), prompt)
			}

			// Line 3: stats line — started Xd ago · active now · files N · tokens X.Xk
			var stats []string
			stats = append(stats, "started "+timeAgo(st.StartedAt))

			if st.LastInteractionTime != nil && st.LastInteractionTime.Sub(st.StartedAt) > time.Minute {
				stats = append(stats, activeTimeDisplay(st.LastInteractionTime))
			}

			if t := totalTokens(st.TotalTokenUsage()); t > 0 {
				stats = append(stats, "tokens "+formatTokenCount(t))
			}

			statsLine := strings.Join(stats, sty.render(sty.dim, " · "))
			switch {
			case st.OwnerExited():
				// Agent process is gone but the session couldn't be finalized
				// above (e.g. condense/transition error); flag it explicitly.
				fmt.Fprintf(w, "%s %s %s\n", sty.render(sty.dim, statsLine),
					sty.render(sty.dim, "·"),
					sty.render(sty.yellow, "exited")+" (run 'entire doctor')")
			case st.IsStuckActive():
				fmt.Fprintf(w, "%s %s %s\n", sty.render(sty.dim, statsLine),
					sty.render(sty.dim, "·"),
					sty.render(sty.yellow, "stale")+" (run 'entire doctor')")
			default:
				fmt.Fprintln(w, sty.render(sty.dim, statsLine))
			}
			if warning := divergenceWarnings[st.SessionID]; warning != "" {
				fmt.Fprintf(w, "%s %s\n", sty.render(sty.yellow, "!"), sty.render(sty.yellow, warning))
			}
			if st.CaptureDegradedAt != nil {
				warning := fmt.Sprintf("capture degraded %s: a git status scan failed or ran out of time, or a checkpoint finalize did not complete (see 'entire doctor logs')",
					timeAgo(*st.CaptureDegradedAt))
				fmt.Fprintf(w, "%s %s\n", sty.render(sty.yellow, "!"), sty.render(sty.yellow, warning))
			}
			fmt.Fprintln(w)
		}
	}

	// Footer: horizontal rule + session count
	fmt.Fprintln(w, sty.horizontalRule(sty.width))
	var footer string
	if totalSessions == 1 {
		footer = "1 session"
	} else {
		footer = fmt.Sprintf("%d sessions", totalSessions)
	}
	fmt.Fprintln(w, sty.render(sty.dim, footer))
	fmt.Fprintln(w)
}

// resolveWorktreeBranch resolves the current branch for a worktree path
// by reading the HEAD ref directly from the filesystem
func resolveWorktreeBranch(ctx context.Context, worktreePath string) string {
	gitPath := filepath.Join(worktreePath, ".git")

	fi, err := os.Stat(gitPath)
	if err != nil {
		return ""
	}

	var headPath string
	if fi.IsDir() {
		// Regular repo: .git is a directory
		headPath = filepath.Join(gitPath, "HEAD")
	} else {
		// Worktree: .git is a file containing "gitdir: <path>"
		data, err := os.ReadFile(gitPath) //nolint:gosec // path derived from known worktree dir
		if err != nil {
			return ""
		}
		content := strings.TrimSpace(string(data))
		if !strings.HasPrefix(content, "gitdir: ") {
			return ""
		}
		gitdirPath := strings.TrimPrefix(content, "gitdir: ")
		if !filepath.IsAbs(gitdirPath) {
			gitdirPath = filepath.Join(worktreePath, gitdirPath)
		}
		headPath = filepath.Join(gitdirPath, "HEAD")
	}

	data, err := os.ReadFile(headPath) //nolint:gosec // path constructed from .git/HEAD
	if err != nil {
		return ""
	}

	ref := strings.TrimSpace(string(data))

	// Symbolic ref: "ref: refs/heads/<branch>"
	if strings.HasPrefix(ref, "ref: refs/heads/") {
		branch := strings.TrimPrefix(ref, "ref: refs/heads/")
		// Reftable ref storage uses "ref: refs/heads/.invalid" as a dummy HEAD stub.
		// Fall back to git to resolve the actual branch in that case.
		if branch == ".invalid" {
			return resolveWorktreeBranchGit(ctx, worktreePath)
		}
		return branch
	}

	// Detached HEAD or other ref type
	return detachedHEADDisplay
}

// resolveWorktreeBranchGit resolves the branch name by shelling out to git.
// Used as a fallback for reftable ref storage where .git/HEAD is a stub.
func resolveWorktreeBranchGit(ctx context.Context, worktreePath string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", worktreePath, "rev-parse", "--symbolic-full-name", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return detachedHEADDisplay
	}
	ref := strings.TrimSpace(string(out))
	if strings.HasPrefix(ref, "refs/heads/") {
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	return detachedHEADDisplay
}

func currentHeadLinkage(ctx context.Context) (string, headLinkage, error) {
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return "", headLinkage{}, fmt.Errorf("resolve worktree root: %w", err)
	}

	repo, err := gitrepo.OpenPath(repoRoot)
	if err != nil {
		return "", headLinkage{}, fmt.Errorf("open repo: %w", err)
	}
	defer repo.Close()

	headRef, err := repo.Head()
	if err != nil {
		return "", headLinkage{}, fmt.Errorf("resolve HEAD: %w", err)
	}

	commit, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		return "", headLinkage{}, fmt.Errorf("load HEAD commit: %w", err)
	}

	head := headLinkage{commitHash: headRef.Hash().String()}
	if checkpointIDs := trailers.ParseAllCheckpoints(commit.Message); len(checkpointIDs) > 0 {
		head.checkpointIDs = make([]string, 0, len(checkpointIDs))
		for _, checkpointID := range checkpointIDs {
			head.checkpointIDs = append(head.checkpointIDs, checkpointID.String())
		}
	}

	return repoRoot, head, nil
}

func computeSessionDivergenceWarnings(
	repoRoot string,
	active []*session.State,
	head headLinkage,
) map[string]string {
	warnings := make(map[string]string)
	normalizedRepoRoot := normalizeWorktreePath(repoRoot)

	for _, st := range active {
		if normalizeWorktreePath(st.WorktreePath) != normalizedRepoRoot {
			continue
		}

		if st.BaseCommit == "" {
			// Session linkage is incomplete (migration refuses to run and save-step
			// must reinitialize). Surface this explicitly rather than skipping silently,
			// so operators don't see a false-clean status for a session that cannot
			// be attributed until the next prompt reinitializes it.
			warnings[st.SessionID] = "session linkage incomplete; awaiting reinitialization"
			continue
		}

		if st.BaseCommit == head.commitHash {
			continue
		}

		// BaseCommit != HEAD — hooks haven't reconciled/migrated yet
		if len(head.checkpointIDs) > 0 {
			warnings[st.SessionID] = "tracking diverged from current HEAD; HEAD links to checkpoint(s) " + strings.Join(head.checkpointIDs, ", ")
			continue
		}

		warnings[st.SessionID] = "tracking diverged from current HEAD after git history movement"
	}

	return warnings
}

func normalizeWorktreePath(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

// statusJSON is the JSON output for `entire status --json`.
type statusJSON struct {
	CodexCloud     *codexCloudReport  `json:"codex_cloud,omitempty"`
	Enabled        bool               `json:"enabled"`
	Agents         []string           `json:"agents"`
	ActiveSessions []sessionBriefJSON `json:"active_sessions"`
	// AgentHelp is the machine-readable pointer for no-channel agents that parse
	// `entire status --json` instead of the human footer. Set only on the
	// success path (mirrors writeAgentHelpHint, which only renders when set up).
	AgentHelp string `json:"agent_help,omitempty"`
	// HooksOutdated lists agents whose installed hook config is out of date;
	// `entire doctor` repairs it or names the fix.
	HooksOutdated []string `json:"hooks_outdated,omitempty"`
	// LegacyShadowBranches counts the strict-shape entire/<commit>-<worktree>
	// shadow branches older versions left behind; `entire doctor` reports and
	// deletes them.
	LegacyShadowBranches int `json:"legacy_shadow_branches,omitempty"`
	// RefusedAgentHomes lists agent relocation variables (CLAUDE_CONFIG_DIR,
	// CODEX_HOME, ...) set to a value Entire refuses, one message per variable.
	// Resume and attach fail for that agent until it is fixed.
	RefusedAgentHomes []string `json:"refused_agent_homes,omitempty"`
	// UserSettingsIgnored lists the parts of the user settings file that were
	// dropped, one message each.
	UserSettingsIgnored []string `json:"user_settings_ignored,omitempty"`
	// UserSettingsError is why the whole user settings file is ignored (it
	// does not parse, or is a symlink); global_enable and repos entries in it
	// then do not apply. Reported set up or not.
	UserSettingsError string `json:"user_settings_error,omitempty"`
	// EnabledBy is "global" when the repository is on only through global
	// enable (`entire enable` was never run here).
	EnabledBy string `json:"enabled_by,omitempty"`
	// NotRecordedReason is why the developer's own user settings leave this
	// repository unrecorded (org rule, or a repos entry or folder rule).
	NotRecordedReason string `json:"not_recorded_reason,omitempty"`
	// UserHooks lists the agents whose Entire hooks are installed in their
	// user-level config (global enable on).
	UserHooks []string `json:"user_hooks,omitempty"`
	// UserHooksShadowed lists the agents among UserHooks whose project hooks
	// in this repository take over from the user-level ones.
	UserHooksShadowed []string `json:"user_hooks_shadowed,omitempty"`
	// PluginCapture lists the agents global enable records through the
	// agent's own Entire plugin instead of user-level hooks
	// (`entire enable --global --claude-capture=plugin`), and only those the
	// plugin does record: it ran lately and is on here.
	PluginCapture []string `json:"plugin_capture,omitempty"`
	// PluginCaptureState maps each agent global enable is set to record
	// through its plugin to whether it does: recording, not_seen (no plugin
	// hook ran lately), off_for_user (Claude Code's user settings do not turn
	// the plugin on), or off_in_project (this project turns it off).
	PluginCaptureState map[string]string `json:"plugin_capture_state,omitempty"`
	// UserHooksBinary is the entire binary the user-level hooks run, when
	// `entire enable --global` pinned one; hooks from an earlier global enable
	// run the first entire on PATH and leave it empty.
	UserHooksBinary string `json:"user_hooks_binary,omitempty"`
	// UserHooksBinaryProblem says what is wrong with the binary user-level
	// hooks run (missing, another version, not pinned); `entire doctor` says
	// how to fix it.
	UserHooksBinaryProblem string `json:"user_hooks_binary_problem,omitempty"`
	// UncoveredAgents lists, sorted, by agent name (the --agent value), the
	// agents detected in a repository on only through global enable that
	// global enable does not record: no user-level hooks, and no project hooks
	// here. `entire enable --agent <name>` records one.
	UncoveredAgents []string `json:"uncovered_agents,omitempty"`
	// CheckpointBackend is the primary backend new checkpoints are written to
	// (git-refs or git-branch), and CheckpointBackendSource where that came
	// from: env, local, project, user, auto (recorded for this clone),
	// auto-v1-branch, auto-undecided, auto-unresolved, or default.
	CheckpointBackend       string `json:"checkpoint_backend,omitempty"`
	CheckpointBackendSource string `json:"checkpoint_backend_source,omitempty"`
	// CodexHooks reports effective discovery/trust warnings separately from
	// current-checkout installation and freshness semantics.
	CodexHooks *codexHooksStatusJSON `json:"codex_hooks,omitempty"`
	// CheckpointPushDisabled is emitted only when Entire is enabled and the
	// effective push_sessions setting is false. Its absence does not guarantee
	// that a push can succeed.
	//
	// No other field is omitted or suppressed when it is set: read it as
	// requalifying the fields below rather than removing them.
	// CheckpointSyncRemote is then the remote checkpoints are READ from, and
	// the error and ignored-remote diagnostics apply to reads as well.
	// UnpushedCheckpoints keeps its own meaning either way: checkpoints not
	// present on THAT destination, which is not a claim that they exist
	// nowhere else.
	CheckpointPushDisabled bool `json:"checkpoint_push_disabled,omitempty"`
	// CheckpointSyncRemote is the elected checkpoint sync remote name, or the
	// org/repo slug in dedicated checkpoint_remote mode. Deliberately not named
	// checkpoint_remote, which is the strategy_options.checkpoint_remote settings
	// key (a provider + owner/repo object, not a git remote name).
	CheckpointSyncRemote       string `json:"checkpoint_sync_remote,omitempty"`
	CheckpointSyncRemoteSource string `json:"checkpoint_sync_remote_source,omitempty"` // config|observed|default|sole|first|dedicated
	CheckpointSyncError        string `json:"checkpoint_sync_error,omitempty"`         // fail-closed message
	// CheckpointReadSourceUnknown reports that the read-source probe failed,
	// so no read source could be determined. Emitted only alongside
	// checkpoint_push_disabled, and checkpoint_sync_remote is then absent
	// rather than guessed at.
	CheckpointReadSourceUnknown bool `json:"checkpoint_read_source_unknown,omitempty"`
	// CheckpointReadFallback is the remote reads fall open to when the
	// election failed, so checkpoint_sync_error is set. Emitted only
	// alongside checkpoint_push_disabled, and only when the dedicated store
	// is not what serves reads — if it is, checkpoint_sync_remote carries it
	// (with source "dedicated") even though nothing was elected, and a failed
	// probe sets checkpoint_read_source_unknown instead. Absence here does
	// not mean reads fall open to nothing.
	CheckpointReadFallback string `json:"checkpoint_read_fallback,omitempty"`
	UnpushedCheckpoints    int    `json:"unpushed_checkpoints,omitempty"`
	// CheckpointPushPolicy is "automatic" or "manual"; when the policy cannot
	// be read it is omitted and CheckpointPushPolicyError says why.
	CheckpointPushPolicy      string `json:"checkpoint_push_policy,omitempty"`
	CheckpointPushPolicyError string `json:"checkpoint_push_policy_error,omitempty"`
	// CheckpointRemoteIgnored/-Reason report a configured checkpoint_remote the
	// ownership check rejected as inherited with the clone (reads and pushes
	// fall back to the elected remote). Mirrors the text path's warning line.
	CheckpointRemoteIgnored       string `json:"checkpoint_remote_ignored,omitempty"`
	CheckpointRemoteIgnoredReason string `json:"checkpoint_remote_ignored_reason,omitempty"`
	// CheckpointRemoteIgnoredRemedy is the command that claims the ignored
	// store for this clone. Emitted so an agent reading --json can act on the
	// rejection rather than only report it; absent when no single command
	// fixes it.
	CheckpointRemoteIgnoredRemedy string `json:"checkpoint_remote_ignored_remedy,omitempty"`
	// CheckpointRemoteIgnoredVerdict says why ownership refused the store:
	// "disproved" when a remote names a different owner (a fork, where the
	// fallback is the intended outcome) or "unprovable" when no owner could be
	// read (only the user can settle it). Absent when the refusal was not an
	// ownership verdict.
	CheckpointRemoteIgnoredVerdict string `json:"checkpoint_remote_ignored_verdict,omitempty"`
	// CheckpointRemoteMalformed says why a configured checkpoint_remote is
	// unusable (no provider or repo, or a repo that is not a valid owner/name
	// path). Checkpoints then use the elected remote as if none were set.
	// Set only for a committed entry. One in an untracked settings.local.json
	// or the user settings file is withheld instead, and checkpoint_sync_error
	// carries that with the same reason, whether or not pushing is enabled.
	CheckpointRemoteMalformed string `json:"checkpoint_remote_malformed,omitempty"`
	// SecretScanners lists the enabled engines when non-default; omitted when default.
	SecretScanners []string `json:"secret_scanners,omitempty"`
	// Redaction lists the redaction rule sets in effect with their sources,
	// and user_redaction parts not applied. Omitted when the user settings
	// file has no user_redaction, as the text output omits it.
	Redaction *redactionStatusJSON `json:"redaction,omitempty"`
	// SessionIntent is whether agents are asked for a session intent; set
	// whenever Entire is enabled, so an explicit false shows an opt-out took.
	SessionIntent *bool `json:"session_intent,omitempty"`
	// SessionIntentUnsentAgents lists agents whose hooks here cannot send the
	// intent, set only while it is on; `entire doctor` adds the missing hooks.
	SessionIntentUnsentAgents []string `json:"session_intent_unsent_agents,omitempty"`
	// SessionIntentOffBy names the setting that turned session intent off.
	SessionIntentOffBy string `json:"session_intent_off_by,omitempty"`
	// OverlapCheck is whether agent sessions get the overlap check; set
	// whenever Entire is enabled.
	OverlapCheck *bool `json:"overlap_check,omitempty"`
	// OverlapCheckOffBy names what keeps the overlap check from running: the
	// setting that turned it off, or "session intent is off". Empty when it
	// runs, and when it is off only by default.
	OverlapCheckOffBy string `json:"overlap_check_off_by,omitempty"`
	Error             string `json:"error,omitempty"`
}

type codexHooksStatusJSON struct {
	State            string   `json:"state"`
	WorktreePath     string   `json:"worktree_path,omitempty"`
	DiscoveredPath   string   `json:"discovered_path,omitempty"`
	ProjectLayerPath string   `json:"project_layer_path,omitempty"`
	Error            string   `json:"error,omitempty"`
	MissingHooks     []string `json:"missing_hooks,omitempty"`
	MissingApprovals []string `json:"missing_approvals,omitempty"`
}

func codexHooksStatusFromIssue(issue *codexHookIssue) *codexHooksStatusJSON {
	if issue == nil {
		return nil
	}
	return &codexHooksStatusJSON{
		State:            issue.State,
		WorktreePath:     issue.WorktreePath,
		DiscoveredPath:   issue.DiscoveredPath,
		ProjectLayerPath: issue.ProjectLayerPath,
		Error:            issue.Error,
		MissingHooks:     issue.MissingHooks,
		MissingApprovals: issue.MissingApprovals,
	}
}

type sessionBriefJSON struct {
	Agent string `json:"agent"`
	// SessionID distinguishes two sessions for the same agent, which the
	// previous one-entry-per-agent shape could not represent.
	SessionID string `json:"session_id,omitempty"`
	// WorktreePath and Branch say WHERE a session is, which is the whole
	// reason two entries for one agent are distinguishable in practice.
	WorktreePath string `json:"worktree_path,omitempty"`
	Branch       string `json:"branch,omitempty"`
	Model        string `json:"model,omitempty"`
	Status       string `json:"status"`
	// CaptureDegraded reports that a session for this agent last turned with
	// degraded capture (see SessionState.CaptureDegradedAt).
	CaptureDegraded bool `json:"capture_degraded,omitempty"`
}

func runStatusJSON(ctx context.Context, w io.Writer) error {
	writeJSON := func(v statusJSON) error {
		return json.NewEncoder(w).Encode(v)
	}

	if _, err := paths.WorktreeRoot(ctx); err != nil {
		if errors.Is(err, paths.ErrNoWorkTree) {
			return writeJSON(statusJSON{Error: noWorkTreeStatus})
		}
		return writeJSON(statusJSON{Error: "not a git repository"})
	}

	projectExists, _, presenceErr := settings.FilesPresent(ctx)
	if presenceErr != nil {
		return writeJSON(statusJSON{Error: presenceErr.Error()})
	}

	userSettingsErr := userSettingsErrorText(ctx)
	if !projectExists && !settings.IsSetUpAny(ctx) {
		return writeJSON(statusJSON{Error: "not set up", UserSettingsError: userSettingsErr})
	}

	s, err := LoadEntireSettings(ctx)
	if err != nil {
		return writeJSON(statusJSON{Error: fmt.Sprintf("failed to load settings: %v", err)})
	}

	result := statusJSON{
		Enabled:        s.Enabled,
		Agents:         []string{},
		ActiveSessions: []sessionBriefJSON{},
		AgentHelp:      agentHelpCommand,
		// Before the Enabled gate: a dropped `enabled` is one of the
		// things a user would need to see.
		UserSettingsIgnored: s.UserLayerRejections(),
		UserSettingsError:   userSettingsErr,
		NotRecordedReason:   s.NotRecordedReason(),
		Redaction:           effectiveRedaction(s, settings.LoadUserRedactionHere(ctx)),
	}
	for _, refusal := range agent.RefusedRelocationEnvVars() {
		result.RefusedAgentHomes = append(result.RefusedAgentHomes, refusal.Error())
	}

	if s.Enabled {
		fillStatusAgentsJSON(ctx, s, &result)
		sessionIntent := s.IsSessionIntentEnabled()
		result.SessionIntent = &sessionIntent
		if sessionIntent {
			for _, name := range sessionIntentUnsentAgents(ctx) {
				result.SessionIntentUnsentAgents = append(result.SessionIntentUnsentAgents, string(name))
			}
		}
		result.SessionIntentOffBy = s.SessionIntentOffBy()
		overlapCheck := s.IsOverlapCheckEnabled()
		result.OverlapCheck = &overlapCheck
		result.OverlapCheckOffBy = overlapCheckOffBy(s)
		result.UncoveredAgents = statusUncoveredAgents(ctx, s)
		if backend, source, ok := checkpointBackendInEffect(ctx); ok {
			result.CheckpointBackend = backend
			result.CheckpointBackendSource = string(source)
		}

		result.SecretScanners = nonDefaultSecretScanners(s)

		for _, name := range OutdatedHookAgents(ctx) {
			result.HooksOutdated = append(result.HooksOutdated, string(name))
		}
		result.LegacyShadowBranches = legacyShadowBranchCount(ctx)
		result.CodexHooks = codexHooksStatusFromIssue(inspectCodexHookIssue(ctx))

		// Same computation as the text path (writeCheckpointSyncLines);
		// empty fields drop out via omitempty when nothing resolved.
		syncInfo := computeCheckpointSyncInfo(ctx, s)
		result.CheckpointPushDisabled = syncInfo.PushDisabled
		result.CheckpointSyncRemote = syncInfo.Remote
		result.CheckpointSyncRemoteSource = syncInfo.Source
		result.CheckpointSyncError = syncInfo.Err
		result.CheckpointReadFallback = syncInfo.ReadFallback
		result.CheckpointReadSourceUnknown = syncInfo.ReadSourceUnknown
		result.UnpushedCheckpoints = syncInfo.Unpushed
		result.CheckpointPushPolicy = string(syncInfo.PushPolicy)
		result.CheckpointPushPolicyError = syncInfo.PushPolicyErr
		result.CheckpointRemoteIgnored = syncInfo.IgnoredRemote
		result.CheckpointRemoteIgnoredReason = syncInfo.IgnoredReason
		result.CheckpointRemoteIgnoredRemedy = syncInfo.IgnoredRemedy
		result.CheckpointRemoteIgnoredVerdict = syncInfo.IgnoredVerdict()
		result.CheckpointRemoteMalformed = syncInfo.Malformed

		states, readErr := statusSessionSnapshot(ctx)
		result.ActiveSessions = statusActiveSessionsJSON(ctx, states)
		result.CodexCloud = codexCloudStatus(ctx, true, states, readErr)
	} else {
		result.CodexCloud = codexCloudStatus(ctx, false, nil, nil)
	}

	return writeJSON(result)
}

// statusSessionSnapshot must not finalize or delete sessions as a side effect
// of reading status. Use the same snapshot for the list and caller evidence.
func statusSessionSnapshot(ctx context.Context) ([]*session.State, error) {
	store, err := session.NewStateStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("open session store: %w", err)
	}
	states, err := store.ListReadOnly(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	return states, nil
}

// Keep one entry per session, including concurrent worktrees of the same agent.
func statusActiveSessionsJSON(ctx context.Context, states []*session.State) []sessionBriefJSON {
	sessions := []sessionBriefJSON{}
	for _, st := range states {
		if st.IsEnded() {
			continue
		}
		agentName := string(st.AgentType)
		if agentName == "" {
			agentName = unknownPlaceholder
		}
		branch := st.Branch
		if branch == "" && st.WorktreePath != "" {
			branch = resolveWorktreeBranch(ctx, st.WorktreePath)
		}
		sessions = append(sessions, sessionBriefJSON{
			Agent:           agentName,
			SessionID:       st.SessionID,
			WorktreePath:    st.WorktreePath,
			Branch:          branch,
			Model:           st.ModelName,
			Status:          sessionStatusLabel(st),
			CaptureDegraded: st.CaptureDegradedAt != nil,
		})
	}
	// Agent first so the listing stays grouped and readable;
	// session ID breaks ties so two sessions for one agent have a
	// deterministic order.
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].Agent != sessions[j].Agent {
			return sessions[i].Agent < sessions[j].Agent
		}
		return sessions[i].SessionID < sessions[j].SessionID
	})
	return sessions
}

// sessionStatusLabel derives a display status from a session state.
func sessionStatusLabel(s *session.State) string {
	if s.IsEnded() {
		return "ended"
	}
	if s.OwnerExited() {
		// ACTIVE on disk, but the owning agent process is gone.
		return "exited"
	}
	if s.Phase != "" {
		return string(s.Phase)
	}
	return string(session.PhaseIdle)
}

// legacyShadowBranchCount returns how many strict-shape legacy shadow branches
// exist (the ones `entire doctor` reports), or 0 when they cannot be listed.
func legacyShadowBranchCount(ctx context.Context) int {
	branches, err := strategy.ListRemovableLegacyShadowBranches(ctx)
	if err != nil {
		return 0
	}
	return len(branches)
}

// fillStatusAgentsJSON sets status --json's agents, user_hooks and
// enabled_by.
func fillStatusAgentsJSON(ctx context.Context, s *EntireSettings, result *statusJSON) {
	agents := resolveStatusAgents(ctx)
	if len(agents.project) > 0 {
		result.Agents = agents.project
	}
	result.UserHooks = agents.userLevel
	result.UserHooksShadowed = agents.shadowed
	result.PluginCapture = agents.plugin
	result.PluginCaptureState = agents.pluginCaptureStates()
	if len(agents.userLevel) > 0 {
		binary := inspectHookBinary(ctx, false)
		result.UserHooksBinary = binary.binary
		result.UserHooksBinaryProblem = binary.problem
	}
	if s.EnabledOnlyByGlobal() {
		result.EnabledBy = enabledByGlobal
	}
}

// userSettingsErrorText is why the user settings file is ignored, or "".
func userSettingsErrorText(ctx context.Context) string {
	if err := settings.UserSettingsReadError(ctx); err != nil {
		return err.Error()
	}
	return ""
}

// globalStatusJSON is `entire status --global --json`.
type globalStatusJSON struct {
	settings.RecordingRule

	UserHooks          []string          `json:"user_hooks"`
	PluginCapture      []string          `json:"plugin_capture,omitempty"`
	PluginCaptureState map[string]string `json:"plugin_capture_state,omitempty"`
	UserSettingsError  string            `json:"user_settings_error,omitempty"`

	pluginIdle []statusPluginIdle
}

// runStatusGlobal is `entire status --global`: global enable, the agents whose
// user-level hooks it installed, and the recording rule, from the user
// settings file and agent configs alone (no repository is scanned).
func runStatusGlobal(ctx context.Context, w io.Writer, jsonOutput bool) error {
	result := globalStatusJSON{
		RecordingRule:     settings.LoadRecordingRule(ctx),
		UserHooks:         []string{},
		UserSettingsError: userSettingsErrorText(ctx),
	}
	if result.GlobalEnable {
		scopes := resolveAgentHookScopesIn(ctx, false)
		result.UserHooks = append(result.UserHooks, agentDisplayNames(scopes.userLevel)...)
		agents := statusAgents{plugin: agentDisplayNames(scopes.plugin), pluginIdle: scopes.pluginIdleDisplay()}
		result.PluginCapture = agents.plugin
		result.PluginCaptureState = agents.pluginCaptureStates()
		result.pluginIdle = agents.pluginIdle
	}
	if jsonOutput {
		return json.NewEncoder(w).Encode(result) //nolint:wrapcheck // a write to the command's own output
	}
	if result.UserSettingsError != "" {
		fmt.Fprintf(w, "  ignoring user settings: %s\n", result.UserSettingsError)
	}
	if !result.GlobalEnable {
		fmt.Fprintln(w, "Global enable: off (run `entire enable --global` to record every repository you work in)")
	} else {
		writeGlobalStatusAgents(w, result)
	}
	writeRecordingRule(w, result.RecordingRule, true)
	return nil
}

// writeGlobalStatusAgents is `entire status --global`'s agent lines.
func writeGlobalStatusAgents(w io.Writer, result globalStatusJSON) {
	fmt.Fprintln(w, "Global enable: on")
	switch {
	case len(result.UserHooks) > 0:
		fmt.Fprintf(w, "User-level hooks: %s\n", strings.Join(result.UserHooks, ", "))
	case len(result.PluginCapture) == 0 && len(result.pluginIdle) == 0:
		fmt.Fprintln(w, "User-level hooks: not installed yet")
	}
	if len(result.PluginCapture) > 0 {
		fmt.Fprintf(w, "Recorded by the Entire plugin: %s\n", strings.Join(result.PluginCapture, ", "))
	}
	for _, idle := range result.pluginIdle {
		fmt.Fprintf(w, "! %s: set to record through the Entire plugin, %s; run `entire doctor`\n", idle.name, pluginCaptureProblem(idle.state))
	}
}
