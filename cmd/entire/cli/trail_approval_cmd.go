package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/spf13/cobra"
)

// trailApprovalsPath builds the approvals collection path for a trail number.
func trailApprovalsPath(basePath string, number int) string {
	return trailNumberPathForBase(basePath, number) + "/approvals"
}

// buildApprovalRequest constructs an approval request with a trimmed comment.
func buildApprovalRequest(event, message string) api.TrailApprovalRequest {
	return api.TrailApprovalRequest{Event: event, Body: strings.TrimSpace(message)}
}

// resolveNumberedTrail resolves a trail by optional selector, falling back to
// the current branch (or --branch), and requires it to have a number (the
// number-keyed subresource endpoints — approvals, discussions — reject a trail
// without one).
func resolveNumberedTrailAtPath(ctx context.Context, client *api.Client, basePath, forge, owner, repoName, selector, branch string) (*api.TrailResource, error) {
	found, err := resolveTrailBySelectorAtPath(ctx, client, basePath, forge, owner, repoName, selector, branch)
	if err != nil {
		return nil, err
	}
	if found.Number <= 0 {
		return nil, errors.New("trail has no number yet")
	}
	return found, nil
}

// selectorFromArgs returns the first positional arg, mirroring `trail show`.
func selectorFromArgs(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	return ""
}

func newTrailApproveCmd(mode *trailMode) *cobra.Command {
	var message, branch string
	cmd := &cobra.Command{
		Use:   "approve [<trail>]",
		Short: "Approve a trail",
		Long: "Approve a trail.\n\n" + mode.help(`If <trail> is omitted, approves the trail for the current branch (or --branch).
The trail must be open and have a linked branch.`, `<trail> is a project trail number, ID, or <repo>/<number>. Without one, follow the current branch's
parent. --repo and --branch select a working context. Only that branch is approved,
not every repository on the trail. The branch work must be open.`),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return submitWorkingTrailApproval(cmd, mode, selectorFromArgs(args), branch, "approve", message, "Approved")
		},
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "Optional approval comment")
	cmd.Flags().StringVar(&branch, "branch", "", mode.help("Branch of the trail (defaults to current); cannot be combined with a trail selector", "Select a repository branch within the trail"))
	return cmd
}

func newTrailUnapproveCmd(mode *trailMode) *cobra.Command {
	var message, branch string
	cmd := &cobra.Command{
		Use:   "unapprove [<trail>]",
		Short: "Withdraw your approval of a trail",
		Long: "Withdraw your approval of a trail.\n\n" + mode.help(`If <trail> is omitted, uses the trail for the current branch (or --branch).
Your latest decision on the trail must be an approval.`, `<trail> is a project trail number, ID, or <repo>/<number>. Without one, follow the current branch's
parent. --repo and --branch select a working context. Only your approval of that branch is withdrawn,
not of every repository on the trail. Your latest decision on that branch must be an approval.`) +
			"\n\nOnly Entire-native repositories support withdrawing an approval.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return submitWorkingTrailApproval(cmd, mode, selectorFromArgs(args), branch, "withdraw", message, "Withdrew approval of")
		},
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "Optional comment")
	cmd.Flags().StringVar(&branch, "branch", "", mode.help("Branch of the trail (defaults to current); cannot be combined with a trail selector", "Select a repository branch within the trail"))
	return cmd
}

// newTrailRequestChangesCmd keeps the removed command's name so scripts and
// agents learn it was removed rather than seeing "unknown command".
func newTrailRequestChangesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "request-changes [<trail>]",
		Short:  "Removed from the CLI",
		Args:   cobra.MaximumNArgs(1),
		Hidden: true,
		RunE: func(*cobra.Command, []string) error {
			return errTrailRequestChangesRemoved
		},
	}
	cmd.Flags().StringP("message", "m", "", "Unused")
	cmd.Flags().String("branch", "", "Unused")
	return cmd
}

var errTrailRequestChangesRemoved = errors.New(
	"trail request-changes was removed from the CLI")

func newTrailApprovalsCmd(mode *trailMode) *cobra.Command {
	var branch string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "approvals [<trail>]",
		Short: "List approval decisions on a trail",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return listWorkingTrailApprovals(cmd, mode, selectorFromArgs(args), branch, jsonOut)
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", mode.help("Branch of the trail (defaults to current); cannot be combined with a trail selector", "Select a repository branch within the trail"))
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

// renderTrailApprovals prints one line per approval decision, plus an indented
// body when the reviewer left one. Split out so the render path is covered without
// a live API — the decode bug it exercises could only be seen against a trail that
// actually had approvals.
func renderTrailApprovals(w io.Writer, approvals []api.TrailApproval) {
	for _, a := range approvals {
		sha := a.CommitSHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		fmt.Fprintf(w, "%s  %s  %s  %s\n", a.Event, a.Author, sha, a.CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
		if strings.TrimSpace(a.Body) != "" {
			fmt.Fprintf(w, "    %s\n", a.Body)
		}
	}
}
