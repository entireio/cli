package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/grok"
)

const (
	grokUntrustedWarning = "Grok Build ignores Entire's hooks here until you trust this folder"
	grokUntrustedRemedy  = "Run /hooks-trust in Grok, or start it once with --trust. That also trusts the folder's MCP servers and skills."
)

// grokHooksUntrusted reports whether this checkout's Grok hooks are installed
// but skipped, which Grok itself does not say. False where Grok is not in use,
// or where Entire's user-level hooks record the sessions instead.
func grokHooksUntrusted(ctx context.Context) bool {
	g := &grok.GrokAgent{}
	installed, err := g.AreHooksInstalled(ctx)
	if err != nil || !installed || grok.ProjectTrusted(ctx) {
		return false
	}
	home, err := g.SessionHome()
	if err != nil {
		return false
	}
	if _, err := os.Stat(home); err != nil {
		return false
	}
	state := g.InspectUserHooks(ctx).State
	return state != agent.UserHooksCurrent && state != agent.UserHooksOutdated
}

// agentHookWarnings are the warnings status shows about installed hooks an
// agent will not run as they are.
func agentHookWarnings(ctx context.Context) []string {
	var warnings []string
	if warning := codexStatusWarning(inspectCodexHookIssue(ctx)); warning != "" {
		warnings = append(warnings, warning)
	}
	if grokHooksUntrusted(ctx) {
		warnings = append(warnings, grokUntrustedWarning+" · run 'entire doctor'")
	}
	return warnings
}

// warnGrokHooksAfterSetup says so right after installing hooks Grok will skip.
func warnGrokHooksAfterSetup(ctx context.Context, w io.Writer, ag agent.Agent) {
	if ag.Name() == agent.AgentNameGrok && grokHooksUntrusted(ctx) {
		fmt.Fprintf(w, "  %s.\n  %s\n", grokUntrustedWarning, grokUntrustedRemedy)
	}
}

// checkGrokHookTrust is doctor's check of the same.
func checkGrokHookTrust(cmd *cobra.Command) {
	if grokHooksUntrusted(cmd.Context()) {
		fmt.Fprintf(cmd.OutOrStdout(), "Grok Build hooks: NOT TRUSTED\n  %s.\n  %s\n", grokUntrustedWarning, grokUntrustedRemedy)
	}
}
