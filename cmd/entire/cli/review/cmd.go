// Package review — see env.go for package-level rationale.
//
// cmd.go provides NewCommand(), the cobra entry point for `entire review`.
// It routes through the new AgentReviewer / Sink / Run architecture for
// agents with review-runner adapters (claude-code, codex, pi) and falls
// back to RunMarkerFallback for agents that are not yet wired into that review
// runner contract.
package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/envflag"
	"github.com/entireio/cli/cmd/entire/cli/gitexec"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/mdrender"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	reviewtypes "github.com/entireio/cli/cmd/entire/cli/review/types"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

// Deps collects the runtime-injectable hooks NewCommand needs from the
// parent cli package. Tests stub fields to drive branches that would
// otherwise require a real TTY or enabled repo. Production wiring is
// provided by buildReviewDeps in cmd/entire/cli/review_bridge.go and
// passed to NewCommand from root.go.
type Deps struct {
	// GetAgentsWithHooksInstalled returns the registry names of all agents
	// whose lifecycle hooks are installed in the current repo.
	GetAgentsWithHooksInstalled func(ctx context.Context) []types.AgentName

	// NewSilentError wraps an error so the cobra root does not double-print it.
	NewSilentError func(err error) error

	// HeadHasReviewCheckpoint checks whether HEAD's checkpoint metadata
	// includes a review session. Returns (true, infoString) if HasReview is set.
	// Injected to avoid an import cycle: review → checkpoint → codex → review.
	HeadHasReviewCheckpoint func(ctx context.Context) (bool, string)

	// ReviewCheckpointContext returns best-effort checkpoint context for the
	// branch review scope. Injected from the cli package because checkpoint
	// readers cannot be imported here without cycling through agent reviewers.
	ReviewCheckpointContext func(ctx context.Context, worktreeRoot string, scopeBaseRef string) string

	// ReviewerFor maps an agent registry name to its AgentReviewer
	// implementation. Returns nil for agents that do not yet have a review-runner
	// adapter. Injected to break the import cycle:
	// per-agent reviewer packages import review (for ComposeReviewPrompt /
	// AppendReviewEnv), so review/cmd.go cannot import them back.
	ReviewerFor func(agentName string) reviewtypes.AgentReviewer

	// PostReviewToTrail posts the final review report to the current branch's
	// trail as findings (the "trail" output destination). Injected from the cli
	// package because the data API + auth live there. It prints its own success
	// line to out. nil when trail delivery is unavailable (e.g. tests), in which
	// case the run falls back to local output with a notice.
	PostReviewToTrail func(ctx context.Context, out io.Writer, profileName string, report TrailReport) error

	// ResolveTarget resolves a branch, trail ID, or trail URL to a local branch
	// and pins its head without checking anything out.
	ResolveTarget func(ctx context.Context, out, errOut io.Writer, selector string) (ResolvedTarget, error)

	// CheckoutTarget checks a resolved target out (or reuses its worktree);
	// untrusted hardens the checkout for someone else's code.
	CheckoutTarget func(ctx context.Context, out, errOut io.Writer, target ResolvedTarget, untrusted bool) (TargetWorktree, error)

	// InspectTrust lists what a checkout would run for the named agents.
	InspectTrust func(ctx context.Context, source TrustSource, agents []TrustAgent) (TrustInventory, error)

	// RemoveTarget removes a worktree created specifically for this review.
	// Reused worktrees are never passed to it.
	RemoveTarget func(ctx context.Context, worktreeRoot string) error

	// RunInWorktree re-runs the current CLI invocation in worktreeRoot after the
	// target flags have been removed. nil uses the production subprocess runner.
	RunInWorktree func(ctx context.Context, worktreeRoot string, args, env []string, stdin io.Reader, stdout, stderr io.Writer) error
}

// reviewLongHelp is the `entire review --help` text.
const reviewLongHelp = `Run a multi-agent review against the current branch or a --target branch:
several reviewer agents review the change in parallel, then a single judge consolidates their
reports into the final verdict in a closing round. Reviews are saved as named
profiles in Entire settings and clone-local preferences. On first run, guided
setup writes a profile and asks before starting agents.

Flags:
  --configure    set up a review profile (shows available agents + profiles).
                 With --set-* flags it writes the profile non-interactively;
                 otherwise it opens the wizard (interactive) without starting agents.
  --set-agents   with --configure: comma-separated reviewer agents for the profile
  --set-judge    with --configure: the consolidating judge as agent[=model]
  --set-output   with --configure: where the verdict goes: local (default) or trail
  --local        with --configure: save to .entire/settings.local.json (just you)
                 instead of .entire/settings.json (shared). Interactive setup asks.
  --set-task     with --configure: the profile's canonical task text
  --set-model    with --configure: per-reviewer model as agent=model (repeatable)
  --set-slot     with --configure: a reviewer slot as agent[=model] (repeatable;
                 the same agent/model may repeat to run it multiple times)
  --set-config   with --configure: a reviewer's own agent config as
                 reviewer=<config.json|isolated|none> (repeatable). It replaces
                 the reviewed checkout's hooks, MCP servers and extensions; the
                 checkout's skills still load. Saved to clone-local preferences.
  --edit         re-open the advanced profile skill picker
  --findings     browse local findings; pass a handle to print one saved run
  --agent NAME   run only one reviewer from the selected profile
  --list         list configured review profiles (their reviewers and judge)
  --agents       list the reviewer agents you can pass to --agent for the profile
  --model NAME   override the model for the --agent reviewer (requires --agent)
  --models       list the models each agent advertises (optionally --agent NAME)
  --profile NAME select a profile (also accepted as positional arg)
  --prompt TEXT  add one-off per-run instructions for this invocation
  --timeout DUR  optional hard cap on each reviewer before it's cancelled and
                 marked failed. No default — reviewers run until they finish,
                 like a directly-invoked skill. A positive value also bounds
                 the consolidating judge, which otherwise keeps its own 20m
                 default (the judge is never unbounded; its timeout or error
                 fails the review with no verdict). A timed-out reviewer's
                 siblings and the judge still proceed.
  --base REF     scope against REF instead of mainline. Useful for stacked
                 PRs where the base is the parent feature branch, not main.
                 Default: first existing of origin/HEAD, origin/main,
                 origin/master, main, master.
  --target REF   check out a branch identified by branch name, trail ID, or
                 Entire trail URL in a worktree and run the review there.
  --cleanup-worktree
                 remove a newly-created target worktree after a successful
                 review. Interactive runs ask when this flag is omitted.
  --show-config  list what the review would run (hooks, MCP servers, settings)
                 and exit without checking anything out. Add --json for
                 structured output.
  --trust-target SHA
                 approve reviewing code by someone else at this commit. Reviews
                 of commits you did not author need approval because the
                 reviewer loads the checkout's hooks, MCP servers, and settings
                 (with its own profile config, only its skills, commands and
                 instructions).

To tag an already-finished session as a review, use
'entire session attach --review <id>'.`

