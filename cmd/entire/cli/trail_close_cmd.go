package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/trail"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

type trailCloseOptions struct {
	Selector string
	Branch   string
	DryRun   bool
	Yes      bool
	JSON     bool
	// Undo reopens the change instead of closing it.
	Undo bool
	// PromptOut is the command's error stream: the confirmation renders there,
	// or on the terminal when it is redirected, never on stdout.
	PromptOut io.Writer
}

// trailCloseVerb is what the command does: close, or with --undo reopen.
type trailCloseVerb struct {
	target  string // the status requested: "closed" or "open"
	present string // "close", "reopen"
	past    string // "Closed", "Reopened"
}

func trailCloseVerbFor(undo bool) trailCloseVerb {
	if undo {
		return trailCloseVerb{target: string(trail.StatusOpen), present: "reopen", past: "Reopened"}
	}
	return trailCloseVerb{target: string(trail.StatusClosed), present: "close", past: "Closed"}
}

func newTrailCloseCmd(mode *trailMode) *cobra.Command {
	var opts trailCloseOptions

	cmd := &cobra.Command{
		Use:   "close [<trail>]",
		Short: mode.help("Close a trail without merging it", "Close one of a trail's changes without merging it"),
		Long: mode.help(`Close a trail without merging it, or with --undo reopen it.

If <trail> (a number, id, or branch) is omitted, closes the trail for the
current branch (or --branch).`, `Close one change of a project trail without merging it, or with --undo reopen it.

<trail> is a project trail number, ID, or <repo>/<number>. Without one, closes
the current branch's change. A project trail with one open change closes it, in
any repository; with several, they are listed so you can pass one as
<repo>/<number> or select it with --branch and --repo. Closing one change never
closes the trail's other changes, nor the ones beneath it in its stack.`) + mode.help(`

The trail is read first. A merged trail cannot be closed or reopened, and one
already in the requested state is left as it is. Open trails stacked on top of
it (based on its branch) are listed; they stay open.`, `

The change is read first. A merged change cannot be closed or reopened, and one
already in the requested state is left as it is. Open changes stacked on top of
it (based on its branch) are listed; they stay open.`) + `

Closing asks for confirmation unless --yes is passed; without a terminal to
prompt on (or with --json), it requires --yes. Reopening does not ask.

Pass --dry-run to only report what would happen; it exits non-zero when the
close would be refused.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Selector = selectorFromArgs(args)
			if err := ensureTrailRepoHasTarget(cmd, opts.Selector != "" || strings.TrimSpace(opts.Branch) != "", "pass a trail selector or --branch"); err != nil {
				return err
			}
			return runTrailClose(cmd, mode, opts)
		},
	}

	cmd.Flags().StringVar(&opts.Branch, "branch", "", mode.help("Branch of the trail (defaults to current); cannot be combined with a trail selector", "Select a repository branch within the trail"))
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Only report what would happen; do not close or reopen")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "Skip the confirmation prompt before closing")
	cmd.Flags().BoolVar(&opts.JSON, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&opts.Undo, "undo", false, "Reopen the change instead")

	return cmd
}

// trailCloseResultJSON is `trail close --json`. It is written for every outcome
// once the change has been read, including refusals, which still exit non-zero.
// Naming follows trailMergeResultJSON.
type trailCloseResultJSON struct {
	Number int `json:"number"`
	// Change, Project, and Trail name a project trail change; all three are
	// omitted for legacy trails.
	Change  string `json:"change,omitempty"`
	Project string `json:"project,omitempty"`
	Trail   int    `json:"trail,omitempty"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	// Status is the change's status after the command, empty when the server
	// accepted the request without reporting it; PreviousStatus is the one
	// read before it.
	Status         string `json:"status"`
	PreviousStatus string `json:"previousStatus"`
	DryRun         bool   `json:"dryRun"`
	// Closed is set without --undo, Reopened with it.
	Closed   *bool  `json:"closed,omitempty"`
	Reopened *bool  `json:"reopened,omitempty"`
	URL      string `json:"url,omitempty"`
	// StackedAbove names the open changes based on this one's branch.
	StackedAbove []string `json:"stackedAbove,omitempty"`
	// StackUnavailable is true when the stack could not be read, so changes
	// based on this one may exist although StackedAbove names none.
	StackUnavailable bool `json:"stackUnavailable,omitempty"`
	// Reasons explains a refusal or a close that had nothing to do.
	Reasons []string `json:"reasons"`
}

func newTrailCloseResultJSON(t *api.TrailResource, ref trailChangeRef, opts trailCloseOptions) *trailCloseResultJSON {
	status := trailCloseStatus(t.Status)
	out := &trailCloseResultJSON{
		Number: t.Number, Change: ref.Change, Project: ref.Project, Trail: ref.Trail, Branch: t.Branch, Base: t.Base,
		Status: status, PreviousStatus: status, DryRun: opts.DryRun, URL: strings.TrimSpace(t.URL), Reasons: []string{},
	}
	out.setDone(opts.Undo, false)
	return out
}

func (r *trailCloseResultJSON) setDone(undo, done bool) {
	if undo {
		r.Reopened = &done
		return
	}
	r.Closed = &done
}

// refuse records err as the reason for a refusal or a no-op and returns it.
func (r *trailCloseResultJSON) refuse(err error) error {
	r.Reasons = append(r.Reasons, err.Error())
	return err
}

func trailCloseStatus(status string) string {
	return strings.ToLower(strings.TrimSpace(status))
}

// trailCloseHintArgs is ref.Args plus what else names the same change when the
// hint is run from this clone: a legacy number is repository-local, so it keeps
// --repo; both keep the --context the command ran as.
func trailCloseHintArgs(cmd *cobra.Command, ref trailChangeRef, legacy bool) string {
	args := ref.Args
	if repo := trailRepoFlag(cmd); legacy && repo != "" {
		args += " --repo " + shellArg(repo)
	}
	if f := cmd.Flags().Lookup("context"); f != nil && f.Changed {
		if name := strings.TrimSpace(f.Value.String()); name != "" {
			args += " --context " + shellArg(name)
		}
	}
	return args
}

// runTrailClose closes (or reopens) the one change the selector resolves to,
// through that change's repository, which need not be this clone's.
func runTrailClose(cmd *cobra.Command, mode *trailMode, opts trailCloseOptions) error {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	if opts.JSON {
		w = io.Discard
	}
	opts.PromptOut = cmd.ErrOrStderr()
	selected, err := mode.workingContext(cmd, opts.Selector, opts.Branch, false)
	if err != nil {
		return err
	}
	if selected.Work.Number <= 0 {
		return errors.New("the selected change has no number yet")
	}
	ref := legacyTrailChangeRef(selected.Work.Number)
	if selected.Target != nil {
		ref = projectTrailChangeRef(selected.Repo, selected.Work.Number, selected.Parent.Number, selected.Target.Host+"/"+selected.Target.Project)
	}
	ref.Args = trailCloseHintArgs(cmd, ref, selected.Target == nil)
	base := selected.BasePath
	current, err := fetchTrailDetailAtPath(ctx, selected.Client, base, selected.Work.Number)
	if err != nil {
		return err
	}
	result := newTrailCloseResultJSON(&current, ref, opts)
	err = closeResolvedTrailChange(ctx, w, selected.Client, trailNumberPathForBase(base, selected.Work.Number), &current, ref, opts, result)
	return finishTrailJSONResult(cmd.OutOrStdout(), opts.JSON, result, err)
}

// closeResolvedTrailChange decides and performs the close once the change has
// been read, recording the outcome on result for --json.
func closeResolvedTrailChange(ctx context.Context, w io.Writer, client *api.Client, path string, current *api.TrailResource, ref trailChangeRef, opts trailCloseOptions, result *trailCloseResultJSON) error {
	verb := trailCloseVerbFor(opts.Undo)
	previous := trailCloseStatus(current.Status)
	refusal := trailCloseRefusal(ref, verb, previous)
	var above trailCloseAbove
	// The stack matters only to a close that will be requested.
	if !opts.Undo && refusal == nil && previous != verb.target {
		above = fetchTrailCloseAbove(ctx, client, path, ref)
		// An interrupt during the read is not an unreadable stack.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("read trail stack: %w", err)
		}
		result.StackedAbove, result.StackUnavailable = above.names, above.unavailable
	}
	printTrailClosePlan(w, current, ref, verb, previous, above)

	if refusal != nil {
		return result.refuse(refusal)
	}
	if previous == verb.target {
		reason := fmt.Sprintf("%s is already %s", ref.Label, verb.target)
		result.Reasons = append(result.Reasons, reason)
		fmt.Fprintf(w, "%s is already %s; nothing to do.\n", ref.Title(), verb.target)
		return nil
	}
	if opts.DryRun {
		fmt.Fprintf(w, "Would %s %s (dry run; nothing changed).\n", verb.present, ref.Label)
		return nil
	}
	if !opts.Undo {
		proceed, err := confirmTrailClose(ctx, w, opts.PromptOut, ref, above, opts.Yes, !opts.JSON && trailCloseCanPrompt())
		if err != nil {
			return result.refuse(err)
		}
		if !proceed {
			return nil
		}
	}
	updated, err := patchTrailChangeStatus(ctx, client, path, ref, verb)
	var refused *trailCloseAPIError
	if errors.As(err, &refused) {
		return result.refuse(err)
	}
	if err != nil {
		// Lost in transport or unreadable: the server may have applied it.
		return recordTrailCloseUnconfirmed(ref, verb, current, err, result)
	}
	return recordTrailCloseResult(w, ref, verb, current, updated, opts.Undo, result)
}

