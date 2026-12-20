package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

const (
	flagAutoMerge   = "auto-merge"
	flagNoAutoMerge = "no-auto-merge"

	autoMergeSourceRepoDefault = "repo_default"
)

var fullCommitSHA = regexp.MustCompile(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)

func newTrailAutoMergeCmd(mode *trailMode) *cobra.Command {
	var branch, head string
	var off bool
	cmd := &cobra.Command{
		Use:   "auto-merge [<trail>]",
		Short: "Switch auto-merge on or off for a trail's change",
		Long: "Switch auto-merge on, or with --off switch it off. While it is on, Entire merges the change as you once its blocking gates pass, with no further step. " +
			"Only a person's own login can switch it on; anyone who can push can switch it off. " +
			"--head names the full commit id you reviewed: the switch-on is refused if the change has moved past it. " +
			"While auto-merge is already on, switching on again changes nothing unless --head names a new head.\n\n" +
			mode.help(`If <trail> is omitted, uses the trail for the current branch (or --branch).`, `<trail> is a project trail number, ID, or <repo>/<number>. Without one, follow the current branch's
parent. --repo and --branch select a working context. Only that branch is switched,
not every repository on the trail.`),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			head = strings.TrimSpace(head)
			if head != "" {
				if off {
					return errors.New("--head goes only with switching on; switching off needs no head")
				}
				if !fullCommitSHA.MatchString(head) {
					return errors.New("--head must be the full 40- or 64-character commit id (git rev-parse <commit>)")
				}
			}
			update := &api.TrailAutoMergeUpdate{Enabled: !off, ExpectedHeadSHA: strings.ToLower(head)}
			selected, updated, err := patchWorkingTrailChange(cmd, mode, selectorFromArgs(args), branch, api.TrailUpdateRequest{AutoMerge: update})
			if err != nil {
				return autoMergeRefusal(err, !off)
			}
			return reportAutoMergeSwitch(cmd.OutOrStdout(), selected.description(), !off, updated.AutoMerge.Project())
		},
	}
	cmd.Flags().BoolVar(&off, "off", false, "Switch auto-merge off instead")
	cmd.Flags().StringVar(&head, "head", "", "Full commit id of the head you reviewed; the switch-on is refused if the change moved past it")
	cmd.Flags().StringVar(&branch, "branch", "", mode.help("Branch of the trail (defaults to current); cannot be combined with a trail selector", "Select a repository branch within the trail"))
	return cmd
}

func reportAutoMergeSwitch(w io.Writer, what string, on bool, got *api.ChangeAutoMerge) error {
	switch {
	case got == nil:
		fmt.Fprintf(w, "Requested auto-merge %s for %s, but the server did not report it\n", onOff(on), what)
	case got.Enabled != on:
		return fmt.Errorf("the server accepted the request but auto-merge is still %s for %s", onOff(got.Enabled), what)
	case on:
		fmt.Fprintf(w, "Auto-merge is on for %s: Entire merges it%s once its blocking gates pass\n", what, autoMergeAs(got))
	default:
		fmt.Fprintf(w, "Auto-merge is off for %s\n", what)
	}
	return nil
}

// autoMergeAs names whom the merge is done for, when the server said.
func autoMergeAs(a *api.ChangeAutoMerge) string {
	if login := autoMergeEnabledBy(a); login != "" {
		return " as @" + login
	}
	return ""
}

func autoMergeEnabledBy(a *api.ChangeAutoMerge) string {
	if a == nil || a.EnabledBy == nil || a.EnabledBy.Login == nil {
		return ""
	}
	return tuiutil.SanitizeTerminalLabel(*a.EnabledBy.Login)
}