// NewCommand returns the `entire review` cobra command wired with the
// provided deps. Callers in the cli package pass a fully-populated Deps;
// tests pass a Deps with stub fields.
func NewCommand(deps Deps) *cobra.Command {
	var configure bool
	var edit bool
	var agentOverride string
	var modelOverride string
	var baseOverride string
	var profileOverride string
	var perRunPrompt string
	var findings bool
	var listModels bool
	var listAgents bool
	var listProfiles bool
	var setAgents []string
	var setJudge string
	var setOutput string
	var setLocal bool
	var reviewTimeout time.Duration
	var setTask string
	var setModels []string
	var setSlots []string
	var setConfigs []string
	var target string
	var cleanupWorktree bool
	var trustTarget string
	var showConfig bool
	var showConfigJSON bool

	cmd := &cobra.Command{
		Use: "review",
		// Hidden from `entire help` while the feature is still maturing —
		// users who know about it can still run `entire review` / `entire
		// review --help` and the command works normally.
		Hidden: true,
		Short:  "Run a multi-agent review against a branch",
		Long:   reviewLongHelp,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 1 {
				return fmt.Errorf("accepts at most one argument, received %d", len(args))
			}
			if len(args) == 1 && profileOverride != "" && !findings {
				return errors.New("pass profile either positionally or with --profile, not both")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			// Discover external agents so review configs that target them
			// resolve correctly — without this, GetAgentsWithHooksInstalled
			// and agent.Get can't see them. Before --target too: the gate also
			// needs their declared caller variables.
			external.DiscoverAndRegister(ctx)
			gateOpts := reviewGateOptions{
				TrustTarget:    trustTarget,
				Command:        reviewInvocation(cmd, args),
				AgentOverride:  agentOverride,
				ShowConfig:     showConfig,
				ShowConfigJSON: showConfigJSON,
			}
			if target != "" {
				return runTargetReview(ctx, cmd, targetReviewRequest{
					Target:          target,
					Positional:      args,
					ProfileOverride: profileOverride,
					CleanupWorktree: cleanupWorktree,
					ShowConfig:      showConfig,
					ShowConfigJSON:  showConfigJSON,
					ModeSelected:    configure || edit || findings || listProfiles || listAgents || listModels,
					Gate:            gateOpts,
				}, deps)
			}
			if cleanupWorktree {
				return errors.New("--cleanup-worktree requires --target")
			}

			if listModels {
				return runReviewListModels(ctx, cmd, agentOverride, deps)
			}
			if listAgents {
				listProfile := profileOverride
				if len(args) == 1 {
					listProfile = args[0]
				}
				return runReviewListAgents(ctx, cmd, listProfile, deps)
			}
			if listProfiles {
				return runReviewListProfiles(ctx, cmd, deps)
			}

			modes := 0
			for _, enabled := range []bool{configure, edit, findings} {
				if enabled {
					modes++
				}
			}
			if modes > 1 {
				return errors.New("--configure, --edit, and --findings are mutually exclusive")
			}
			if modelOverride != "" && agentOverride == "" {
				return errors.New("--model requires --agent (the model applies to a single reviewer)")
			}
			positionalArg := ""
			if len(args) == 1 {
				positionalArg = args[0]
			}
			profileName := profileOverride
			if positionalArg != "" && !findings {
				profileName = positionalArg
			}
			if configure {
				return runReviewConfigure(ctx, cmd, profileName, reviewConfigureOptions{
					Agents:  setAgents,
					Judge:   setJudge,
					Output:  setOutput,
					Local:   setLocal,
					Task:    setTask,
					Models:  setModels,
					Slots:   setSlots,
					Configs: setConfigs,
				}, deps)
			}
			if edit {
				if !reviewCommandIsInteractive(cmd) {
					err := errors.New("--edit requires an interactive terminal")
					cmd.SilenceUsage = true
					fmt.Fprintln(cmd.ErrOrStderr(), "--edit requires an interactive terminal.")
					fmt.Fprintln(cmd.ErrOrStderr(), "Inspect current profiles with:")
					fmt.Fprintln(cmd.ErrOrStderr(), "  entire review --list")
					fmt.Fprintln(cmd.ErrOrStderr(), "For non-interactive changes, use:")
					fmt.Fprintln(cmd.ErrOrStderr(), "  entire review --configure --set-agents <agent>[,<agent>] [--set-judge <agent>]")
					return wrapReviewSilentError(deps.NewSilentError, err)
				}
				return RunReviewProfileConfigPicker(ctx, cmd.OutOrStdout(), deps.GetAgentsWithHooksInstalled, profileName)
			}
			if findings {
				return runReviewFindings(ctx, cmd, positionalArg, deps.NewSilentError)
			}
			// The flag flows through unmapped: RunConfig.ReviewerTimeout is
			// two-state (positive = hard cap, anything else = no cap), so the
			// default 0, an explicit --timeout 0, and a negative all mean
			// "reviewers run until done". The judge derives its own bound via
			// judgeTimeoutArg and is never uncapped.
			if targetPrompt := takeTargetChildPrompt(); targetPrompt != "" && !cmd.Flags().Changed("prompt") {
				perRunPrompt = targetPrompt
			}
			return runReview(ctx, cmd, agentOverride, modelOverride, baseOverride, profileName, perRunPrompt, reviewTimeout, gateOpts, deps)
		},
	}
	cmd.Flags().BoolVar(&configure, "configure", false, "set up a review profile; shows available agents and accepts --set-* flags for non-interactive config")
	cmd.Flags().StringSliceVar(&setAgents, "set-agents", nil, "with --configure: reviewer agents for the profile (comma-separated)")
	cmd.Flags().StringVar(&setJudge, "set-judge", "", "with --configure: the consolidating judge as agent[=model]")
	cmd.Flags().StringVar(&setOutput, "set-output", "", "with --configure: where the verdict is delivered (local or trail)")
	cmd.Flags().BoolVar(&setLocal, "local", false, "with --configure: save the profile to .entire/settings.local.json (per-developer) instead of .entire/settings.json")
	cmd.Flags().StringVar(&setTask, "set-task", "", "with --configure: the profile's canonical task text")
	cmd.Flags().StringArrayVar(&setModels, "set-model", nil, "with --configure: per-reviewer model as agent=model (repeatable)")
	cmd.Flags().StringArrayVar(&setSlots, "set-slot", nil, "with --configure: a reviewer slot as agent[=model] (repeatable; same agent/model may repeat)")
	cmd.Flags().StringArrayVar(&setConfigs, "set-config", nil, "with --configure: a reviewer's own agent config as reviewer=<config.json|isolated|none> (repeatable; saved to clone-local preferences, or .entire/settings.local.json with --local)")
	cmd.Flags().BoolVar(&edit, "edit", false, "re-open the advanced review profile skill picker")
	cmd.Flags().BoolVar(&findings, "findings", false, "browse local review findings; pass a handle to print one saved run")
	cmd.Flags().BoolVar(&listAgents, "agents", false, "list the reviewer agents you can pass to --agent for the selected profile")
	cmd.Flags().BoolVar(&listModels, "models", false, "list the models each review agent advertises (optionally filtered by --agent)")
	cmd.Flags().BoolVar(&listProfiles, "list", false, "list configured review profiles (reviewers and judge)")
	cmd.Flags().StringVar(&agentOverride, "agent", "", "run one configured reviewer from the selected profile")
	cmd.Flags().StringVar(&modelOverride, "model", "", "override the model for the --agent reviewer (requires --agent)")
	cmd.Flags().StringVar(&profileOverride, "profile", "", "review profile to run (default: review_default_profile or general)")
	cmd.Flags().StringVar(&perRunPrompt, "prompt", "", "one-off instructions appended to this review run")
	cmd.Flags().StringVar(&baseOverride, "base", "", "git ref to scope the review against (default: origin/HEAD → origin/main → origin/master → main → master)")
	cmd.Flags().StringVar(&target, "target", "", "branch, trail ID, or Entire trail URL to check out in a worktree and review")
	cmd.Flags().BoolVar(&cleanupWorktree, "cleanup-worktree", false, "remove a newly-created target worktree after a successful review (interactive runs ask when omitted)")
	registerTrustFlags(cmd, &trustTarget, &showConfig, &showConfigJSON)
	cmd.Flags().DurationVar(&reviewTimeout, "timeout", 0, "optional hard cap per reviewer (default: none — reviewers run until they finish, like a skill invoked directly in a session). When set, it also bounds the consolidating judge; unset, the judge keeps its own 20m default")
	// The listing modes and the action modes each select a distinct command
	// behavior; combining them silently runs one and drops the rest, so reject
	// the combination up front with a clear cobra error.
	cmd.MarkFlagsMutuallyExclusive("configure", "edit", "findings", "list", "agents", "models", "show-config")
	return cmd
}

// reviewConfigureOptions carries the non-interactive `--configure` inputs.
type reviewConfigureOptions struct {
	Agents []string // reviewer agent names (--set-agents)
	Judge  string   // consolidating judge as "agent[=model]" (--set-judge)
	Output string   // output destination: local|trail (--set-output)
	Local  bool     // save to local settings file instead of project (--local)
	Task   string   // profile task text (--set-task)
	Models []string // per-reviewer "agent=model" entries (--set-model)
	Slots  []string // reviewer slots as "agent[=model]" entries (--set-slot)
	// Configs are reviewer agent configs as "reviewer=<file|isolated|none>" (--set-config).
	Configs []string
}

// reviewCommandIsInteractive requires the exact stdin consumed by huh and
// Bubble Tea, plus stdout, to be terminals. CanPromptInteractively adds the
// independent policy gate for tests, CI, and agent subprocess sentinels; a
// controlling /dev/tty alone is insufficient because stdin may still be piped.
func reviewCommandIsInteractive(cmd *cobra.Command) bool {
	hardDisabled := reviewInteractivityHardDisabled(
		os.Getenv(interactive.EnvTestTTY),
		os.Getenv("CI"),
		interactive.UnderTest(),
	)
	return reviewTTYIsInteractive(
		interactive.IsTerminalReader(cmd.InOrStdin()),
		interactive.IsTerminalWriter(cmd.OutOrStdout()),
		interactive.CanPromptInteractively(),
		hardDisabled,
	)
}

func reviewInteractivityHardDisabled(testTTY, ci string, underTest bool) bool {
	// Match CanPromptInteractively's precedence: ENTIRE_TEST_TTY=1 may opt an
	// in-process test into interaction, while tests without that explicit
	// override must never read from a developer's real terminal.
	if testTTY != "" {
		return testTTY != "1"
	}
	return underTest || envflag.Truthy(ci)
}

func reviewTTYIsInteractive(stdinTTY, stdoutTTY, canPrompt, hardDisabled bool) bool {
	// Real stdio terminals are necessary but not sufficient: agent shells can
	// allocate a PTY while advertising that no human is available through the
	// sentinels enforced by CanPromptInteractively.
	return !hardDisabled && stdinTTY && stdoutTTY && canPrompt
}

func (o reviewConfigureOptions) scripted() bool {
	// Local selects the destination only; by itself it must not force the
	// non-interactive/scripted path. `entire review --configure --local` should
	// still run the guided picker and preselect the local settings file.
	return len(o.Agents) > 0 || o.Judge != "" || o.Output != "" || o.Task != "" || len(o.Models) > 0 || len(o.Slots) > 0 || len(o.Configs) > 0
}

func runReviewConfigure(ctx context.Context, cmd *cobra.Command, profileOverride string, opts reviewConfigureOptions, deps Deps) error {
	out := cmd.OutOrStdout()
	silentErr := deps.NewSilentError
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		cmd.SilenceUsage = true
		fmt.Fprintln(cmd.ErrOrStderr(), "Not a git repository. Run `entire enable` first.")
		return silentErr(errors.New("not a git repository"))
	}
	s, err := settings.Load(ctx)
	if err != nil {
		cmd.SilenceUsage = true
		tuiutil.FprintfTerminalText(cmd.ErrOrStderr(), "Failed to load settings: %v\n", err)
		return silentErr(err)
	}
	if s == nil {
		s = &settings.EntireSettings{}
	}
	applyLegacyReviewProfileFallback(s)
	profileName := strings.TrimSpace(profileOverride)
	if profileName == "" {
		profileName = strings.TrimSpace(s.ReviewDefaultProfile)
	}
	if profileName == "" {
		profileName = DefaultProfileName
	}
	installed := deps.GetAgentsWithHooksInstalled(ctx)

	// Scripted path: build + save the profile from --set-* flags, no TUI. The
	// destination is the --local flag (default: project settings).
	if len(opts.Configs) > 0 && !opts.withoutConfigs().scripted() {
		return configureAgentConfigs(ctx, cmd, profileName, opts.Configs, silentErr)
	}
	if opts.scripted() {
		fail := func(err error) error {
			cmd.SilenceUsage = true
			return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
		}
		if profileHasUnverifiedFields(s, profileName, s.ReviewProfiles[profileName]) {
			return fail(errUnverifiedLocalProfile(profileName, "--configure"))
		}
		profile, buildErr := buildConfiguredProfile(ctx, profileName, opts, s, deps)
		if buildErr != nil {
			return fail(buildErr)
		}
		scope := reviewScopeProject
		if opts.Local {
			scope = reviewScopeLocal
			// The loaded view carries configs from clone-local preferences, and
			// --set-agents rebuilds reviewers without theirs: keep exactly the
			// configs the local file already stores for the reviewers kept.
			if err := keepStoredLocalConfigs(ctx, profileName, &profile); err != nil {
				return fail(err)
			}
		}
		if err := saveReviewProfile(ctx, profileName, profile, false, scope); err != nil {
			return err
		}
		fmt.Fprintf(out, "Review profile %q saved to %s with %s.\n", profileName, scope.file(), strings.Join(sortedMapKeys(profile.Agents), ", "))
		if len(opts.Configs) > 0 {
			if err := configureAgentConfigs(ctx, cmd, profileName, opts.Configs, silentErr); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "Run `entire review %s` to start.\n", profileName)
		return nil
	}

	// Interactive path: the guided wizard already lists the agents, so don't
	// duplicate the catalog here. Pass the raw --profile value (empty when not
	// given) so the guided setup runs the "what kind of review?" type picker
	// instead of being silently defaulted to the general profile.
	if reviewCommandIsInteractive(cmd) {
		name, profile, setupErr := RunReviewGuidedSetup(ctx, out, installed, deps.ReviewerFor, strings.TrimSpace(profileOverride), false, s)
		if setupErr != nil {
			return handlePickerError(cmd, silentErr, setupErr)
		}
		scope, scopeErr := promptForSettingsScope(ctx, opts.Local)
		if scopeErr != nil {
			return handlePickerError(cmd, silentErr, scopeErr)
		}
		if err := saveReviewProfile(ctx, name, profile, false, scope); err != nil {
			return err
		}
		fmt.Fprintf(out, "Review profile %q saved to %s. Run `entire review`, or `entire review %s`, to start.\n", name, scope.file(), name)
		return nil
	}

	// Non-interactive with no --set-* flags: this is the discovery view — show
	// the available agents, current profiles, and how to configure.
	catalog := availableReviewAgents(installed, deps.ReviewerFor)
	printReviewConfigCatalog(out, profileName, catalog, s)
	return nil
}

