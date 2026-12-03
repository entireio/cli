package cli

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/auth"
)

func newProjectAgentRunShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <run-id>",
		Short: "Show an agent run: its status, change, and result",
		Long: `Show an agent run: the agent and change it reviewed, its status or why it failed,
and its result. --json prints the whole run, including its findings and events.

--web opens the run on the project's agent runs page in the Entire web app.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if webRequested(cmd) {
				return openProjectAgentRunInWeb(cmd, args)
			}
			return projectAgentRunAction(cmd, args, readProjectAgentRun, printProjectAgentRun)
		},
	}
	addJSONFlag(cmd)
	addWebFlag(cmd)
	return cmd
}

// openProjectAgentRunInWeb serves `run show --web`: it reads the run as
// usual, so an unknown run errors before anything opens, then opens the run
// on its project's agent-runs page.
func openProjectAgentRunInWeb(cmd *cobra.Command, args []string) error {
	t, id, err := projectAgentRunTarget(cmd, args)
	if err != nil {
		return err
	}
	if err := readProjectAgentRun(cmd.Context(), t, id, nil); err != nil {
		return err
	}
	base, err := auth.WebBaseURL()
	if err != nil {
		return fmt.Errorf("resolve the Entire web app URL: %w", err)
	}
	return openInWeb(cmd, projectAgentRunWebURL(base, t.host, t.project, id))
}

// projectAgentRunWebURL is a run's page in the web app: the project's agent
// runs page, <web-origin>/<host>/<project>/-/agents/runs, selecting the run.
// It is the link the web app's own AgentOutputLink builds for a run; the page
// keeps runId only when it is an uppercase ULID (see projectAgentRunArg).
func projectAgentRunWebURL(base, host, project, runID string) string {
	return strings.TrimRight(base, "/") + "/" + url.PathEscape(host) + "/" + url.PathEscape(project) +
		"/-/agents/runs?" + url.Values{"runId": {runID}}.Encode()
}