// recordTrailCloseUnconfirmed reports a request whose outcome is unknown: no
// claim that the change is unchanged, and a pointer to where to check it.
func recordTrailCloseUnconfirmed(ref trailChangeRef, verb trailCloseVerb, current *api.TrailResource, cause error, result *trailCloseResultJSON) error {
	result.Status = ""
	msg := fmt.Sprintf("cannot confirm whether %s was %s", ref.Label, verb.target)
	if page := strings.TrimSpace(current.URL); page != "" {
		msg += "; check it at " + tuiutil.SanitizeTerminalText(page)
	}
	return result.refuse(fmt.Errorf("%s: %w", msg, cause))
}

// trailCloseRefusal refuses a change the requested status cannot be set on.
func trailCloseRefusal(ref trailChangeRef, verb trailCloseVerb, status string) error {
	switch status {
	case string(trail.StatusMerged):
		return fmt.Errorf("cannot %s %s: it is merged", verb.present, ref.Label)
	case "":
		return fmt.Errorf("cannot %s %s: the server did not report its status; nothing was changed", verb.present, ref.Label)
	}
	return nil
}

// recordTrailCloseResult reports the status the server saved. Like `trail
// ready`, it claims nothing the response does not confirm.
func recordTrailCloseResult(w io.Writer, ref trailChangeRef, verb trailCloseVerb, current, updated *api.TrailResource, undo bool, result *trailCloseResultJSON) error {
	page := strings.TrimSpace(updated.URL)
	if page == "" {
		page = strings.TrimSpace(current.URL)
	}
	result.URL = page
	got := trailCloseStatus(updated.Status)
	if got == "" {
		// The request may have been applied: the status is unknown, not the
		// one read before it, and a reason says why closed stays false.
		result.Status = ""
		reason := fmt.Sprintf("the server accepted the request to %s %s but did not report its status", verb.present, ref.Label)
		if page != "" {
			reason += "; check it at " + page
		}
		result.Reasons = append(result.Reasons, reason)
		fmt.Fprintf(w, "Requested %s of %s, but the server did not report its status", verb.present, ref.Label)
		if page != "" {
			fmt.Fprintf(w, "; check it at %s", tuiutil.SanitizeTerminalText(page))
		}
		fmt.Fprintln(w)
		return nil
	}
	result.Status = got
	if got != verb.target {
		return result.refuse(fmt.Errorf("the server accepted the request but %s is still %s", ref.Label, tuiutil.SanitizeDisplayText(got)))
	}
	result.setDone(undo, true)
	fmt.Fprintf(w, "%s %s\n", verb.past, ref.Label)
	if page != "" {
		fmt.Fprintln(w, tuiutil.SanitizeTerminalText(page))
	}
	return nil
}