// runReviewListModels prints the models each review-runner agent advertises
// (claude-code, codex, pi, ...). It needs no git repo or profile: model
// lists are advisory metadata. With agentFilter set, only that agent is shown.
func runReviewListModels(ctx context.Context, cmd *cobra.Command, agentFilter string, deps Deps) error {
	out := cmd.OutOrStdout()
	installed := deps.GetAgentsWithHooksInstalled(ctx)
	catalog := availableReviewAgents(installed, deps.ReviewerFor)

	if agentFilter != "" {
		filtered := make([]reviewAgentCatalogEntry, 0, 1)
		for _, e := range catalog {
			if e.Name == agentFilter {
				filtered = append(filtered, e)
			}
		}
		if len(filtered) == 0 {
			cmd.SilenceUsage = true
			err := fmt.Errorf("agent %q has no review runner adapter; available: %s", agentFilter, strings.Join(reviewAgentNames(deps), ", "))
			return printReviewSilentError(cmd.ErrOrStderr(), deps.NewSilentError, err)
		}
		catalog = filtered
	}

	for _, e := range catalog {
		fmt.Fprintf(out, "%s:\n", e.Name)
		ag, getErr := agent.Get(types.AgentName(e.Name))
		if getErr != nil {
			fmt.Fprintln(out, "  (agent unavailable)")
			continue
		}
		lister, ok := agent.AsModelLister(ag)
		if !ok {
			fmt.Fprintln(out, "  (no advertised models; pass any value your CLI accepts via --model)")
			continue
		}
		models, listErr := lister.ListModels(ctx)
		if listErr != nil || len(models) == 0 {
			fmt.Fprintln(out, "  (model list unavailable)")
			continue
		}
		for _, m := range models {
			if m.Note != "" {
				fmt.Fprintf(out, "  %-18s %s\n", m.ID, m.Note)
			} else {
				fmt.Fprintf(out, "  %s\n", m.ID)
			}
		}
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "These are common models/aliases, not an exhaustive list. Use one with:")
	fmt.Fprintln(out, "  entire review --agent <name> --model <model>")
	return nil
}

