package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/spf13/cobra"
)

// newAgentGroupCmd builds `entire agent`. Replaces `entire configure`.
func newAgentGroupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdAgent,
		Short: "Manage agent integrations (add, remove, list)",
		Long: `Manage agent integrations in this repository.

Commands:
  list     Show installed and available agents
  add      Install hooks for an agent
  remove   Uninstall hooks for an agent

Examples:
  entire agent
  entire agent list
  entire agent add claude-code
  entire agent remove claude-code`,
		// The bare group runs the setup/manage flow, so without NoArgs a
		// mistyped verb (`entire agent remvoe x`) would run it instead of failing.
		Args: cobra.NoArgs,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := paths.WorktreeRoot(cmd.Context()); err != nil {
				return errors.New("not a git repository")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAgentMenu(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}

	cmd.AddCommand(newAgentListCmd())
	cmd.AddCommand(newAgentAddCmd())
	cmd.AddCommand(newAgentRemoveCmd())
	return cmd
}

func runAgentMenu(ctx context.Context, w, errOut io.Writer) error {
	opts := EnableOptions{Telemetry: true, errOut: errOut}
	if settings.IsSetUpAny(ctx) {
		return runManageAgents(ctx, w, opts, nil)
	}
	return runSetupFlow(ctx, w, opts)
}

func newAgentListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   cmdList,
		Short: "List installed and available agents",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAgentList(cmd.Context(), cmd.OutOrStdout())
		},
	}
}

func runAgentList(ctx context.Context, w io.Writer) error {
	// Gated: listing names no agent, so it may only run entire-agent-* binaries
	// in a repo that opted into external_agents.
	external.DiscoverAndRegister(ctx)
	scopes := withGrokBot(ctx, resolveAgentHookScopes(ctx))

	fmt.Fprintln(w, "Agents:")
	for _, name := range agent.StringList() {
		marker, scope := agentListMarker(scopes, types.AgentName(name))
		fmt.Fprintf(w, "  %s%s%s\n", marker, name, scope)
	}
	global := len(scopes.userLevel) > 0 || len(scopes.plugin) > 0 || len(scopes.pluginIdle) > 0
	switch {
	case len(scopes.project) == 0 && !global:
		fmt.Fprintln(w, "\nNo agents installed. Use 'entire agent add <name>' to install hooks.")
	case global:
		fmt.Fprintln(w, "\nGlobal hooks come from 'entire enable --global' and apply in every repository; those agents need no 'entire agent add'.")
	}
	return nil
}

// Hook scope labels for `entire agent list`.
const (
	hookScopeProject           = "project"
	hookScopeGlobal            = "global"
	hookScopeProjectOverGlobal = "project, shadowing global"
	hookScopeGlobalPlugin      = "global, through the Entire plugin"
	hookScopeGlobalPluginIdle  = "global, set to record through the Entire plugin"
)

// agentListMarker is an agent's marker and parenthesized scope in `entire
// agent list`: ✓ where its hooks record, ! where global enable set it to
// record through its Entire plugin and the plugin does not (pluginIdle).
func agentListMarker(scopes agentHookScopes, name types.AgentName) (string, string) {
	if scope := agentHookScopeLabel(scopes, name); scope != "" {
		return "✓ ", " (" + scope + ")"
	}
	for _, idle := range scopes.pluginIdle {
		if idle.name == name {
			return "! ", " (" + hookScopeGlobalPluginIdle + ", " + pluginCaptureProblem(idle.state) + "; run 'entire doctor')"
		}
	}
	return "  ", ""
}

// agentHookScopeLabel names where an agent's Entire hooks are installed, or ""
// when it has none.
func agentHookScopeLabel(scopes agentHookScopes, name types.AgentName) string {
	project, global := slices.Contains(scopes.project, name), slices.Contains(scopes.userLevel, name)
	plugin := slices.Contains(scopes.plugin, name)
	switch {
	case project && (global || plugin):
		return hookScopeProjectOverGlobal
	case project:
		return hookScopeProject
	case global:
		return hookScopeGlobal
	case plugin:
		return hookScopeGlobalPlugin
	default:
		return ""
	}
}

func newAgentAddCmd() *cobra.Command {
	var forceHooks bool
	var searchSkill bool
	var agentHelpSkill bool

	cmd := &cobra.Command{
		Use:   "add <agent-name>",
		Short: "Install hooks for an agent",
		Long: `Install hooks for the specified agent in this repository.

Examples:
  entire agent add claude-code
  entire agent add codex`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := external.DiscoverAndRegisterNamedAlways(cmd.Context(), types.AgentName(name)); err != nil {
				return fmt.Errorf("agent %s: %w", name, err)
			}
			ag, err := agent.Get(types.AgentName(name))
			if err != nil {
				printWrongAgentError(cmd.OutOrStdout(), name)
				return NewSilentError(errors.New("wrong agent name"))
			}
			opts := EnableOptions{
				ForceHooks:     forceHooks,
				SearchSkill:    searchSkill,
				AgentHelpSkill: agentHelpSkill,
				Telemetry:      true,
				NoCommitOffer:  true,
			}
			return setupAgentHooksNonInteractive(cmd.Context(), cmd.OutOrStdout(), ag, opts)
		},
	}

	cmd.Flags().BoolVar(&forceHooks, "force", false, "Reinstall hooks even if already present")
	cmd.Flags().BoolVar(&searchSkill, flagSearchSkill, false, "Install the optional Entire search skill")
	cmd.Flags().BoolVar(&agentHelpSkill, flagAgentHelpSkill, false, "Install the stable Entire agent-help skill (points agents at `entire agent-help`)")
	return cmd
}

func newAgentRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <agent-name>",
		Short: "Uninstall hooks for an agent",
		Long: `Uninstall hooks for the specified agent in this repository.

Examples:
  entire agent remove claude-code`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRemoveAgent(cmd.Context(), cmd.OutOrStdout(), args[0])
		},
	}
}