// autoMergeRefusal puts entire-api's auto_merge_* refusal in plain words.
// Other errors pass through unchanged.
func autoMergeRefusal(err error, on bool) error {
	var he *api.HTTPError
	if !errors.As(err, &he) {
		return err
	}
	reason := strings.TrimSpace(he.Detail)
	if reason == "" {
		reason = strings.TrimSpace(he.Message)
	}
	if he.Code == "merge_in_progress" && !on {
		return fmt.Errorf("auto-merge was not switched off: the change is being merged with auto-merge on, and the merge goes ahead. Run entire trail show once it finishes; if the change is still open, switch off again: %w", err)
	}
	if !strings.HasPrefix(he.Code, "auto_merge_") {
		return err
	}
	msg := fmt.Sprintf("Entire refused auto-merge (%s): %s", he.Code, tuiutil.SanitizeTerminalText(reason))
	switch he.Code {
	case "auto_merge_needs_session":
		msg += ". Entire does not accept this sign-in for switching auto-merge on; switch it on on entire.com, or run entire login and try again"
	case "auto_merge_needs_person":
		msg += ". Only a person's own login can switch auto-merge on, not a service account, automation or Entire agent"
	case "auto_merge_head_moved":
		msg += ". Nothing was switched on. Run entire trail show to see the new head, look at the new commits, then switch on again"
	case "auto_merge_branches_changed":
		msg += ". Nothing was switched on; try again"
	}
	return &autoMergeRefusalError{msg: msg, err: err}
}

// autoMergeRefusalError prints the refusal in plain words and keeps
// entire-api's error in the chain.
type autoMergeRefusalError struct {
	msg string
	err error
}

func (e *autoMergeRefusalError) Error() string { return e.msg }
func (e *autoMergeRefusalError) Unwrap() error { return e.err }

// autoMergeShowLine is the trail show line for a change's auto-merge, or ""
// when auto-merge is off and cannot be switched on there.
func autoMergeShowLine(a *api.ChangeAutoMerge) string {
	if a == nil || (!a.Enabled && !a.Available) {
		return ""
	}
	if !a.Enabled {
		return "off"
	}
	parts := []string{"on"}
	if login := autoMergeEnabledBy(a); login != "" {
		parts = append(parts, "switched on by @"+login)
	}
	if a.Source != nil && *a.Source == autoMergeSourceRepoDefault {
		parts = append(parts, "repository default")
	}
	return strings.Join(parts, ", ") + "; merges once its blocking gates pass"
}

// autoMergeCreatedNotice tells whoever created a change, on stderr, that it
// will merge by itself. offCmd is the command that switches it off.
func autoMergeCreatedNotice(w io.Writer, a *api.ChangeAutoMerge, offCmd string) {
	if a == nil || !a.Enabled {
		return
	}
	why := "as requested"
	if a.Source != nil && *a.Source == autoMergeSourceRepoDefault {
		why = "because the repository switches it on by default"
	}
	fmt.Fprintf(w, "Auto-merge is on for this change %s: Entire merges it%s once its blocking gates pass. To switch it off: %s\n", why, autoMergeAs(a), offCmd)
}

// autoMergeCommand is the copy-paste command that switches auto-merge on, or
// with off switches it off, for the change just linked: change number of repo
// when the trail read named it, else the linked branch. With --repo it names
// the project the link used, which may not be origin's.
func autoMergeCommand(cmd *cobra.Command, target *projectTrailTarget, repo string, number int, branch string, off bool) string {
	args := []string{entireBinaryName, cmdTrail, flagAutoMerge}
	switch {
	case repo != "" && number > 0:
		args = append(args, quoteHintArg(fmt.Sprintf("%s/%d", repo, number)))
	case branch != "":
		args = append(args, "--branch="+quoteHintArg(branch))
	}
	repoFlag := trailRepoFlag(cmd)
	if repoFlag != "" {
		args = append(args, "--repo="+quoteHintArg(repoFlag))
	}
	project := projectTrailProjectFlag(cmd)
	if project == "" && repoFlag != "" && target != nil && target.Host != "" && target.Project != "" {
		project = target.Host + "/" + target.Project
	}
	if project != "" {
		args = append(args, "--project="+quoteHintArg(project))
	}
	if off {
		args = append(args, "--off")
	}
	return strings.Join(args, " ")
}