// runReviewListProfiles prints the configured review profiles with their
// reviewers and judges, marking the default. Needs settings but no review run.
func runReviewListProfiles(ctx context.Context, cmd *cobra.Command, deps Deps) error {
	out := cmd.OutOrStdout()
	s, err := settings.Load(ctx)
	if err != nil {
		cmd.SilenceUsage = true
		tuiutil.FprintfTerminalText(cmd.ErrOrStderr(), "Failed to load settings: %v\n", err)
		return deps.NewSilentError(err)
	}
	if s == nil {
		s = &settings.EntireSettings{}
	}
	applyLegacyReviewProfileFallback(s)
	profiles := nonZeroProfiles(s.ReviewProfiles)
	if len(profiles) == 0 {
		fmt.Fprintln(out, "No review profiles configured. Create one with `entire review --configure`.")
		return nil
	}
	defaultName := strings.TrimSpace(s.ReviewDefaultProfile)
	fmt.Fprintln(out, "Profiles:")
	for _, name := range sortedMapKeys(profiles) {
		p := profiles[name]
		p.Agents = nonZeroAgentConfigs(p.Agents)
		marker := ""
		if name == defaultName {
			marker = "  (default)"
		}
		fmt.Fprintf(out, "  %s%s\n", name, marker)

		reviewers := make([]string, 0, len(p.Agents))
		for _, w := range sortedMapKeys(p.Agents) {
			cfg := p.Agents[w]
			model := strings.TrimSpace(cfg.Model)
			if model == "" {
				model = "default"
			}
			label := reviewAgentName(w, cfg) + " · " + model
			if cfg.Config != nil {
				label += " · own agent config"
			}
			reviewers = append(reviewers, label)
		}
		fmt.Fprintf(out, "    reviewers: %s\n", strings.Join(reviewers, ", "))

		if j, ok := profileJudge(p); ok {
			fmt.Fprintf(out, "    judge:      %s\n", judgeLabel(j))
		}
		fmt.Fprintf(out, "    output:     %s\n", profileOutput(p))
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Run one with `entire review <name>`.")
	return nil
}

const (
	reviewHooksInstalledStatus = "hooks installed"
	reviewIsolatedStatus       = "isolated; this checkout's hooks aren't needed"
)

// reviewerIsolatedWithAdapter reports whether a reviewer runs isolated
// (its own profile config) through a review runner adapter. Each adapter's
// isolated run registers Entire's hooks itself (Claude Code settings, Codex
// session flags, Pi extension), so it doesn't need this checkout's hooks.
// Without an adapter the run is a manual marker fallback that applies no
// config, so it still needs them.
func reviewerIsolatedWithAdapter(worker string, cfg settings.ReviewConfig, reviewerFor func(string) reviewtypes.AgentReviewer) bool {
	return cfg.Config != nil && reviewerFor != nil && reviewerFor(reviewAgentName(worker, cfg)) != nil
}

// refuseUnrecordedReviews refuses a review in a repository where Entire
// isn't enabled: the reviewers' hooks still run, but Entire's hook handler
// records nothing, so the review session would be lost.
func refuseUnrecordedReviews(ctx context.Context) error {
	if settings.IsSetUpAndEnabled(ctx) {
		return nil
	}
	return errors.New("this repository does not have Entire enabled, so the review session would not be recorded; run `entire enable` first")
}

// announceIsolatedReviewers prints which reviewers use their own profile
// config, and any warnings their adapters report for an isolated run.
func announceIsolatedReviewers(ctx context.Context, errOut io.Writer, running map[string]settings.ReviewConfig, reviewerFor func(string) reviewtypes.AgentReviewer) {
	for _, worker := range sortedMapKeys(running) {
		cfg := running[worker]
		if cfg.Config == nil {
			continue
		}
		agentName := reviewAgentName(worker, cfg)
		if !reviewerIsolatedWithAdapter(worker, cfg, reviewerFor) {
			fmt.Fprintf(errOut, "%s: has its own agent config, but %s has no review runner adapter, so the config is not applied.\n", worker, agentName)
			continue
		}
		fmt.Fprintf(errOut, "%s: using your profile's agent config; this checkout's hooks, MCP servers and extensions are not loaded.\n", worker)
		warnAgentConfig(ctx, errOut, worker, cfg.Config)
		if warner, ok := reviewerFor(agentName).(reviewtypes.IsolatedRunWarner); ok {
			for _, msg := range warner.IsolatedRunWarnings(ctx) {
				fmt.Fprintf(errOut, "Warning: %s: %s.\n", worker, msg)
			}
		}
	}
}

// installedNameSet indexes installed agent names.
func installedNameSet(installed []types.AgentName) map[string]struct{} {
	set := make(map[string]struct{}, len(installed))
	for _, name := range installed {
		set[string(name)] = struct{}{}
	}
	return set
}

// reviewerHooksReady returns whether a reviewer's session can be tracked:
// this checkout has its agent's hooks installed, or it is an isolated
// reviewer that registers them itself.
func reviewerHooksReady(installed []types.AgentName, reviewerFor func(string) reviewtypes.AgentReviewer) func(string, settings.ReviewConfig) bool {
	installedSet := installedNameSet(installed)
	return func(worker string, cfg settings.ReviewConfig) bool {
		if _, ok := installedSet[reviewAgentName(worker, cfg)]; ok {
			return true
		}
		return reviewerIsolatedWithAdapter(worker, cfg, reviewerFor)
	}
}

// runReviewListAgents lists the reviewer agents valid for `--agent` in the
// resolved profile (with hook-install status). With no
// usable profile it falls back to the available review-agent catalog.
func runReviewListAgents(ctx context.Context, cmd *cobra.Command, profileOverride string, deps Deps) error {
	out := cmd.OutOrStdout()
	installed := deps.GetAgentsWithHooksInstalled(ctx)
	installedSet := installedNameSet(installed)

	s, err := settings.Load(ctx)
	if err == nil && s != nil {
		if name, profile, selErr := selectReviewProfile(s, profileOverride); selErr == nil {
			profile.Agents = nonZeroAgentConfigs(profile.Agents)
			fmt.Fprintf(out, "Reviewers in profile %q (pass one to --agent):\n", name)
			for _, worker := range sortedMapKeys(profile.Agents) {
				cfg := profile.Agents[worker]
				status := reviewHooksInstalledStatus
				_, installedHooks := installedSet[reviewAgentName(worker, cfg)]
				switch {
				case installedHooks:
				case reviewerIsolatedWithAdapter(worker, cfg, deps.ReviewerFor):
					status = reviewIsolatedStatus
				default:
					status = "hooks NOT installed; run `entire agent add " + reviewAgentName(worker, cfg) + "`"
				}
				fmt.Fprintf(out, "  %s: %s\n", reviewWorkerLabel(worker, cfg), status)
			}
			if refuseUnrecordedReviews(ctx) != nil {
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Entire is not enabled in this repository; run `entire enable` before reviewing.")
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "See all available agents and profiles with `entire review --configure`.")
			return nil
		}
	}

	// No usable profile: show the catalog of available review agents instead.
	catalog := availableReviewAgents(installed, deps.ReviewerFor)
	fmt.Fprintln(out, "No review profile configured yet. Available review agents:")
	for _, e := range catalog {
		status := "not installed; run `entire agent add " + e.Name + "`"
		if e.Installed {
			status = reviewHooksInstalledStatus
		}
		fmt.Fprintf(out, "  %-14s %s\n", e.Name, status)
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Configure a profile with `entire review --configure`.")
	return nil
}

// reviewAgentCatalogEntry is one row in the `--configure` discovery listing.
type reviewAgentCatalogEntry struct {
	Name      string
	Installed bool
}

// availableReviewAgents lists every registered agent that has a review-runner
// adapter (claude-code, codex, pi, ...), marking which have hooks
// installed in this repo. Derived from the registry + deps.ReviewerFor so it
// never drifts from the set of agents `entire review` can actually launch.
func availableReviewAgents(installed []types.AgentName, reviewerFor func(string) reviewtypes.AgentReviewer) []reviewAgentCatalogEntry {
	installedSet := installedNameSet(installed)
	var out []reviewAgentCatalogEntry
	for _, name := range agent.List() {
		ns := string(name)
		if reviewerFor(ns) == nil {
			continue
		}
		_, ok := installedSet[ns]
		out = append(out, reviewAgentCatalogEntry{Name: ns, Installed: ok})
	}
	return out
}

func printReviewConfigCatalog(out io.Writer, profileName string, catalog []reviewAgentCatalogEntry, s *settings.EntireSettings) {
	fmt.Fprintln(out, "Available review agents:")
	if len(catalog) == 0 {
		fmt.Fprintln(out, "  (none; install one with `entire agent add claude-code`)")
	}
	for _, e := range catalog {
		status := "not installed; run `entire agent add " + e.Name + "`"
		if e.Installed {
			status = reviewHooksInstalledStatus
		}
		fmt.Fprintf(out, "  %-14s %s\n", e.Name, status)
	}

	fmt.Fprintln(out)
	profiles := nonZeroProfiles(s.ReviewProfiles)
	if len(profiles) == 0 {
		fmt.Fprintln(out, "Configured profiles: (none yet)")
	} else {
		fmt.Fprintln(out, "Configured profiles:")
		for _, name := range sortedMapKeys(profiles) {
			p := profiles[name]
			marker := ""
			if name == strings.TrimSpace(s.ReviewDefaultProfile) {
				marker = " (default)"
			}
			line := fmt.Sprintf("  %s%s: %s", name, marker, strings.Join(sortedMapKeys(p.Agents), ", "))
			if j, ok := profileJudge(p); ok {
				line += "  judge=" + j.agent
			}
			if profileOutput(p) == ReviewOutputTrail {
				line += "  output=trail"
			}
			fmt.Fprintln(out, line)
		}
	}

	fmt.Fprintln(out)
	fmt.Fprintf(out, "Configure %q non-interactively, e.g.:\n", profileName)
	fmt.Fprintf(out, "  entire review --configure --profile %s --set-agents %s --set-judge <agent>\n",
		profileName, exampleAgentList(catalog))
}

func exampleAgentList(catalog []reviewAgentCatalogEntry) string {
	names := make([]string, 0, len(catalog))
	for _, e := range catalog {
		if e.Installed {
			names = append(names, e.Name)
		}
	}
	if len(names) == 0 {
		return "claude-code,codex"
	}
	if len(names) > 2 {
		names = names[:2]
	}
	return strings.Join(names, ",")
}

// buildConfiguredProfile produces a ReviewProfileConfig from --set-* flags,
// merging onto any existing profile so unspecified profile-level fields
// (task, master_model) are preserved.
func buildConfiguredProfile(ctx context.Context, profileName string, opts reviewConfigureOptions, s *settings.EntireSettings, deps Deps) (settings.ReviewProfileConfig, error) {
	profile := s.ReviewProfiles[profileName]

	if len(opts.Agents) > 0 || len(opts.Slots) > 0 {
		agents := make(map[string]settings.ReviewConfig, len(opts.Agents)+len(opts.Slots))
		for _, raw := range opts.Agents {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			if deps.ReviewerFor(name) == nil {
				return settings.ReviewProfileConfig{}, fmt.Errorf("agent %q has no review runner adapter; available: %s", name, strings.Join(reviewAgentNames(deps), ", "))
			}
			// Keyed by the bare agent name so `--set-model agent=model` can target
			// it; one default-model slot per agent.
			agents[name] = defaultReviewAgentConfig(profileName, name)
		}
		for _, raw := range opts.Slots {
			rawName, model, _ := strings.Cut(raw, "=")
			name := strings.TrimSpace(rawName)
			model = strings.TrimSpace(model)
			if name == "" {
				continue
			}
			if deps.ReviewerFor(name) == nil {
				return settings.ReviewProfileConfig{}, fmt.Errorf("agent %q has no review runner adapter; available: %s", name, strings.Join(reviewAgentNames(deps), ", "))
			}
			// Each slot is its own worker; workerIDForAgentModel disambiguates
			// duplicates (claude-code, claude-code-2, claude-code:opus, …).
			cfg := defaultReviewAgentConfig(profileName, name)
			cfg.Agent = name
			cfg.Model = model
			agents[workerIDForAgentModel(name, model, agents)] = cfg
		}
		if len(agents) == 0 {
			return settings.ReviewProfileConfig{}, errors.New("--set-agents/--set-slot listed no usable agents")
		}
		profile.Agents = agents
	}
	if len(nonZeroAgentConfigs(profile.Agents)) == 0 {
		return settings.ReviewProfileConfig{}, errors.New("profile has no agents; pass --set-agents or --set-slot")
	}

	for _, raw := range opts.Models {
		key, model, ok := strings.Cut(raw, "=")
		key = strings.TrimSpace(key)
		model = strings.TrimSpace(model)
		if !ok || key == "" || model == "" {
			return settings.ReviewProfileConfig{}, fmt.Errorf("invalid --set-model %q; expected agent=model", raw)
		}
		workerName, _, selErr := selectProfileWorker(profile, key)
		if selErr != nil {
			return settings.ReviewProfileConfig{}, fmt.Errorf("--set-model %q: %w", raw, selErr)
		}
		cfg := profile.Agents[workerName]
		cfg.Model = model
		profile.Agents[workerName] = cfg
	}

	if opts.Task != "" {
		profile.Task = opts.Task
	}
	if strings.TrimSpace(profile.Task) == "" {
		profile.Task = profileTask(profileName, settings.ReviewProfileConfig{})
	}

	// Judge: explicit --set-judge wins; otherwise a multi-reviewer profile gets
	// an auto-selected judge, and a single-reviewer profile needs none.
	reviewerCount := len(nonZeroAgentConfigs(profile.Agents))
	switch {
	case strings.TrimSpace(opts.Judge) != "":
		rawName, model, _ := strings.Cut(opts.Judge, "=")
		name := strings.TrimSpace(rawName)
		if name == "" {
			return settings.ReviewProfileConfig{}, errors.New("--set-judge needs an agent name")
		}
		// A judge consolidates the reviewers' reports via text generation, so it
		// must be a known agent that can write a verdict. Validate up front rather
		// than failing at synthesis time.
		if !agentSupportsTextGeneration(ctx, name) {
			if _, getErr := agent.Get(types.AgentName(name)); getErr != nil {
				return settings.ReviewProfileConfig{}, fmt.Errorf("--set-judge %q is not a known agent", name)
			}
			return settings.ReviewProfileConfig{}, fmt.Errorf("--set-judge %q cannot write a verdict (the agent has no text generation); choose an agent that supports text generation", name)
		}
		profile.Judge = &settings.ReviewConfig{Agent: name, Model: strings.TrimSpace(model)}
	case reviewerCount > 1 && (profile.Judge == nil || profile.Judge.IsZero()):
		if j, ok := defaultJudge(ctx, profile.Agents); ok {
			profile.Judge = &settings.ReviewConfig{Agent: j.agent, Model: j.model}
		}
	case reviewerCount <= 1:
		profile.Judge = nil
	}

	if opts.Output != "" {
		out, outErr := normalizeReviewOutput(opts.Output)
		if outErr != nil {
			return settings.ReviewProfileConfig{}, outErr
		}
		// Store only the non-default destination so local profiles stay clean.
		if out == ReviewOutputTrail {
			profile.Output = ReviewOutputTrail
		} else {
			profile.Output = ""
		}
	}
	return profile, nil
}

func reviewAgentNames(deps Deps) []string {
	var names []string
	for _, name := range agent.List() {
		if deps.ReviewerFor(string(name)) != nil {
			names = append(names, string(name))
		}
	}
	return names
}

// judgeTimeoutArg maps the reviewer --timeout value to the judge's
// ProviderTimeout. The judge is a single text-generation call with no event
// stream, so unlike reviewers it always keeps a bound: an explicit positive
// --timeout governs it, anything else (unset, 0, or a negative like
// `--timeout -5m`) maps to 0 so the synthesis default (20m) applies — a
// reviewer-side "no cap" must never leak through as "judge unbounded".
func judgeTimeoutArg(reviewerArg time.Duration) time.Duration {
	return max(reviewerArg, 0)
}

// reviewProfileSelection is the resolved profile; done means setup ended the run.
type reviewProfileSelection struct {
	name      string
	profile   settings.ReviewProfileConfig
	installed []types.AgentName
	done      bool
}

// resolveReviewProfile selects the profile, running setup or the chooser if needed.
func resolveReviewProfile(ctx context.Context, cmd *cobra.Command, profileOverride, agentOverride string, deps Deps) (reviewProfileSelection, error) {
	out := cmd.OutOrStdout()
	silentErr := deps.NewSilentError

	// 1. Pre-flight: must be in a git repo.
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		cmd.SilenceUsage = true
		fmt.Fprintln(cmd.ErrOrStderr(), "Not a git repository. Run `entire enable` first.")
		return reviewProfileSelection{}, silentErr(errors.New("not a git repository"))
	}

	// 2. Load config. A load error means the settings file exists but is
	// malformed (Load returns a default-filled object when the file is
	// missing). Surface the error instead of silently opening the picker,
	// which would cause the config writer to write over the user's other
	// settings with an empty EntireSettings{}.
	s, err := settings.Load(reviewSettingsContext(ctx))
	if err != nil {
		cmd.SilenceUsage = true
		tuiutil.FprintfTerminalText(cmd.ErrOrStderr(), "Failed to load settings: %v\n", err)
		fmt.Fprintln(cmd.ErrOrStderr(),
			"Fix your Entire settings or clone-local review preferences and re-run `entire review`.")
		return reviewProfileSelection{}, silentErr(err)
	}
	installed := deps.GetAgentsWithHooksInstalled(ctx)
	if s == nil {
		s = &settings.EntireSettings{}
	}
	applyLegacyReviewProfileFallback(s)

	profileOverride = strings.TrimSpace(profileOverride)
	interactiveTTY := reviewCommandIsInteractive(cmd)

	// Bare `entire review` never auto-runs a profile. Without a TTY we cannot
	// prompt, so list the profiles (or point at setup) and require an explicit
	// selection rather than silently spawning a default crew.
	if profileOverride == "" && !interactiveTTY {
		cmd.SilenceUsage = true
		eo := cmd.ErrOrStderr()
		if profs := nonZeroProfiles(s.ReviewProfiles); len(profs) > 0 {
			ns := sortedMapKeys(profs)
			tuiutil.FprintfTerminalText(eo, "Specify a profile to review, e.g. `entire review %s`.\n", ns[0])
			tuiutil.FprintfTerminalText(eo, "Configured profiles: %s\n", strings.Join(ns, ", "))
		} else {
			fmt.Fprintln(eo, "No review profiles configured. Run `entire review --configure` in a terminal first.")
		}
		return reviewProfileSelection{}, silentErr(errors.New("no profile specified"))
	}

	// Trigger first-run setup when no usable profile exists. Counting only
	// non-zero profiles means a placeholder/empty entry (e.g. an empty
	// `general` profile in a hand-edited preferences file) still routes through
	// guided setup / the non-interactive default instead of dead-ending later in
	// selectReviewProfile with "every profile is empty".
	if len(nonZeroProfiles(s.ReviewProfiles)) == 0 {
		profileForSetup := profileOverride
		var profile settings.ReviewProfileConfig
		// Non-interactive first run writes the shared project settings; interactive
		// setup asks the user where to save below.
		saveScope := reviewScopeProject
		guidedSetup := interactiveTTY
		if guidedSetup {
			var setupErr error
			profileForSetup, profile, setupErr = RunReviewGuidedSetup(ctx, out, installed, deps.ReviewerFor, profileForSetup, true, s)
			if setupErr != nil {
				return reviewProfileSelection{}, handlePickerError(cmd, silentErr, setupErr)
			}
			scope, scopeErr := promptForSettingsScope(ctx, false)
			if scopeErr != nil {
				return reviewProfileSelection{}, handlePickerError(cmd, silentErr, scopeErr)
			}
			saveScope = scope
		} else {
			if profileForSetup == "" {
				profileForSetup = DefaultProfileName
			}
			defaultProfile, defaultErr := defaultReviewProfileForInstalledAgents(ctx, profileForSetup, installed, deps.ReviewerFor)
			if defaultErr != nil {
				cmd.SilenceUsage = true
				return reviewProfileSelection{}, printReviewSilentError(cmd.ErrOrStderr(), silentErr, defaultErr)
			}
			profile = defaultProfile
			fmt.Fprintf(out, "No review profiles found; using default %q profile with %s.\n", profileForSetup, strings.Join(sortedMapKeys(profile.Agents), ", "))
			fmt.Fprintln(out, "Configure later with `entire review --configure`.")
			fmt.Fprintln(out)
		}
		if saveErr := saveReviewProfile(reviewSettingsContext(ctx), profileForSetup, profile, false, saveScope); saveErr != nil {
			return reviewProfileSelection{}, saveErr
		}
		s.ReviewProfiles = map[string]settings.ReviewProfileConfig{profileForSetup: profile}
		s.ReviewDefaultProfile = profileForSetup
		// The user just chose this profile in setup; treat it as the selection so
		// the chooser below doesn't prompt again.
		profileOverride = profileForSetup
		if guidedSetup {
			runNow, confirmErr := ConfirmRunReviewNow(ctx, out)
			if confirmErr != nil {
				return reviewProfileSelection{}, handlePickerError(cmd, silentErr, confirmErr)
			}
			if !runNow {
				return reviewProfileSelection{done: true}, nil
			}
			fmt.Fprintln(out)
		}
	}

	// Interactive bare `entire review` with existing profiles: require a choice
	// instead of defaulting silently.
	if profileOverride == "" {
		picked, pickErr := promptForProfileToRun(ctx, s)
		if pickErr != nil {
			return reviewProfileSelection{}, handlePickerError(cmd, silentErr, pickErr)
		}
		profileOverride = picked
	}

	profileName, profile, err := selectReviewProfile(s, profileOverride)
	if err != nil {
		cmd.SilenceUsage = true
		return reviewProfileSelection{}, printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
	}
	notifyDroppedReviewPrompts(cmd.ErrOrStderr(), s, profileName)
	// A reviewer config the user set locally but that can't be honored must
	// stop the review: running it with the checkout's config instead would
	// silently undo the isolation they asked for.
	var unverified []string
	for _, rej := range s.AgentPromptRejections() {
		if settings.AgentConfigRejectionUnverified(rej) {
			unverified = append(unverified, rej.Field)
		}
	}
	if field, ok := unverifiedReviewerConfig(unverified, profileName, profile, agentOverride); ok {
		cmd.SilenceUsage = true
		err := fmt.Errorf("%s can't be applied: .entire/settings.local.json could not be verified as untracked; untrack it (git rm --cached .entire/settings.local.json) or remove the profile from it, then set the config again with entire review --configure %s --set-config", field, profileName)
		tuiutil.FprintfTerminalText(cmd.ErrOrStderr(), "Not run: %s\n", err.Error())
		return reviewProfileSelection{}, silentErr(err)
	}
	profile.Task = profileTask(profileName, profile)
	profile.Agents = nonZeroAgentConfigs(profile.Agents)
	return reviewProfileSelection{name: profileName, profile: profile, installed: installed}, nil
}

// printBlockedTools reports tools a reviewer tried to call but its permission
// settings denied, and where to allow them. The review itself completed.
func printBlockedTools(w io.Writer, profileName string, summary reviewtypes.RunSummary) {
	for _, run := range summary.AgentRuns {
		var names []string
		allow := ""
		for _, ev := range run.Buffer {
			if blocked, ok := ev.(reviewtypes.ToolsBlocked); ok {
				for _, name := range blocked.Names {
					if !slices.Contains(names, name) {
						names = append(names, name)
					}
				}
				allow = blocked.Allow
			}
		}
		if len(names) == 0 {
			continue
		}
		fmt.Fprintf(w, "%s: its permission settings blocked %s.\n", run.Name, strings.Join(names, ", "))
		fmt.Fprintf(w, "  To allow them, %s; update the profile config with entire review --configure %s --set-config <reviewer>=<file>.\n", allow, profileName)
	}
}

// errUnverifiedLocalProfile refuses to save profileName from a view that is
// missing what Load dropped from an unverified local file.
func errUnverifiedLocalProfile(profileName, flag string) error {
	return fmt.Errorf("review profile %q is in .entire/settings.local.json, which could not be verified as untracked, so its prompts and reviewer configs aren't loaded and saving would erase them; untrack it (git rm --cached .entire/settings.local.json) and run %s again", profileName, flag)
}

// keepStoredLocalConfigs sets each reviewer's config in profile to the one the
// local settings file stores for it, if any.
func keepStoredLocalConfigs(ctx context.Context, profileName string, profile *settings.ReviewProfileConfig) error {
	_, raw, err := loadReviewSettingsRaw(ctx, reviewScopeLocal)
	if err != nil {
		return err
	}
	stored, err := decodeRawReviewProfiles(raw)
	if err != nil {
		return err
	}
	agents := make(map[string]settings.ReviewConfig, len(profile.Agents))
	for worker, cfg := range profile.Agents {
		cfg.Config = stored[profileName].Agents[worker].Config
		agents[worker] = cfg
	}
	profile.Agents = agents
	return nil
}

// profileHasUnverifiedFields reports whether Load dropped any of profileName's
// prompts or reviewer configs because the local file holding them could not be
// verified.
func profileHasUnverifiedFields(s *settings.EntireSettings, profileName string, profile settings.ReviewProfileConfig) bool {
	prefix := "review_profiles." + profileName + "."
	fields := []string{prefix + "task", prefix + "judge.prompt"}
	for worker := range profile.Agents {
		fields = append(fields, prefix+"agents."+worker+".prompt", prefix+"agents."+worker+".config")
	}
	for _, rej := range s.AgentPromptRejections() {
		if settings.RejectionUnverified(rej) && slices.Contains(fields, rej.Field) {
			return true
		}
	}
	return false
}

// unverifiedReviewerConfig returns the first of the unverified (dropped)
// config fields that belongs to a reviewer of profileName that will run.
func unverifiedReviewerConfig(unverified []string, profileName string, profile settings.ReviewProfileConfig, agentOverride string) (string, bool) {
	workers := sortedStringKeys(profile.Agents)
	if agentOverride != "" {
		if worker, _, err := selectProfileWorker(profile, agentOverride); err == nil {
			workers = []string{worker}
		}
	}
	for _, worker := range workers {
		field := "review_profiles." + profileName + ".agents." + worker + ".config"
		if slices.Contains(unverified, field) {
			return field, true
		}
	}
	return "", false
}

// runReview executes the main review flow.
func runReview(ctx context.Context, cmd *cobra.Command, agentOverride, modelOverride, baseOverride, profileOverride, perRunPrompt string, timeout time.Duration, gateOpts reviewGateOptions, deps Deps) error {
	out := cmd.OutOrStdout()
	silentErr := deps.NewSilentError

	if err := gateOpts.validate(); err != nil {
		return err
	}
	if gateOpts.ShowConfig {
		return runReviewShowConfig(ctx, cmd, profileOverride, gateOpts, deps)
	}
	selection, err := resolveReviewProfile(ctx, cmd, profileOverride, agentOverride, deps)
	if err != nil || selection.done {
		return err
	}
	profileName, profile, installed := selection.name, selection.profile, selection.installed

	running := nonZeroAgentConfigs(profile.Agents)
	var workerName string
	var workerCfg settings.ReviewConfig
	if agentOverride != "" {
		var selectErr error
		workerName, workerCfg, selectErr = selectProfileWorker(profile, agentOverride)
		if selectErr != nil {
			cmd.SilenceUsage = true
			err := fmt.Errorf("%w in review profile %q", selectErr, profileName)
			return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
		}
		running = map[string]settings.ReviewConfig{workerName: workerCfg}
	}
	// Refuse before the trust gate asks for approval.
	if err := refuseUnrecordedReviews(ctx); err != nil {
		cmd.SilenceUsage = true
		return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
	}

	// Gate before the reviewers load the checkout's configuration.
	if err := gatePlainReview(ctx, cmd, gateOpts, profileTrustAgents(profile, agentOverride), deps); err != nil {
		if errors.Is(err, errTrustCancelled) {
			return nil
		}
		return err
	}
	announceIsolatedReviewers(ctx, cmd.ErrOrStderr(), running, deps.ReviewerFor)

	outputMode := profileOutput(profile)

	if agentOverride != "" {
		cfg := workerCfg
		if modelOverride != "" {
			cfg.Model = modelOverride
		}
		return runSingleAgentPath(ctx, cmd, profileName, workerName, baseOverride, perRunPrompt, profile.Task, outputMode, timeout, cfg, installed, deps, out)
	}

	if missing := missingInstalledProfileAgents(profile.Agents, reviewerHooksReady(installed, deps.ReviewerFor)); len(missing) > 0 {
		cmd.SilenceUsage = true
		err := fmt.Errorf("hooks are not installed for review profile %q agent(s): %s; run `entire agent add <name>` first, or edit the profile", profileName, strings.Join(missing, ", "))
		return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
	}

	eligible := ComputeEligibleConfiguredForProfile(profile, installed, deps.ReviewerFor)
	switch len(eligible) {
	case 0:
		cmd.SilenceUsage = true
		err := fmt.Errorf("review profile %q has no eligible agents", profileName)
		return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
	case 1:
		cfg := profile.Agents[eligible[0].Name]
		return runSingleAgentPath(ctx, cmd, profileName, eligible[0].Name, baseOverride, perRunPrompt, profile.Task, outputMode, timeout, cfg, installed, deps, out)
	default:
		launchableEligible := computeLaunchableEligibleForProfile(profile, installed, deps.ReviewerFor)
		if len(launchableEligible) != len(eligible) {
			nonLaunchable := nonLaunchableEligibleNames(profile, eligible, deps.ReviewerFor)
			cmd.SilenceUsage = true
			err := fmt.Errorf("review profile %q includes agent(s) without review runner adapters in a fan-out run: %s. Use --agent for a single manual fallback, or remove them from the profile", profileName, strings.Join(nonLaunchable, ", "))
			return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
		}
		// Require a consolidating judge (explicit or auto-selected). A judge that
		// can't actually write a verdict (no text generation) is tolerated here and
		// handled at synthesis time, where it fails gracefully ("final report
		// unavailable").
		judge, ok := resolveJudge(ctx, profile)
		if !ok {
			cmd.SilenceUsage = true
			err := fmt.Errorf("review profile %q has multiple reviewers but no judge that can write a verdict; set review_profiles.%s.judge", profileName, profileName)
			return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
		}
		return runMultiAgentPath(ctx, cmd, profileName, profile, launchableEligible, judge, outputMode, timeout, baseOverride, perRunPrompt, deps, out)
	}
}

func missingInstalledProfileAgents(configured map[string]settings.ReviewConfig, ready func(string, settings.ReviewConfig) bool) []string {
	var missing []string
	for name, cfg := range configured {
		if cfg.IsZero() {
			continue
		}
		if !ready(name, cfg) {
			missing = append(missing, reviewWorkerLabel(name, cfg))
		}
	}
	sort.Strings(missing)
	return missing
}

func nonLaunchableEligibleNames(profile settings.ReviewProfileConfig, eligible []AgentChoice, reviewerFor func(string) reviewtypes.AgentReviewer) []string {
	var out []string
	for _, c := range eligible {
		cfg := profile.Agents[c.Name]
		if reviewerFor(reviewAgentName(c.Name, cfg)) == nil {
			out = append(out, reviewWorkerLabel(c.Name, cfg))
		}
	}
	sort.Strings(out)
	return out
}

// confirmReReviewOrProceed implements the "HEAD already reviewed" guard.
// It returns (proceed, err). When the checkpoint has no prior review it returns
// (true, nil). In a non-interactive context it cannot prompt, so it proceeds
// (the user explicitly invoked `entire review`) after printing a note rather
// than blocking on a confirm form that would error out.
func confirmReReviewOrProceed(ctx context.Context, out io.Writer, deps Deps, canPrompt bool) (bool, error) {
	reviewed, meta := deps.HeadHasReviewCheckpoint(ctx)
	if !reviewed {
		return true, nil
	}
	if !canPrompt {
		fmt.Fprintf(out, "Note: HEAD was already reviewed (%s); re-running.\n", meta)
		return true, nil
	}
	var proceed bool
	form := newAccessibleForm(huh.NewGroup(
		huh.NewConfirm().
			Title(fmt.Sprintf("Already reviewed: %s. Proceed anyway?", meta)).
			Value(&proceed),
	))
	if err := form.RunWithContext(ctx); err != nil {
		return false, err //nolint:wrapcheck // propagate huh cancellation
	}
	return proceed, nil
}

// runSingleAgentPath completes a single-agent review: verifies hooks + skills,
// guards against re-review, resolves scope, then dispatches via Run or
// RunMarkerFallback.
func runSingleAgentPath(
	ctx context.Context,
	cmd *cobra.Command,
	profileName, workerName, baseOverride, perRunPrompt, task, outputMode string,
	timeout time.Duration,
	cfg settings.ReviewConfig,
	installed []types.AgentName,
	deps Deps,
	out io.Writer,
) error {
	silentErr := deps.NewSilentError
	agentName := reviewAgentName(workerName, cfg)
	displayName := reviewWorkerLabel(workerName, cfg)

	// 3.5. Verify hooks are installed for the selected agent, unless it is an
	// isolated reviewer that registers Entire's hooks itself.
	if !reviewerHooksReady(installed, deps.ReviewerFor)(workerName, cfg) {
		cmd.SilenceUsage = true
		tuiutil.FprintfTerminalText(cmd.ErrOrStderr(),
			"Hooks are not installed for %q. Run `entire agent add %s` first, "+
				"or remove %q from review settings.\n",
			agentName, agentName, displayName)
		return silentErr(fmt.Errorf("hooks not installed for %s", agentName))
	}

	// 3.6. Verify configured skills are actually installed on disk.
	ag, agErr := agent.Get(types.AgentName(agentName))
	if agErr != nil {
		return fmt.Errorf("resolve agent %s: %w", agentName, agErr)
	}
	if err := VerifyConfiguredSkillsInstalled(ctx, ag, cfg); err != nil {
		cmd.SilenceUsage = true
		return printReviewSilentError(cmd.ErrOrStderr(), silentErr, err)
	}

	// 4. Re-run guard: check if HEAD's checkpoint already has a review.
	canPrompt := reviewCommandIsInteractive(cmd)
	if proceed, guardErr := confirmReReviewOrProceed(ctx, out, deps, canPrompt); guardErr != nil {
		fmt.Fprintln(out, "prompt cancelled")
		return silentErr(guardErr)
	} else if !proceed {
		fmt.Fprintln(out, "Review cancelled.")
		return nil
	}

	// 5. Resolve HEAD SHA and worktree root.
	worktreeRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		cmd.SilenceUsage = true
		return fmt.Errorf("resolve worktree root: %w", err)
	}

	// 6. Resolve HEAD SHA and detect scope.
	headSHA, shaErr := currentHeadSHA(ctx, worktreeRoot)
	if shaErr != nil {
		cmd.SilenceUsage = true
		return fmt.Errorf("resolve HEAD: %w", shaErr)
	}
	scopeBaseRef, scopeErr := detectScope(ctx, worktreeRoot, baseOverride, out)
	if scopeErr != nil {
		cmd.SilenceUsage = true
		return scopeErr
	}
	findingScope := reviewTrailScope(ctx, out, outputMode, worktreeRoot, scopeBaseRef)
	checkpointContext := ""
	if deps.ReviewCheckpointContext != nil {
		checkpointContext = deps.ReviewCheckpointContext(ctx, worktreeRoot, scopeBaseRef)
	}

	runCfg := reviewtypes.RunConfig{
		ProfileName:       profileName,
		Task:              task,
		PerRunPrompt:      perRunPrompt,
		ScopeBaseRef:      scopeBaseRef,
		CheckpointContext: checkpointContext,
		StartingSHA:       headSHA,
		ReviewerTimeout:   timeout,
	}
	applyReviewConfig(&runCfg, cfg)

	// 7. Branch on launchability.
	reviewer := deps.ReviewerFor(agentName)
	if reviewer == nil {
		// No review runner adapter yet: write marker (with scope-aware prompt) and print guidance.
		return RunMarkerFallback(ctx, agentName, runCfg, worktreeRoot, out)
	}
	// Set after the marker fallback, whose output is never posted to the trail.
	runCfg.TrailFindingsJSON = outputMode == ReviewOutputTrail
	reviewer = &perAgentConfiguredReviewer{name: displayName, inner: reviewer, cfg: runCfg}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	runCfg.EnrichSummary = reviewSummaryTokenEnricher(worktreeRoot, headSHA)
	sinks := composeSingleAgentSinks(singleAgentSinkInputs{
		out:               out,
		isTTY:             canPrompt,
		canPrompt:         canPrompt,
		agentName:         displayName,
		cancelRun:         cancelRun,
		trailFindingsJSON: runCfg.TrailFindingsJSON,
	})
	if tuiSink, ok := findTUISink(sinks); ok {
		tuiSink.Start()
		defer tuiSink.Wait()
	}

	summary, waitErr := Run(runCtx, reviewer, runCfg, sinks)
	printBlockedTools(cmd.ErrOrStderr(), profileName, summary)
	writePostReviewManifest(ctx, out, worktreeRoot, headSHA, summary, "", runCfg.TrailFindingsJSON)
	maybePostReviewToTrail(ctx, out, deps, outputMode, profileName, findingScope, summary, "")
	if waitErr != nil && runCtx.Err() == nil && ctx.Err() == nil {
		// Non-cancellation error: surface to caller.
		return fmt.Errorf("review run: %w", waitErr)
	}
	return nil
}

