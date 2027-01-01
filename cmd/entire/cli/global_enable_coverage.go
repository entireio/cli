package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// uncoveredDiscoveryTimeout bounds external agent discovery for the coverage
// notice, as for the git hooks: status must not hang on a slow plugin.
const uncoveredDiscoveryTimeout = 5 * time.Second

// uncoveredDetectedAgents names, sorted, the agents detected in this
// repository that global enable does not record: they have no user-level
// hooks (agent.UserHookInstaller), and this repository has no project hooks
// for them either. Nil outside a repository.
//
// Detection is each agent's DetectPresence, which is about this repository,
// not the machine: Cursor and Factory AI Droid count when the repository has a
// .cursor or .factory directory; Copilot CLI and Antigravity count only when
// their project hooks are installed, which already covers them, so they never
// appear here. External agents appear only where external_agents is enabled,
// the same gate `entire agent list` uses.
func uncoveredDetectedAgents(ctx context.Context) []string {
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		return nil
	}
	discoveryCtx, cancel := context.WithTimeout(ctx, uncoveredDiscoveryTimeout)
	external.DiscoverAndRegister(discoveryCtx)
	cancel()

	installed := GetAgentsWithHooksInstalled(ctx)
	var uncovered []string
	for _, name := range agent.List() {
		if slices.Contains(installed, name) {
			continue
		}
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		if _, ok := agent.AsUserHookInstaller(ag); ok {
			continue
		}
		if present, err := ag.DetectPresence(ctx); err == nil && present {
			uncovered = append(uncovered, string(name))
		}
	}
	slices.Sort(uncovered)
	return uncovered
}

// userHookAgentDisplayNames lists the agents global enable covers, for the
// notice that names what it does not.
func userHookAgentDisplayNames(ctx context.Context) []string {
	var names []string
	for _, installer := range userHookInstallers() {
		names = append(names, globalEnableAgentLabel(ctx, installer))
	}
	return names
}

// uncoveredAgentsAdvice is the one line that names detected agents global
// enable does not record and how to record them in this repository.
func uncoveredAgentsAdvice(uncovered []string) string {
	commands := make([]string, 0, len(uncovered))
	for _, name := range uncovered {
		commands = append(commands, "'entire enable --agent "+name+"'")
	}
	return fmt.Sprintf("Not recorded by global enable here: %s. Run %s in this repository to record it.",
		strings.Join(uncovered, ", "), strings.Join(commands, " or "))
}

// writeGlobalEnableCoverage tells `entire enable --global` which agents it
// covers and names any detected in this repository that it does not, under
// the same gate as `entire status`: only where the repository is on through
// global enable alone.
func writeGlobalEnableCoverage(ctx context.Context, w io.Writer) {
	fmt.Fprintf(w, "Global enable records %s. Other agents need 'entire enable --agent <name>' in each repository.\n",
		strings.Join(userHookAgentDisplayNames(ctx), ", "))
	s, err := LoadEntireSettings(ctx)
	if err != nil {
		return
	}
	if uncovered := statusUncoveredAgents(ctx, s); len(uncovered) > 0 {
		fmt.Fprintln(w, uncoveredAgentsAdvice(uncovered))
	}
}
