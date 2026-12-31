package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/trail"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

// trailCloseResultJSON is `trail close --json`. Change, Project, and Trail
// name a project trail change (Number is then its repository-local number);
// all three are omitted for legacy trails. Status is what the server reported,
// empty when it reported none.
type trailCloseResultJSON struct {
	Number  int    `json:"number"`
	Change  string `json:"change,omitempty"`
	Project string `json:"project,omitempty"`
	Trail   int    `json:"trail,omitempty"`
	Branch  string `json:"branch"`
	Status  string `json:"status"`
	URL     string `json:"url,omitempty"`
}

func newTrailCloseCmd(mode *trailMode) *cobra.Command {
	var branch string
	var undo bool
	cmd := &cobra.Command{
		Use:   "close [<trail>]",
		Short: mode.help("Close a trail without merging it", "Close one of a trail's changes without merging it"),
		Long: mode.help(`Close a trail without merging it, or with --undo reopen it.

If <trail> (a number, id, or branch) is omitted, closes the trail for the
current branch (or --branch).`, `Close one change of a project trail without merging it, or with --undo reopen it.

<trail> is a project trail number, ID, or <repo>/<number>. Without one, closes
the current branch's change. A project trail with one change closes it, in any
repository; with several, they are listed so you can pass one as
<repo>/<number> or select it with --branch and --repo. Closing one change never
closes the trail's other changes or the trail itself.`) + `

Only open work can be closed. A linked pull request is closed too. The branch
and its commits, reviews, findings, and sessions are kept.

Pass --undo to reopen closed work; a linked pull request is reopened too.
Merged work cannot be reopened.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			want, allowed := string(trail.StatusClosed), requireOpenTrailWork
			if undo {
				want, allowed = string(trail.StatusOpen), requireClosedTrailWork
			}
			selected, updated, err := patchWorkingTrailChangeWhen(cmd, mode, selectorFromArgs(args), branch, api.TrailUpdateRequest{Status: &want}, allowed)
			if err != nil {
				return err
			}
			status := strings.ToLower(strings.TrimSpace(updated.Status))
			if status != "" && status != want {
				return fmt.Errorf("the server accepted the request but %s is still %s", selected.description(), tuiutil.SanitizeTerminalLabel(status))
			}
			if jsonRequested(cmd) {
				return printJSON(cmd.OutOrStdout(), newTrailCloseResultJSON(selected, updated, status))
			}
			w := cmd.OutOrStdout()
			if status == "" {
				// Nothing in the response confirms the state; do not claim it.
				action := "closing"
				if undo {
					action = "reopening"
				}
				fmt.Fprintf(w, "Requested %s %s, but the server did not report its status", action, selected.description())
				if page := strings.TrimSpace(updated.URL); page != "" {
					fmt.Fprintf(w, "; check it at %s", tuiutil.SanitizeTerminalText(page))
				}
				fmt.Fprintln(w)
				return nil
			}
			if undo {
				fmt.Fprintf(w, "Reopened %s\n", selected.description())
				return nil
			}
			fmt.Fprintf(w, "Closed %s; its branch was kept\n", selected.description())
			return nil
		},
	}
	cmd.Flags().BoolVar(&undo, "undo", false, "Reopen closed work instead")
	cmd.Flags().StringVar(&branch, "branch", "", mode.help("Branch of the trail (defaults to current); cannot be combined with a trail selector", "Select a repository branch within the trail"))
	cmd.Flags().Bool("json", false, "Output as JSON")
	return cmd
}

// requireClosedTrailWork lets only closed work be reopened. An unreported
// status is left to the server, which refuses what it cannot reopen.
func requireClosedTrailWork(selected *trailWorkingContext, status string) error {
	switch status {
	case "", string(trail.StatusClosed):
		return nil
	case string(trail.StatusMerged):
		return fmt.Errorf("%s is merged; merged trail work cannot be reopened", selected.description())
	default:
		return fmt.Errorf("%s is %s; only closed trail work can be reopened", selected.description(), tuiutil.SanitizeTerminalLabel(status))
	}
}

func newTrailCloseResultJSON(selected *trailWorkingContext, updated *api.TrailResource, status string) trailCloseResultJSON {
	number := updated.Number
	if number <= 0 {
		number = selected.Work.Number
	}
	branch := updated.Branch
	if branch == "" {
		branch = selected.Work.Branch
	}
	out := trailCloseResultJSON{Number: number, Branch: branch, Status: status, URL: strings.TrimSpace(updated.URL)}
	if selected.Target != nil {
		ref := projectTrailMergeRef(selected.Repo, selected.Work.Number, selected.Parent.Number, selected.Target.Host+"/"+selected.Target.Project)
		out.Change, out.Project, out.Trail = ref.Change, ref.Project, ref.Trail
	}
	return out
}