// detectScope computes the scope base ref for the current repo and prints
// a scope banner to out on success. baseOverride, when non-empty, comes from
// the `--base <ref>` flag and bypasses mainline auto-detection.
//
// Failure handling: when baseOverride is set and the ref is invalid,
// returns ("", err) so the caller can fail-loudly before spawning agents.
// Otherwise (auto-detection failed): returns "" and the caller proceeds in
// degraded mode without a scope banner.
func detectScope(ctx context.Context, worktreeRoot, baseOverride string, out io.Writer) (string, error) {
	repo, openErr := gitrepo.OpenPath(worktreeRoot)
	if openErr != nil {
		logging.Debug(ctx, "review repo open failed", slog.String("error", openErr.Error()))
		// Fail-loud when the user explicitly asked for a base. Without this
		// branch an explicit --base flag would be silently dropped on
		// PlainOpen failure, inconsistent with the ComputeScopeStats error
		// path below that aborts on bad overrides.
		if baseOverride != "" {
			return "", fmt.Errorf("--base %q given but cannot open repository at %q: %w", baseOverride, worktreeRoot, openErr)
		}
		return "", nil
	}
	defer repo.Close()
	stats, statsErr := ComputeScopeStats(ctx, repo, baseOverride)
	if statsErr != nil {
		// With an override, the user explicitly asked for a specific base.
		// A bad ref must abort before agents spawn so the user learns about
		// the typo immediately, not after a long review run.
		if baseOverride != "" {
			return "", statsErr
		}
		logging.Debug(ctx, "review scope detection failed", slog.String("error", statsErr.Error()))
		return "", nil
	}
	fmt.Fprintln(out, formatScopeBanner(stats))
	return stats.BaseRef, nil
}