// quoteHintArg quotes a copy-paste argument for the user's shell only when
// it holds more than plain name characters.
func quoteHintArg(value string) string {
	if value != "" && strings.Trim(value, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-") == "" {
		return value
	}
	return quoteForUserShell(value)
}

// addAutoMergeCreationFlags registers the auto-merge choice for a new change.
// autoMergeFlags is the one place that reads it.
func addAutoMergeCreationFlags(cmd *cobra.Command) {
	cmd.Flags().Bool(flagAutoMerge, false, "Switch auto-merge on for the new change, so Entire merges it as you once its blocking gates pass")
	cmd.Flags().Bool(flagNoAutoMerge, false, "Create the change with auto-merge off, even where the repository switches it on by default")
	cmd.MarkFlagsMutuallyExclusive(flagAutoMerge, flagNoAutoMerge)
}

// switchOnAutoMergeAfterLink switches auto-merge on for the change id that
// was just linked to trail. The change stays when entire-api refuses, so a
// refusal is returned as a warning rather than an error.
func switchOnAutoMergeAfterLink(ctx context.Context, client *api.Client, repoID string, trail api.ProjectTrail, id, onCmd string) (*api.ChangeAutoMerge, string) {
	change := changeByID(trail, id)
	number := change.Number
	if number <= 0 {
		return nil, "auto-merge was not switched on: the new change is not listed on the trail yet; once it is, run " + onCmd
	}
	path, err := trailRepoIDNumberPath(repoID, number)
	if err != nil {
		return nil, "auto-merge was not switched on: " + err.Error()
	}
	updated, err := sendTrailPatch(ctx, client, path, api.TrailUpdateRequest{AutoMerge: &api.TrailAutoMergeUpdate{Enabled: true}})
	if err != nil {
		return nil, "the change was created, but " + lowerFirst(autoMergeRefusal(err, true).Error())
	}
	return updated.AutoMerge.Project(), ""
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// changeByID finds a change on a trail read; zero when it is not listed.
func changeByID(trail api.ProjectTrail, id string) api.ChangeSummary {
	for _, c := range trail.Changes {
		if c.ID == id {
			return c
		}
	}
	return api.ChangeSummary{}
}

// autoMergeFlags reads the auto-merge choice for a new change.
func autoMergeFlags(cmd *cobra.Command) (on, off bool) {
	on, _ = cmd.Flags().GetBool(flagAutoMerge)    //nolint:errcheck // registered with addAutoMergeCreationFlags
	off, _ = cmd.Flags().GetBool(flagNoAutoMerge) //nolint:errcheck // registered with addAutoMergeCreationFlags
	return on, off
}

// linkAutoMerge finishes a link that may involve auto-merge: it switches
// auto-merge on when --auto-merge asked for it, and tells the user on stderr
// when the new change will merge by itself. It returns the change's state.
func linkAutoMerge(cmd *cobra.Command, target *projectTrailTarget, repoID string, linked api.ChangeCreateResponse, branch string) *api.ChangeAutoMerge {
	on, _ := autoMergeFlags(cmd)
	got := linked.AutoMerge
	if !on && (got == nil || !got.Enabled) {
		return got
	}
	errW := cmd.ErrOrStderr()
	trail, _, err := target.read(cmd.Context())
	if err != nil {
		if on {
			fmt.Fprintf(errW, "Warning: auto-merge was not switched on: reading the trail failed: %v; run %s\n", err, autoMergeCommand(cmd, target, "", 0, branch, false))
		}
		autoMergeCreatedNotice(errW, got, autoMergeCommand(cmd, target, "", 0, branch, true))
		return got
	}
	change := changeByID(trail, linked.ID)
	if on {
		// On a refusal the link's own state stands: the repository default
		// may already have switched auto-merge on.
		switched, warning := switchOnAutoMergeAfterLink(cmd.Context(), target.Client, repoID, trail, linked.ID, autoMergeCommand(cmd, target, "", 0, branch, false))
		switch {
		case warning != "":
			fmt.Fprintf(errW, "Warning: %s\n", warning)
		case switched == nil:
			fmt.Fprintln(errW, "Warning: auto-merge was requested for the new change, but the server did not report it; run entire trail show to check")
		default:
			if !switched.Enabled {
				fmt.Fprintln(errW, "Warning: the server accepted the request but auto-merge is still off for the new change; run entire trail show to check")
			}
			got = switched
		}
	}
	autoMergeCreatedNotice(errW, got, autoMergeCommand(cmd, target, change.Repository, change.Number, branch, true))
	return got
}

// withAutoMergeHint adds to a merge refused only for pending gates that
// auto-merge can merge it once they pass, when it is off and available.
func withAutoMergeHint(err error, t *api.TrailResource, ref trailChangeRef, gates []api.TrailGate) error {
	a := t.AutoMerge
	if err == nil || len(gates) == 0 || a == nil || a.Enabled || !a.Available {
		return err
	}
	for _, g := range gates {
		if g.Status != trailGatePending {
			return err
		}
	}
	return fmt.Errorf("%w\nhint: to have Entire merge it once the gates pass, run 'entire trail auto-merge %s'", err, ref.Args)
}

// autoMergeOffReasons puts entire-api's auto_merge_disabled reasons in plain
// words. An unknown reason is printed as it came.
var autoMergeOffReasons = map[string]string{ //nolint:gosec // reason codes and prose, not credentials
	"requested":        "someone switched it off",
	"closed":           "the change was closed",
	"base_changed":     "the base branch changed",
	"branch_changed":   "the branch was replaced or unlinked",
	"policy_disabled":  "the repository no longer allows auto-merge",
	"gates_disabled":   "trails were switched off for the repository",
	"no_blocking_gate": "no gate blocks merging any more",
	"pushed_by_other":  "someone other than the person who switched it on pushed",
	"push_unverified":  "a push could not be traced to the person who switched it on",
	"not_rolled_out":   "auto-merge is no longer available in this repository",
	"stack_not_moved":  "the change below merged, but this one was not moved onto its base",
	"token_expired":    "the 7-day permission to merge ran out",
	"permission_lost":  "the person who switched it on can no longer push",
	"merge_refused":    "the merge was refused for a reason the gates do not show",
}

func autoMergeTimelineSummary(item trailTimelineItem) string {
	switch item.Kind {
	case "auto_merge_enabled":
		return autoMergeOnLine(item.Source)
	case "auto_merge_disabled":
		return autoMergeOffLine(item.Reason, item.Detail)
	}
	return ""
}

func autoMergeOnLine(source string) string {
	if source == autoMergeSourceRepoDefault {
		return "auto-merge on (repository default)"
	}
	return "auto-merge on"
}

func autoMergeOffLine(reasonCode, detail string) string {
	reason, ok := autoMergeOffReasons[reasonCode]
	if !ok {
		reason = reasonCode
	}
	line := "auto-merge off"
	if reason != "" {
		line += ": " + reason
	}
	if detail != "" {
		line += " (" + detail + ")"
	}
	return tuiutil.SanitizeTerminalLabel(line)
}

// autoMergeWatchLine is a trail watch line for entire-api's auto_merge.enabled
// and auto_merge.disabled events. A switch-off with no actor is Entire's own.
func autoMergeWatchLine(ev reviewStreamEvent) string {
	if ev.EventType == "auto_merge.enabled" {
		line := autoMergeOnLine(payloadString(ev.Payload, "source"))
		if ev.ActorID != "" {
			line += " by " + tuiutil.SanitizeTerminalLabel(ev.ActorID)
		}
		return line
	}
	line := autoMergeOffLine(payloadString(ev.Payload, "reason"), payloadString(ev.Payload, "detail"))
	if ev.ActorID == "" {
		return line + " (by Entire)"
	}
	return line + " (by " + tuiutil.SanitizeTerminalLabel(ev.ActorID) + ")"
}