// printTrailClosePlan says what the command is about to do, styled like the
// merge readiness report.
func printTrailClosePlan(w io.Writer, t *api.TrailResource, ref trailChangeRef, verb trailCloseVerb, previous string, above trailCloseAbove) {
	styles := newStatusStyles(w)
	label := func(s string) string { return styles.render(styles.yellow, s) }
	fmt.Fprintf(w, "%s\n", styles.render(styles.yellow, fmt.Sprintf("%s (%s → %s)", ref.Title(),
		tuiutil.SanitizeDisplayText(t.Branch), tuiutil.SanitizeDisplayText(t.Base))))
	status := tuiutil.SanitizeDisplayText(previous)
	if status == "" {
		status = trailMergeUnknown
	}
	// The transition is shown only when the command will request it.
	if previous != verb.target && trailCloseRefusal(ref, verb, previous) == nil {
		status += " → " + verb.target
	}
	fmt.Fprintf(w, "  %s%s\n", label("Status:     "), status)
	if plan := above.plan(); plan != "" {
		fmt.Fprintf(w, "  %s%s\n", label("Stacked:    "), plan)
	}
}

// trailCloseAbove is the open changes stacked on top of the one being closed:
// based on its branch, directly or through others.
type trailCloseAbove struct {
	// names are the members above, bottom first: <repo>/<n> beside a project
	// change, #<n> beside a repository trail, or PR #<n> for a pull request no
	// change links (a GitHub stack can hold those).
	names       []string
	unavailable bool
}

