package cli

import (
	"context"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
)

// agentHelpGuidedPluginsHeading heads the plugins with agent guidance near the
// top of `entire agent-help`, so an agent that reads only the start of the
// output still sees them. It ties the guidance to the agent's task, not to
// using the plugin: a plugin's guidance can be about the agent's own work.
const agentHelpGuidedPluginsHeading = "Plugins with agent guidance — run the ones that may bear on your task:"

// agentHelpPluginNameRE is the shape a name must have to be put in a command
// for agents to run: validatePluginName accepts more (spaces, shell
// metacharacters), which must not reach a shell.
var agentHelpPluginNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// agentHelpGuidedPlugins is the installed plugins whose release declared
// agent_help: from the managed tree only (bin entries and install manifests),
// never running a plugin or touching the network. Each is resolved the way
// `entire agent-help <name>` resolves it (resolvePlugin, with the managed bin
// dir first on PATH, as maybeDelegateAgentHelpToPlugin does), so a name is
// listed only when that delegation would reach the managed entry: not when a
// built-in shadows it, and not when another entire-<name> wins the lookup
// (on Windows, one in the working directory makes LookPath refuse with
// ErrDot). The manifest describes the release binary, so it counts only while
// the bin entry is that binary: a local install over a release may not answer
// agent-help.
func agentHelpGuidedPlugins(rootCmd *cobra.Command) []string {
	// Sorted by name, but not one entry per name: on Windows entire-foo.exe
	// and entire-foo.cmd are both foo.
	installed, err := ListInstalledPlugins()
	if err != nil || len(installed) == 0 {
		return nil
	}
	ctx := rootCmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	restorePATH := PrependPluginBinDirToPATH(ctx)
	defer restorePATH()
	var names []string
	for _, p := range installed {
		if !agentHelpPluginNameRE.MatchString(p.Name) || (len(names) > 0 && names[len(names)-1] == p.Name) {
			continue
		}
		// Only the manifest in the plugin's own pkg dir speaks for it, and
		// only when it names that plugin: one copied into another dir can't.
		m, err := LoadPluginManifest(p.Name)
		if err != nil || m == nil || m.Name != p.Name || m.AgentHelp == nil || !*m.AgentHelp {
			continue
		}
		binPath, _, ok := resolvePlugin(rootCmd, []string{p.Name})
		if !ok || !isManagedBinEntry(binPath) || !managedEntryIsPkgBinary(binPath, p.Name) {
			continue
		}
		names = append(names, p.Name)
	}
	return names
}

// renderAgentHelpGuidedPlugins is the block naming them, "" when there are
// none.
func renderAgentHelpGuidedPlugins(names []string) string {
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n" + agentHelpGuidedPluginsHeading + "\n")
	for _, n := range names {
		b.WriteString("  entire " + agentHelpCmdName + " " + n + "\n")
	}
	return b.String()
}