// runMultiAgentPath handles the profile-native fan-out flow. Every configured
// reviewer in the selected profile runs concurrently against the same
// canonical task, then the single judge consolidates their reports into the
// final verdict.
func runMultiAgentPath(
	ctx context.Context,
	cmd *cobra.Command,
	profileName string,
	profile settings.ReviewProfileConfig,
	launchableEligible []AgentChoice,
	judge judgeSpec,
	outputMode string,
	timeout time.Duration,
	baseOverride string,
	perRunPrompt string,
	deps Deps,
	out io.Writer,
) error {
	// Resolve worktree root and HEAD SHA for scope detection.
	worktreeRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		cmd.SilenceUsage = true
		return fmt.Errorf("resolve worktree root: %w", err)
	}
	headSHA, shaErr := currentHeadSHA(ctx, worktreeRoot)
	if shaErr != nil {
		cmd.SilenceUsage = true
		return fmt.Errorf("resolve HEAD: %w", shaErr)
	}

	canPrompt := reviewCommandIsInteractive(cmd)
	if proceed, guardErr := confirmReReviewOrProceed(ctx, out, deps, canPrompt); guardErr != nil {
		fmt.Fprintln(out, "prompt cancelled")
		return deps.NewSilentError(guardErr)
	} else if !proceed {
		fmt.Fprintln(out, "Review cancelled.")
		return nil
	}

	scopeBaseRef, scopeErr := detectScope(ctx, worktreeRoot, baseOverride, out)
	if scopeErr != nil {
		cmd.SilenceUsage = true
		return scopeErr
	}
	findingScope := reviewTrailScope(ctx, out, outputMode, worktreeRoot, scopeBaseRef)
	checkpointContext := ""
	if deps.ReviewCheckpointContext != nil {
		checkpointContext = deps.ReviewCheckpointContext(ctx, worktreeRoot, scopeBaseRef)
	}
	reviewers := make([]reviewtypes.AgentReviewer, 0, len(launchableEligible))
	var excludedWorkers []string
	for _, choice := range launchableEligible {
		workerName := choice.Name
		agentCfg := profile.Agents[workerName]
		agentName := reviewAgentName(workerName, agentCfg)
		if len(agentCfg.Skills) > 0 {
			ag, agErr := agent.Get(types.AgentName(agentName))
			if agErr != nil {
				return fmt.Errorf("resolve agent %s: %w", agentName, agErr)
			}
			if err := VerifyConfiguredSkillsInstalled(ctx, ag, agentCfg); err != nil {
				// One worker's stale config must not hold the whole crew
				// hostage (e.g. codex's legacy auto-preselected "/review",
				// orphaned when its curated builtin was removed). Exclude
				// the worker loudly and let the remaining reviewers run;
				// the all-excluded case fails below.
				excludedWorkers = append(excludedWorkers, workerName)
				fmt.Fprintf(cmd.ErrOrStderr(), "skipping reviewer %s: %s\n", workerName, err.Error())
				continue
			}
		}
		reviewer := deps.ReviewerFor(agentName)
		if reviewer == nil {
			cmd.SilenceUsage = true
			return deps.NewSilentError(fmt.Errorf("agent %q has no review runner adapter but appeared in eligible list", agentName))
		}
		reviewers = append(reviewers, &perAgentConfiguredReviewer{
			name:  reviewWorkerLabel(workerName, agentCfg),
			inner: reviewer,
			cfg: runConfigWithReviewConfig(reviewtypes.RunConfig{
				ProfileName:       profileName,
				Task:              profile.Task,
				PerRunPrompt:      perRunPrompt,
				ScopeBaseRef:      scopeBaseRef,
				CheckpointContext: checkpointContext,
				TrailFindingsJSON: outputMode == ReviewOutputTrail,
				StartingSHA:       headSHA,
			}, agentCfg),
		})
	}

	if len(reviewers) == 0 {
		cmd.SilenceUsage = true
		err := fmt.Errorf("no runnable reviewers: every configured worker failed skill validation (%s); run `entire review --edit` to reconfigure",
			strings.Join(excludedWorkers, ", "))
		return printReviewSilentError(cmd.ErrOrStderr(), deps.NewSilentError, err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	agentNames := make([]string, len(reviewers))
	for i, r := range reviewers {
		agentNames[i] = r.Name()
	}
	aggregateOutput := ""
	var synthErr error

	// The single consolidating judge (resolved and validated by the caller)
	// turns the reviewers' reports into the final verdict.
	var synthProvider SynthesisProvider = AgentSynthesisProvider{AgentName: judge.agent, Model: judge.model}
	masterLabel := judgeLabel(judge)
	sinks := composeMultiAgentSinks(multiAgentSinkInputs{
		out:               out,
		isTTY:             canPrompt,
		agentNames:        agentNames,
		cancelRun:         cancelRun,
		runContext:        runCtx,
		synthesisProvider: synthProvider,
		perRunPrompt:      perRunPrompt,
		profileName:       profileName,
		task:              profile.Task,
		masterName:        masterLabel,
		trailFindingsJSON: outputMode == ReviewOutputTrail,
		judgeTimeout:      judgeTimeoutArg(timeout),
		onSynthesisResult: func(result string) {
			aggregateOutput = result
		},
		onSynthesisError: func(err error) {
			synthErr = err
		},
	})
	if tuiSink, ok := findTUISink(sinks); ok {
		tuiSink.Start()
		defer tuiSink.Wait()
	}

	runMultiCfg := reviewtypes.RunConfig{ReviewerTimeout: timeout}
	runMultiCfg.EnrichAgentRun = reviewAgentRunTokenEnricherForRuns(worktreeRoot, headSHA, plannedAgentRunsForReviewers(reviewers, runMultiCfg))
	runMultiCfg.EnrichSummary = reviewSummaryTokenEnricher(worktreeRoot, headSHA)
	summary, waitErr := RunMulti(runCtx, reviewers, runMultiCfg, sinks)
	printBlockedTools(cmd.ErrOrStderr(), profileName, summary)
	if shouldAbortMultiReview(summary, waitErr) && runCtx.Err() == nil && ctx.Err() == nil {
		// Operational failure, not a usage error — don't dump the command help.
		cmd.SilenceUsage = true
		return multiReviewFailureError(waitErr)
	}
	writePostReviewManifest(ctx, out, worktreeRoot, headSHA, summary, aggregateOutput, outputMode == ReviewOutputTrail)
	maybePostReviewToTrail(ctx, out, deps, outputMode, profileName, findingScope, summary, aggregateOutput)
	// The judge produces the review's primary deliverable — the consolidated
	// verdict. If it was attempted but failed (provider error or timeout), the
	// run produced no verdict, so exit non-zero instead of reporting success.
	// The reviewers' partial output is still recorded above. Skip when the run
	// was cancelled (Ctrl+C cancels both ctx and runCtx), which is not a failure.
	if synthErr != nil && ctx.Err() == nil && runCtx.Err() == nil {
		// Operational failure, not a usage error — don't dump the command help.
		cmd.SilenceUsage = true
		return judgeFailureError(masterLabel, synthErr)
	}
	return nil
}

// judgeFailureError reports a judge (synthesis) failure as the command's error
// so a missing verdict surfaces in the exit status. The provider's own message
// was already printed to the output; this drives the non-zero exit.
func judgeFailureError(judge string, err error) error {
	if judge != "" {
		return fmt.Errorf("review verdict unavailable: judge %s failed: %w", judge, err)
	}
	return fmt.Errorf("review verdict unavailable: %w", err)
}

// handlePickerError maps picker error sentinels to the appropriate
// command-layer response.
//   - ErrPickerCancelled → return nil (user cancelled; no error shown)
//   - other errors → surface to user
func handlePickerError(cmd *cobra.Command, silentErr func(error) error, pickErr error) error {
	if errors.Is(pickErr, ErrPickerCancelled) {
		return nil
	}
	cmd.SilenceUsage = true
	return printReviewSilentError(cmd.ErrOrStderr(), silentErr, pickErr)
}

// multiAgentSinkInputs collects the parameters composeMultiAgentSinks needs.
// It exists so tests can drive the helper with an explicit isTTY value
// instead of monkey-patching interactive helpers at run time.
//
// isTTY here means "the TUI sink is safe to compose" — production callers
// use reviewCommandIsInteractive before passing it in, since the TUI both
// writes ANSI to stdout and reads keypresses from stdin. A terminal stdout
// with non-interactive stdin must not use the TUI; its dismissal loop would
// block forever.
type multiAgentSinkInputs struct {
	out               io.Writer
	isTTY             bool
	agentNames        []string
	cancelRun         context.CancelFunc
	runContext        context.Context
	synthesisProvider SynthesisProvider
	perRunPrompt      string
	profileName       string
	task              string
	masterName        string
	trailFindingsJSON bool
	// judgeTimeout bounds the judge's consolidation call, following the same
	// three-state convention as the reviewer timeout (positive: use it; zero:
	// default; negative: disabled). Set from the resolved --timeout so one knob
	// governs both reviewers and the judge.
	judgeTimeout      time.Duration
	onSynthesisResult func(result string)
	onSynthesisError  func(err error)
}

type singleAgentSinkInputs struct {
	out               io.Writer
	isTTY             bool
	canPrompt         bool
	agentName         string
	cancelRun         context.CancelFunc
	trailFindingsJSON bool
}

// composeMultiAgentSinks builds the sink slice for a multi-agent run. The
// master adjudication phase (SynthesisSink) runs unconditionally when a
// provider is configured — it needs no stdin, so it is available in TTY,
// redirected, and CI output alike.
//
//   - Non-TTY: [DumpSink, SynthesisSink?] — narrative dump plus the final report.
//   - TTY: [TUISink, buffered DumpSink, buffered SynthesisSink, buffer flusher].
//     The TUI stays up during the judge phase and post-run stdout is flushed
//     after the alt-screen exits.
//   - TTY without a provider: [TUISink, TUI finalizer, DumpSink].
func composeMultiAgentSinks(in multiAgentSinkInputs) []reviewtypes.Sink {
	sinks := []reviewtypes.Sink{}
	if in.isTTY {
		tui := NewTUISink(in.agentNames, in.cancelRun, in.out, os.Stdin, in.trailFindingsJSON)
		sinks = append(sinks, tui)
		if in.synthesisProvider != nil {
			postRunOut := &bytes.Buffer{}
			sinks = append(sinks, DumpSink{W: postRunOut, TrailFindingsJSON: in.trailFindingsJSON})
			sinks = append(sinks, SynthesisSink{
				Provider: in.synthesisProvider,
				Writer:   postRunOut,
				Render: func(markdown string) (string, error) {
					return mdrender.RenderForWriterWithBackground(in.out, markdown, tui.DarkBackground)
				},
				PerRunPrompt:      in.perRunPrompt,
				ProfileName:       in.profileName,
				Task:              in.task,
				MasterName:        in.masterName,
				TrailFindingsJSON: in.trailFindingsJSON,
				RunContext:        in.runContext,
				ProviderTimeout:   in.judgeTimeout,
				OnResult:          in.onSynthesisResult,
				OnError:           in.onSynthesisError,
				OnStart: func() {
					tui.FinalPhaseStarted(finalJudgeDisplayName(in.masterName))
				},
				OnComplete: func(err error) {
					tui.FinalPhaseFinished(err)
				},
			})
			sinks = append(sinks, tuiPostRunCompleteSink{tui: tui, buf: postRunOut, out: in.out})
			return sinks
		}
		sinks = append(sinks, tuiPostRunCompleteSink{tui: tui})
		sinks = append(sinks, DumpSink{W: in.out, TrailFindingsJSON: in.trailFindingsJSON})
		return sinks
	}

	sinks = append(sinks, DumpSink{W: in.out, TrailFindingsJSON: in.trailFindingsJSON})
	if in.synthesisProvider != nil {
		sinks = append(sinks, SynthesisSink{
			Provider:          in.synthesisProvider,
			Writer:            in.out,
			PerRunPrompt:      in.perRunPrompt,
			ProfileName:       in.profileName,
			Task:              in.task,
			MasterName:        in.masterName,
			TrailFindingsJSON: in.trailFindingsJSON,
			RunContext:        in.runContext,
			ProviderTimeout:   in.judgeTimeout,
			OnResult:          in.onSynthesisResult,
			OnError:           in.onSynthesisError,
		})
	}
	return sinks
}

func finalJudgeDisplayName(masterName string) string {
	masterName = strings.TrimSpace(masterName)
	if masterName == "" {
		return "final judge"
	}
	return "judge: " + masterName
}

// shouldAbortMultiReview reports whether the profile-native fan-out produced no
// successful reviewer at all. Individual reviewer infrastructure failures (for
// example quota/auth/tool failures) should not fail the entire review when at
// least one sibling produced a usable review; the failed reviewer remains
// visible in terminal output only. With zero successful reviewers, there is no
// review result to manifest or post, so the command fails loudly.
func shouldAbortMultiReview(summary reviewtypes.RunSummary, waitErr error) bool {
	if len(summary.AgentRuns) == 0 {
		return waitErr != nil
	}
	for _, run := range summary.AgentRuns {
		if run.Status == reviewtypes.AgentStatusSucceeded {
			return false
		}
	}
	if waitErr != nil {
		return true
	}
	for _, run := range summary.AgentRuns {
		if run.Status == reviewtypes.AgentStatusFailed {
			return true
		}
	}
	return false
}

func multiReviewFailureError(waitErr error) error {
	if waitErr != nil {
		return fmt.Errorf("review run: %w", waitErr)
	}
	return errors.New("review run: all reviewers failed")
}

// reviewTrailScope returns what a trail-mode review's findings may anchor to,
// computed before any reviewer runs so a file a reviewer writes or rewrites
// during the run cannot be quoted. It says so when findings cannot keep line
// anchors, and returns the zero TrailScope when the review is not posted to a
// trail.
func reviewTrailScope(ctx context.Context, out io.Writer, outputMode, worktreeRoot, scopeBaseRef string) TrailScope {
	if outputMode != ReviewOutputTrail {
		return TrailScope{}
	}
	scope, err := trailScope(ctx, worktreeRoot, scopeBaseRef)
	if err != nil {
		logging.Debug(ctx, "review trail scope failed", slog.String("error", err.Error()))
		fmt.Fprintln(out, "Could not list the files under review, so trail findings will post against the whole change.")
		return TrailScope{}
	}
	if scopeBaseRef == "" {
		fmt.Fprintln(out, "No review base found, so trail findings on committed changes will post against their file. Pass --base <ref> to set one.")
	}
	return scope
}

// maybePostReviewToTrail delivers the final review output to the branch's trail
// when the profile selects the "trail" destination. It never fails the run:
// the review already happened, so a posting error (or a missing hook) is
// surfaced as a notice and the local output stands.
func maybePostReviewToTrail(
	ctx context.Context,
	out io.Writer,
	deps Deps,
	outputMode, profileName string,
	scope TrailScope,
	summary reviewtypes.RunSummary,
	aggregateOutput string,
) {
	if outputMode != ReviewOutputTrail || summary.Cancelled {
		return
	}
	report, post := trailReportFor(summary, aggregateOutput)
	if !post {
		fmt.Fprintln(out, "Nothing to report, so nothing was posted to the trail.")
		return
	}
	if len(report.Comments) == 0 && strings.TrimSpace(report.Prose) == "" {
		fmt.Fprintln(out, "The review produced no readable report, so nothing was posted to the trail.")
		return
	}
	if deps.PostReviewToTrail == nil {
		fmt.Fprintln(out, "Trail output is not available here; the review was kept local.")
		return
	}
	report.Scope = scope
	// On success the hook prints its own confirmation and trail link.
	if err := deps.PostReviewToTrail(ctx, out, profileName, report); err != nil {
		if !userMessageAlreadyPrinted(err) {
			fmt.Fprintf(out, "Could not post the review to the trail: %v\n", err)
		}
	}
}

type alreadyPrintedError interface {
	AlreadyPrinted() bool
}

func userMessageAlreadyPrinted(err error) bool {
	var printed alreadyPrintedError
	return errors.As(err, &printed) && printed.AlreadyPrinted()
}

// combinedReviewNarratives joins the given reviewers' narratives into one
// document, the trail-posting body for reviewers whose JSON contract cannot
// be posted. A reviewer that ended its report with a contract line
// contributes only that report, so exploration narration is not posted as
// findings; any other reviewer contributes its whole narrative.
func combinedReviewNarratives(runs []reviewtypes.AgentRun) string {
	var b strings.Builder
	for _, run := range runs {
		text := reportText(run.Buffer)
		if text == "" {
			text = joinAssistantText(run.Buffer)
		}
		narrative, _, _ := splitTrailJSON(text)
		if narrative == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "## %s\n\n%s", run.Name, narrative)
	}
	return strings.TrimSpace(b.String())
}

