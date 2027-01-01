package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/agent/grok"
)

const (
	grokUntrustedWarning = "Grok Build ignores Entire's hooks here until you trust this folder"
	grokUntrustedRemedy  = "Run /hooks-trust in Grok, or start it once with --trust. That also trusts the folder's MCP servers and skills."

	cursorSwitchedWarning = "Cursor's `agent` command now runs Grok Build, which skips Entire's Cursor hooks"
	cursorSwitchedRemedy  = "Run 'entire enable --agent grok' to record it, then trust this folder in Grok. Sessions in the Cursor app are unaffected."
)

// grokHooksUntrusted reports whether Grok skips Entire's hooks in this checkout,
// which Grok itself does not say. False where Grok is not in use, or where
// Entire's user-level hooks record the sessions instead, which in an untrusted
// folder only Grok 1 lets them do.
func grokHooksUntrusted(ctx context.Context) bool {
	if grok.ProjectTrusted(ctx) {
		return false
	}
	g := &grok.GrokAgent{}
	if grokUserHooksInstalled(ctx) {
		return grok.AgentHostInUse()
	}
	if installed, err := g.AreHooksInstalled(ctx); err != nil || !installed {
		return false
	}
	home, err := g.SessionHome()
	if err != nil {
		return false
	}
	_, err = os.Stat(home)
	return err == nil
}

func grokUserHooksInstalled(ctx context.Context) bool {
	state := (&grok.GrokAgent{}).InspectUserHooks(ctx).State
	return state == agent.UserHooksCurrent || state == agent.UserHooksOutdated
}

// cursorSwitchedToGrok reports whether this repository records Cursor but not
// Grok on a machine where Cursor's commands now run Grok, which skips Cursor's
// hooks without saying so. Grok hooks that cannot be read are not called missing.
func cursorSwitchedToGrok(ctx context.Context) bool {
	if !cursor.SwitchedToGrok() {
		return false
	}
	if installed, err := (&cursor.CursorAgent{}).AreHooksInstalled(ctx); err != nil || !installed {
		return false
	}
	g := &grok.GrokAgent{}
	if installed, err := g.AreHooksInstalled(ctx); err != nil || installed {
		return false
	}
	state := g.InspectUserHooks(ctx).State
	return state == agent.UserHooksAbsent || state == agent.UserHooksNotInUse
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
	if cursorSwitchedToGrok(ctx) {
		warnings = append(warnings, cursorSwitchedWarning+" · run 'entire doctor'")
	}
	return warnings
}

// warnGrokHooksAfterSetup says so right after installing hooks Grok will skip.
func warnGrokHooksAfterSetup(ctx context.Context, w io.Writer, ag agent.Agent) {
	if ag.Name() == agent.AgentNameGrok && grokHooksUntrusted(ctx) {
		fmt.Fprintf(w, "  %s.\n  %s\n", grokUntrustedWarning, grokUntrustedRemedy)
	}
}

// warnCursorSwitchAfterSetup says that Cursor's hooks alone will not record its
// CLI. Call it once every selected agent is set up: Grok may be one of them.
func warnCursorSwitchAfterSetup(ctx context.Context, w io.Writer, agents ...agent.Agent) {
	isCursor := func(ag agent.Agent) bool { return ag.Name() == agent.AgentNameCursor }
	if slices.ContainsFunc(agents, isCursor) && cursorSwitchedToGrok(ctx) {
		fmt.Fprintf(w, "  %s.\n  %s\n", cursorSwitchedWarning, cursorSwitchedRemedy)
	}
}

// checkCursorSwitch is doctor's check of the same. It leaves installing Grok's
// hooks to the user: the switch is the machine's, and someone who works in the
// Cursor app needs none in the repository.
func checkCursorSwitch(cmd *cobra.Command) {
	if enabled, err := IsEnabled(cmd.Context()); err == nil && enabled && cursorSwitchedToGrok(cmd.Context()) {
		fmt.Fprintf(cmd.OutOrStdout(), "Cursor hooks: SKIPPED BY GROK BUILD\n  %s.\n  %s\n", cursorSwitchedWarning, cursorSwitchedRemedy)
	}
}

// checkGrokHookTrust is doctor's check of Grok's folder trust.
func checkGrokHookTrust(cmd *cobra.Command) {
	if grokHooksUntrusted(cmd.Context()) {
		fmt.Fprintf(cmd.OutOrStdout(), "Grok Build hooks: NOT TRUSTED\n  %s.\n  %s\n", grokUntrustedWarning, grokUntrustedRemedy)
	}
}