// fetchTrailCloseAbove reads the open changes above the one at trailPath. Only
// the members after the current one are read; those beneath are not touched.
func fetchTrailCloseAbove(ctx context.Context, client *api.Client, trailPath string, ref trailChangeRef) trailCloseAbove {
	stack, ok := readTrailStack(ctx, client, trailPath)
	if !ok {
		return trailCloseAbove{unavailable: true}
	}
	if stack == nil {
		return trailCloseAbove{}
	}
	var above trailCloseAbove
	seen := false
	for _, raw := range stack.PullRequests {
		var member trailStackPullRequest
		if decodeTrailReadItem(raw, &member) != nil {
			if seen {
				return trailCloseAbove{unavailable: true}
			}
			continue
		}
		if member.Current {
			seen = true
			continue
		}
		if !seen || !trailStackMemberOpen(member) {
			continue
		}
		name := trailCloseMemberName(member, ref)
		if name == "" {
			return trailCloseAbove{unavailable: true}
		}
		above.names = append(above.names, name)
	}
	if !seen {
		return trailCloseAbove{unavailable: true}
	}
	return above
}

// trailCloseMemberName names a stack member, or "" when it carries neither a
// change number nor a pull request number. On GitHub trail_number is null for a
// pull request no change links; its pr_number still names it.
func trailCloseMemberName(member trailStackPullRequest, ref trailChangeRef) string {
	switch {
	case member.TrailNumber != nil:
		return ref.members([]int{*member.TrailNumber})
	case member.PRNumber != nil:
		return fmt.Sprintf("PR #%d", *member.PRNumber)
	}
	return ""
}

// trailStackMemberOpen counts a member whose status is not reported as open:
// closing must not hide a change that may still be based on this one.
func trailStackMemberOpen(member trailStackPullRequest) bool {
	if member.Status == nil {
		return true
	}
	switch trailCloseStatus(*member.Status) {
	case string(trail.StatusMerged), string(trail.StatusClosed):
		return false
	}
	return true
}

// plan is the line naming the members above, or "" when there are none.
func (a trailCloseAbove) plan() string {
	switch n := len(a.names); {
	case a.unavailable:
		return "the stack could not be read; any changes based on this one stay open"
	case n == 0:
		return ""
	case n == 1:
		return a.names[0] + " is based on it and stays open"
	default:
		return strings.Join(a.names, ", ") + " are based on it and stay open"
	}
}