func writePostReviewManifest(
	ctx context.Context,
	out io.Writer,
	worktreeRoot string,
	headSHA string,
	summary reviewtypes.RunSummary,
	aggregateOutput string,
	trailFindingsJSON bool,
) {
	if summary.Cancelled || len(summary.AgentRuns) == 0 {
		return
	}

	// Detach from the run context: a Ctrl+C during a slow finalize cancels ctx
	// after the workers finished, and must not discard their findings.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	manifest, states, err := localReviewManifestFromCurrentState(ctx, worktreeRoot, headSHA, summary, aggregateOutput)
	if err != nil {
		logging.Debug(ctx, "review manifest not written", slog.String("error", err.Error()))
		warnManifestNotWritten(out, "could not load session state: "+err.Error())
		return
	}
	manifest.WorktreePath = reviewManifestWorktreePath(worktreeRoot)
	manifest.TrailFindingsJSON = trailFindingsJSON
	if len(manifest.Sources) == 0 {
		reason, sentinel := explainEmptyManifest(worktreeRoot, headSHA, summary, states)
		if sentinel {
			// Matcher and explainer have drifted — the matcher rejected
			// every tagged session for a reason none of the explainer's
			// filters cover. Surface at Warn so this gets noticed without
			// requiring debug logging.
			logging.Warn(ctx, "review manifest matcher/explainer drift detected",
				slog.String("reason", reason),
				slog.Int("tagged_state_count", len(states)),
				slog.Int("agent_run_count", len(summary.AgentRuns)))
		} else {
			logging.Debug(ctx, "review manifest not written: no matching review sessions",
				slog.String("reason", reason))
		}
		warnManifestNotWritten(out, reason)
		return
	}
	if err := writeLocalReviewManifest(ctx, manifest); err != nil {
		logging.Debug(ctx, "review manifest write failed", slog.String("error", err.Error()))
		warnManifestNotWritten(out, "write to disk failed: "+err.Error())
		return
	}
	writeReviewCompletionFooter(out, manifest)
}

func reviewManifestWorktreePath(actualWorktree string) string {
	if ownerWorktree := strings.TrimSpace(os.Getenv(envReviewFindingsWorktree)); ownerWorktree != "" {
		return ownerWorktree
	}
	return actualWorktree
}

// warnManifestNotWritten prints a user-visible note explaining that the
// review skills ran but findings were not persisted, so `entire review
// --findings` will not see this run. The reason string is appended verbatim
// and should describe the underlying cause in terms the user can act on (or at
// least diagnose with debug logs).
func warnManifestNotWritten(out io.Writer, reason string) {
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Note: review skills ran but findings were not persisted.")
	fmt.Fprintf(out, "  Reason: %s\n", reason)
	fmt.Fprintln(out, "  `entire review --findings` will not see this run.")
	fmt.Fprintln(out, "  Re-run with `ENTIRE_LOG_LEVEL=debug` for diagnostic detail.")
}

func reviewSummaryTokenEnricher(worktreeRoot, headSHA string) func(context.Context, reviewtypes.RunSummary) reviewtypes.RunSummary {
	return func(ctx context.Context, summary reviewtypes.RunSummary) reviewtypes.RunSummary {
		enriched, err := hydrateReviewSummaryTokensFromCurrentState(ctx, worktreeRoot, headSHA, summary, agent.GetByAgentType)
		if err != nil {
			logging.Debug(ctx, "review token hydration skipped", slog.String("error", err.Error()))
			return summary
		}
		return enriched
	}
}

func reviewAgentRunTokenEnricherForRuns(worktreeRoot, headSHA string, planned []reviewtypes.AgentRun) func(context.Context, reviewtypes.AgentRun) reviewtypes.AgentRun {
	var mu sync.Mutex
	usedSessions := map[string]bool{}
	claimedPlan := make([]bool, len(planned))
	planned = slices.Clone(planned)
	runStartedAt := time.Now()
	return func(ctx context.Context, run reviewtypes.AgentRun) reviewtypes.AgentRun {
		mu.Lock()
		defer mu.Unlock()

		store, err := session.NewStateStore(ctx)
		if err != nil {
			logging.Debug(ctx, "review agent token hydration skipped", slog.String("error", fmt.Errorf("create session state store: %w", err).Error()))
			return run
		}
		states, err := store.List(ctx)
		if err != nil {
			logging.Debug(ctx, "review agent token hydration skipped", slog.String("error", fmt.Errorf("list session states: %w", err).Error()))
			return run
		}

		if enriched, ok, sessionID := hydrateReviewAgentRunTokensFromStatesWithPlan(ctx, worktreeRoot, headSHA, run, states, agent.GetByAgentType, planned, runStartedAt, claimedPlan); ok {
			if sessionID != "" {
				usedSessions[sessionID] = true
			}
			return enriched
		}
		return hydrateReviewAgentRunTokensFromStatesWithUsed(ctx, worktreeRoot, headSHA, run, states, agent.GetByAgentType, usedSessions)
	}
}

func composeSingleAgentSinks(in singleAgentSinkInputs) []reviewtypes.Sink {
	if !in.isTTY || !in.canPrompt {
		fmt.Fprintf(in.out, "Running review with %s...\n", in.agentName)
		return []reviewtypes.Sink{DumpSink{W: in.out, TrailFindingsJSON: in.trailFindingsJSON}}
	}
	tui := NewTUISink([]string{in.agentName}, in.cancelRun, in.out, os.Stdin, in.trailFindingsJSON)
	postRunOut := &bytes.Buffer{}
	return []reviewtypes.Sink{
		tui,
		DumpSink{W: postRunOut, TrailFindingsJSON: in.trailFindingsJSON},
		tuiPostRunCompleteSink{tui: tui, buf: postRunOut, out: in.out},
	}
}

func runConfigWithReviewConfig(base reviewtypes.RunConfig, cfg settings.ReviewConfig) reviewtypes.RunConfig {
	applyReviewConfig(&base, cfg)
	return base
}

func applyReviewConfig(runCfg *reviewtypes.RunConfig, cfg settings.ReviewConfig) {
	runCfg.Model = strings.TrimSpace(cfg.Model)
	runCfg.Skills = cfg.Skills
	runCfg.AlwaysPrompt = cfg.Prompt
	runCfg.AgentConfig = toAgentConfig(cfg.Config)
}

// findTUISink returns the first *TUISink in the slice (if any). Used by the
// caller to wire Start/Wait around the run without re-running composition.
func findTUISink(sinks []reviewtypes.Sink) (*TUISink, bool) {
	for _, s := range sinks {
		if t, ok := s.(*TUISink); ok {
			return t, true
		}
	}
	return nil, false
}

// perAgentConfiguredReviewer is an AgentReviewer adapter that overrides the
// RunConfig passed to the underlying reviewer's Start method. This lets
// RunMulti pass a single shared RunConfig at the API boundary while each
// agent in a multi-agent run still sees its own skills and always-prompt.
type perAgentConfiguredReviewer struct {
	name  string
	inner reviewtypes.AgentReviewer
	cfg   reviewtypes.RunConfig
}

func (r *perAgentConfiguredReviewer) Name() string {
	if strings.TrimSpace(r.name) != "" {
		return strings.TrimSpace(r.name)
	}
	return r.inner.Name()
}
func (r *perAgentConfiguredReviewer) ActualAgentName() string { return r.inner.Name() }
func (r *perAgentConfiguredReviewer) ModelName() string       { return strings.TrimSpace(r.cfg.Model) }
func (r *perAgentConfiguredReviewer) Start(ctx context.Context, _ reviewtypes.RunConfig) (reviewtypes.Process, error) {
	return r.inner.Start(ctx, r.cfg) //nolint:wrapcheck // transparent adapter; callers see inner's error type directly
}

// Compile-time interface check.
var _ reviewtypes.AgentReviewer = (*perAgentConfiguredReviewer)(nil)

// currentHeadSHA returns the current HEAD commit hash as a 40-char hex string.
func currentHeadSHA(ctx context.Context, repoRoot string) (string, error) {
	return gitexec.HeadSHA(ctx, repoRoot) //nolint:wrapcheck // gitexec already wraps
}