// Seams for tests: whether a terminal can be prompted, and the prompt itself.
var (
	trailCloseCanPrompt = interactive.CanPromptInteractively
	trailClosePrompt    = func(ctx context.Context, errOut io.Writer, title string) (bool, error) {
		return promptTrailConfirm(ctx, errOut, "trail close", title)
	}
)

// confirmTrailClose decides whether the close should proceed, as
// confirmTrailMergeBypass does: --yes proceeds silently; otherwise it needs an
// interactive terminal, and without one it refuses rather than closing
// unprompted. A declined prompt is a clean cancel; a cancelled context is an
// interruption, returned as an error wrapping ctx.Err().
func confirmTrailClose(ctx context.Context, w, promptOut io.Writer, ref trailChangeRef, above trailCloseAbove, yes, canPrompt bool) (bool, error) {
	if yes {
		return true, nil
	}
	if !canPrompt {
		return false, fmt.Errorf("refusing to close %s without confirmation; pass --yes", ref.Label)
	}
	// huh opens the TTY during form startup regardless of context state.
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("trail close confirmation cancelled: %w", err)
	}
	// Everything goes in the title: accessible mode renders only a field's
	// title and options.
	lines := []string{fmt.Sprintf("Close %s without merging it?", ref.Label)}
	if plan := above.plan(); plan != "" {
		lines = append(lines, "Stacked: "+plan)
	}
	lines = append(lines, fmt.Sprintf("Reopen it with 'entire trail close %s --undo'.", ref.Args))
	confirmed, err := trailClosePrompt(ctx, promptOut, strings.Join(lines, "\n"))
	if err != nil {
		return false, err
	}
	if !confirmed {
		fmt.Fprintln(w, "Close cancelled.")
		return false, nil
	}
	return true, nil
}

// patchTrailChangeStatus sends the status alone to the change's repository-ID
// route and returns the change as the server saved it.
func patchTrailChangeStatus(ctx context.Context, client *api.Client, path string, ref trailChangeRef, verb trailCloseVerb) (*api.TrailResource, error) {
	status := verb.target
	return sendTrailPatchChecked(ctx, client, path, api.TrailUpdateRequest{Status: &status}, func(resp *http.Response) error {
		return trailCloseResponseError(resp, ref, verb)
	})
}

// trailCloseAPIError carries a sanitized message for an API refusal while
// still unwrapping to the *api.HTTPError behind it.
type trailCloseAPIError struct {
	text string
	err  error
}

func (e *trailCloseAPIError) Error() string { return e.text }
func (e *trailCloseAPIError) Unwrap() error { return e.err }

// trailCloseResponseError maps a refused PATCH. Not checkTrailResponse: it
// would report a missing permission (403) as an expired login.
func trailCloseResponseError(resp *http.Response, ref trailChangeRef, verb trailCloseVerb) error {
	checkErr := api.CheckResponse(resp)
	if checkErr == nil {
		return nil
	}
	var httpErr *api.HTTPError
	if !errors.As(checkErr, &httpErr) {
		return &trailCloseAPIError{text: fmt.Sprintf("cannot %s %s: trail API: %s", verb.present, ref.Label, tuiutil.SanitizeDisplayText(checkErr.Error())), err: checkErr}
	}
	reason := tuiutil.SanitizeDisplayText(httpErr.Error())
	if detail := tuiutil.SanitizeDisplayText(httpErr.Detail); detail != "" && detail != tuiutil.SanitizeDisplayText(httpErr.Message) {
		reason += ": " + detail
	}
	text := fmt.Sprintf("cannot %s %s: %s", verb.present, ref.Label, reason)
	switch httpErr.StatusCode {
	case http.StatusUnauthorized:
		text += " (run 'entire login' to re-authenticate)"
	case http.StatusForbidden:
		text += fmt.Sprintf(" (you may not have permission to %s changes in this repo)", verb.present)
	}
	return &trailCloseAPIError{text: text, err: checkErr}
}
