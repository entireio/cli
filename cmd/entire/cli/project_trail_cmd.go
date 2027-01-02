package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/trail"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

const trailBranchActionLink = "link"

// trailChangeGatesTimeout bounds the merge gate reads behind `trail show`.
// The trail renders without them, so a slow cell only drops a change's gates.
const trailChangeGatesTimeout = 5 * time.Second

func projectTrailSelector(args []string) string {
	if len(args) == 1 {
		return strings.TrimSpace(args[0])
	}
	return ""
}

func addProjectTrailSelectorFlags(cmd *cobra.Command) {
	cmd.Flags().String("branch", "", "Discover the project trail through this repository branch (defaults to current branch when no trail is given)")
}

func newProjectTrailShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "show [<trail>]", Short: "Show trail intent and its repositories and branches",
		Long: "Show a project trail by its project-local number or ULID, or the trail of <repo>/<number> branch work. Without a selector, follow the current branch's parent. Use --branch to follow another branch's parent. Open changes, and the change the trail was reached through, show their merge gates (the first 20 changes). With --web, open the trail's page in the browser instead, or the change's page when the trail was reached through a change.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, err := resolveProjectTrail(cmd, projectTrailSelector(args))
			if err != nil {
				return err
			}
			out, _, err := target.read(cmd.Context())
			if err != nil {
				return err
			}
			if webRequested(cmd) {
				return openInWeb(cmd, projectTrailWebURL(out, target.Change))
			}
			return printProjectTrail(cmd, out, target.Change, lookupProjectTrailGates(cmd, target, out))
		},
	}
	addProjectTrailSelectorFlags(cmd)
	addJSONFlag(cmd)
	addWebFlag(cmd)
	return cmd
}

// projectTrailWebURL is the page `trail show --web` opens: the page of the
// change the trail was reached through when that change can be named as
// <repo>/<number>, otherwise the trail's own page.
func projectTrailWebURL(item api.ProjectTrail, current *projectTrailCurrentChange) string {
	item.URL = strings.TrimSpace(item.URL)
	if current == nil {
		return item.URL
	}
	for _, c := range item.Changes {
		if c.ID != current.ID {
			continue
		}
		if c.Repository == "" {
			c.Repository = current.Repo
		}
		selector, _ := trailChangeSelectorFor(c)
		if u := projectTrailChangeURL(item.URL, selector); u != "" {
			return u
		}
		break
	}
	return item.URL
}

// lookupProjectTrailGates reads the mergeability snapshot of each open change,
// and of the change the trail was reached through whatever its status, from
// its repository trail, keyed by change ID. A change missing from the result
// was not looked up or could not be read; the result is never nil, so every
// change carries the key in --json. Failures are summed into one
// warning so a partial-access reader sees the trail rather than an error.
func lookupProjectTrailGates(cmd *cobra.Command, target *projectTrailTarget, item api.ProjectTrail) map[string]trailChangeState {
	var changes []api.ChangeSummary
	for _, c := range item.Changes {
		if c.Number <= 0 {
			continue // Not yet a repository trail; there is nothing to read.
		}
		if target.Change != nil && c.ID == target.Change.ID {
			if c.Repository == "" {
				c.Repository = target.Change.Repo
			}
			// First, so the lookup cap never drops the change the user asked about.
			changes = append([]api.ChangeSummary{c}, changes...)
			continue
		}
		if trail.Status(c.Status).IsFinished() {
			continue
		}
		changes = append(changes, c)
	}
	if len(changes) == 0 {
		return map[string]trailChangeState{}
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), trailChangeGatesTimeout)
	defer cancel()
	// The current change's repository is already open from resolving the
	// trail; reuse it as reviews do (trail_working_context.go).
	var local trailRepoAccess
	if target.Change != nil {
		local = target.Change.Access
	}
	gates, failed := lookupTrailChangeData(ctx, newTrailRepoClientOpener(trailInsecureHTTP(cmd)), target, local, changes, readTrailChangeState)
	if failed > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not load merge gates for %d change(s)\n", failed)
	}
	if skipped := len(changes) - trailChangeReviewLimit; skipped > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Merge gates are shown for the first %d changes; %d more were not read.\n", trailChangeReviewLimit, skipped)
	}
	return gates
}

// trailChangeState is what `trail show` reads from a change's repository
// trail: its merge gates snapshot and whether it is ready for review.
type trailChangeState struct {
	mergeability *api.TrailMergeability
	// status is the change's status when the snapshot was read. It comes from
	// that same read, not the project trail's summary, which can lag behind it.
	status trail.Status
	// readyForReview is nil when the server omits it, when the change has no
	// approvals gate, or when it is merged or closed. Readiness is only
	// recorded behind that gate and the server resets it once a change is
	// merged or closed, so in both cases false would wrongly read as a draft.
	// A change in the legacy draft status keeps its false: it is a draft.
	readyForReview *bool
}

// trailApprovalsGateKey is the merge gate readiness is recorded behind.
const trailApprovalsGateKey = "approvals"

func readTrailChangeState(ctx context.Context, access *trailRepoAccess, number int) (trailChangeState, error) {
	detail, err := fetchTrailDetailAtPath(ctx, access.Client, access.BasePath, number)
	if err != nil {
		return trailChangeState{}, err
	}
	mg, err := detail.DecodeMergeability()
	if err != nil {
		return trailChangeState{}, fmt.Errorf("trail %d: %w", number, err)
	}
	state := trailChangeState{mergeability: mg, status: trail.Status(detail.Status)}
	if !state.status.IsFinished() && mg != nil && slices.ContainsFunc(mg.Gates, func(g api.TrailGate) bool { return g.GateKey == trailApprovalsGateKey }) {
		state.readyForReview = detail.ReadyForReview
	}
	return state, nil
}

// projectTrailJSON is a project trail as `--json` prints it: each change
// gains its page inside the trail, and the change the trail was reached
// through is marked current. URL stays the whole trail's page.
type projectTrailJSON struct {
	api.ProjectTrail

	Changes []projectTrailChangeJSON `json:"changes,omitempty"`
}

type projectTrailChangeJSON struct {
	api.ChangeSummary

	URL     string `json:"url,omitempty"`
	Current bool   `json:"current,omitempty"`
	// Mergeability is the change's merge gates snapshot, set only by `trail
	// show`. There it is always present and null when there is no snapshot: a
	// merged or closed change that was not read, a failed read (which also
	// warns on stderr), or a read whose server has no snapshot yet (no
	// warning; the repository trail's own --json prints null for it too). A
	// missing verdict so never reads as "mergeable": false; commands that do
	// not read gates omit the key, which is why it points to a possibly nil
	// snapshot.
	Mergeability **trailMergeabilityJSON `json:"mergeability,omitempty"`
	// ReadyForReview is set only by `trail show`, for a change it read that
	// has an approvals gate and is not merged or closed: false is a draft.
	// Absent otherwise, since readiness is not recorded without that gate and
	// is reset once the change is merged or closed.
	ReadyForReview *bool `json:"readyForReview,omitempty"`

	// gates is the snapshot for the human view; gatesLoaded tells a change
	// whose read returned no snapshot from one that was not read. readStatus
	// is the status that read returned.
	gates       *api.TrailMergeability
	gatesLoaded bool
	readStatus  trail.Status

	// selector is the change as <repo>/<number>, from the summary's repository
	// or, for the current change, the one the CLI resolved when the summary
	// has none; empty when no valid repository name is known.
	selector string
}

// projectTrailChangeURL is a change's page under its trail's server-supplied
// URL, <trail URL>/changes/<repo>/<number>; empty when either is unknown.
// The selector is validated, so it is safe as path segments. The path is
// appended to the parsed URL, so a query on the trail URL stays a query
// rather than swallowing the change's path; a fragment belongs to the trail's
// page and is dropped.
func projectTrailChangeURL(trailURL, selector string) string {
	trailURL = strings.TrimSpace(trailURL)
	if trailURL == "" || selector == "" {
		return ""
	}
	u, err := url.Parse(trailURL)
	if err != nil {
		return ""
	}
	u.Fragment, u.RawFragment = "", ""
	return u.JoinPath("changes", selector).String()
}

// printProjectTrail renders a project trail. current is the change the trail
// was reached through, or nil when it was selected directly. gates holds the
// changes' mergeability snapshots by change ID; nil when the command does
// not read gates.
func printProjectTrail(cmd *cobra.Command, item api.ProjectTrail, current *projectTrailCurrentChange, gates map[string]trailChangeState) error {
	out := projectTrailJSON{ProjectTrail: item, Changes: mapSlice(item.Changes, func(c api.ChangeSummary) projectTrailChangeJSON {
		entry := projectTrailChangeJSON{ChangeSummary: c}
		named := c
		if current != nil && c.ID == current.ID {
			entry.Current = true
			if named.Repository == "" {
				named.Repository = current.Repo
			}
		}
		entry.selector, _ = trailChangeSelectorFor(named)
		entry.URL = projectTrailChangeURL(item.URL, entry.selector)
		if gates != nil {
			var state trailChangeState
			state, entry.gatesLoaded = gates[c.ID]
			entry.gates, entry.readStatus, entry.ReadyForReview = state.mergeability, state.status, state.readyForReview
			snapshot := toTrailMergeabilityJSON(entry.gates)
			entry.Mergeability = &snapshot
		}
		return entry
	})}
	if jsonRequested(cmd) {
		return printJSON(cmd.OutOrStdout(), out)
	}
	printProjectTrailDetails(cmd.OutOrStdout(), item, out.Changes)
	return nil
}

// printProjectTrailDetails renders the human project `trail show` view in the
// legacy view's style: a yellow title, indented fields with aligned yellow
// labels, colored statuses, then the changes and the intent.
func printProjectTrailDetails(w io.Writer, item api.ProjectTrail, changes []projectTrailChangeJSON) {
	styles := newStatusStyles(w)
	label := func(s string) string { return styles.render(styles.yellow, s) }
	status := func(s string) string {
		if style, ok := trailStatusColor(styles, trail.Status(s)); ok {
			return styles.render(style, s)
		}
		return s
	}

	type field struct{ name, value string }
	fields := []field{
		{"ID:", tuiutil.SanitizeTerminalLabel(item.ID)},
		{"Project:", projectTrailProjectLabel(item)},
	}
	if strings.TrimSpace(item.Phase) != "" {
		fields = append(fields, field{"Phase:", styles.render(styles.yellow, trailPhaseDisplay(tuiutil.SanitizeTerminalLabel(item.Phase)))})
	} else { // Older servers omit phase.
		fields = append(fields, field{"Status:", status(tuiutil.SanitizeTerminalLabel(item.Status))})
	}
	if trailURL := strings.TrimSpace(item.URL); trailURL != "" {
		fields = append(fields, field{"URL:", tuiutil.SanitizeTerminalText(trailURL)})
	}
	if len(item.Assignees) > 0 {
		fields = append(fields, field{"Assignees:", tuiutil.SanitizeTerminalLabel(strings.Join(item.Assignees, ", "))})
	}
	if t := strings.TrimSpace(item.Type); t != "" {
		fields = append(fields, field{"Type:", tuiutil.SanitizeTerminalLabel(t)})
	}
	if p := strings.TrimSpace(item.Priority); p != "" && p != string(trail.PriorityNone) {
		fields = append(fields, field{"Priority:", tuiutil.SanitizeTerminalLabel(p)})
	}
	const timeLayout = "2006-01-02T15:04:05Z07:00"
	if !item.CreatedAt.IsZero() {
		fields = append(fields, field{"Created:", item.CreatedAt.Format(timeLayout)})
	}
	if !item.LastActivityAt.IsZero() {
		fields = append(fields, field{"Last activity:", item.LastActivityAt.Format(timeLayout)})
	}
	if item.ClosedAt != nil {
		fields = append(fields, field{"Closed:", item.ClosedAt.Format(timeLayout)})
	}
	width := 0
	for _, f := range fields {
		width = max(width, len(f.name))
	}

	fmt.Fprintln(w, label(fmt.Sprintf("Trail #%d: %s", item.Number, tuiutil.SanitizeTerminalLabel(item.Title))))
	for _, f := range fields {
		fmt.Fprintf(w, "  %s %s\n", label(f.name+strings.Repeat(" ", width-len(f.name))), f.value)
	}
	if len(changes) > 0 {
		fmt.Fprintf(w, "  %s\n", label("Changes:"))
		headers := []string{colHeaderChange, colHeaderBranch, colHeaderBase, colHeaderStatus, colHeaderURL}
		const statusCol = 3
		rows := make([][]string, len(changes))
		for i, c := range changes {
			// Without a valid repository name there is no selector to show;
			// the branch still identifies the change.
			change := c.selector
			if change == "" {
				change = "-"
			}
			if c.Current {
				change += " (current)"
			}
			rows[i] = []string{change, tuiutil.SanitizeTerminalLabel(c.Branch), tuiutil.SanitizeTerminalLabel(c.Base), tuiutil.SanitizeTerminalLabel(c.Status), tuiutil.SanitizeTerminalText(c.URL)}
		}
		// Pad on the plain text, then style, so color codes do not skew alignment.
		widths := columnWidths(headers, rows)
		writeRow := func(cells []string, style func(col int, cell string) string) {
			var b strings.Builder
			b.WriteString("    ")
			for i, cell := range cells {
				padded := cell
				if i < len(cells)-1 {
					padded += strings.Repeat(" ", widths[i]-lipgloss.Width(cell)+2)
				}
				b.WriteString(style(i, padded))
			}
			fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
		}
		writeRow(headers, func(_ int, cell string) string { return label(cell) })
		for _, r := range rows {
			writeRow(r, func(col int, cell string) string {
				if col == statusCol {
					return strings.Replace(cell, strings.TrimSpace(cell), status(strings.TrimSpace(cell)), 1)
				}
				return cell
			})
		}
	}
	printProjectTrailChangeGates(w, styles, label, changes)
	if item.Body != "" {
		fmt.Fprintf(w, "\n%s\n%s\n", label("Intent:"), tuiutil.SanitizeTerminalText(item.Body))
	}
}

// printProjectTrailChangeGates prints each read change's review state and
// merge gates, indented one level under the change. A merged or closed change
// leads with that status, since its gates are then history.
func printProjectTrailChangeGates(w io.Writer, styles statusStyles, label func(string) string, changes []projectTrailChangeJSON) {
	for _, c := range changes {
		name := c.selector
		if name == "" {
			name = tuiutil.SanitizeTerminalLabel(c.Branch)
		}
		if !c.gatesLoaded {
			// The summary carries auto-merge even when the gates are not read.
			if line := autoMergeShowLine(c.AutoMerge); line != "" {
				fmt.Fprintf(w, "  %s%s\n", label("Auto-merge for "+name+": "), line)
			}
			continue
		}
		fmt.Fprintf(w, "  %s\n", label("Gates for "+name+":"))
		// Indent the single-trail block one level under its change.
		var block strings.Builder
		if c.readStatus.IsFinished() {
			status := string(c.readStatus)
			if style, ok := trailStatusColor(styles, c.readStatus); ok {
				status = styles.render(style, status)
			}
			fmt.Fprintf(&block, "  %s%s\n", label("Status:     "), status)
		}
		if c.ReadyForReview != nil {
			review := styles.render(styles.yellow, "draft")
			if *c.ReadyForReview {
				review = styles.render(styles.green, "ready for review")
			}
			fmt.Fprintf(&block, "  %s%s\n", label("Review:     "), review)
		}
		if line := autoMergeShowLine(c.AutoMerge); line != "" {
			fmt.Fprintf(&block, "  %s%s\n", label("Auto-merge: "), line)
		}
		printTrailMergeability(&block, styles, label, c.gates, c.readStatus.IsFinished())
		for line := range strings.Lines(block.String()) {
			fmt.Fprint(w, "  "+line)
		}
	}
}

func newProjectTrailListCmd() *cobra.Command {
	var filter projectTrailFilter
	var cursor string
	var pageSize int
	var mine bool
	cmd := &cobra.Command{
		Use: "list", Short: "List trails in a project",
		Long: "List trails in one explicitly selected --project, newest update first, without requiring a checkout. --project is required even inside a clone; --repo only filters within that project. Requests go directly to the project's assigned cell. --phase filters on the server before pagination. Use --page-token with the same project and filters to continue. Omitting --phase includes all phases.\n\n" +
			"--mine instead lists the trails you authored or are assigned, across every project and region, latest activity first. It returns one page of up to --limit trails and takes no --project, --repo, or --page-token; a region that cannot be reached is reported as a warning.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := filter.validate(); err != nil {
				return err
			}
			if pageSize < 1 || pageSize > trailListServerMaxLimit {
				return errors.New("--limit must be between 1 and 100")
			}
			if mine {
				if projectTrailProjectFlag(cmd) != "" || trailRepoFlag(cmd) != "" || cursor != "" {
					return errors.New("--mine lists across every project; it cannot be combined with --project, --repo, or --page-token")
				}
				out, err := listMyProjectTrails(cmd, filter, pageSize)
				if err != nil {
					return err
				}
				printMyProjectTrailsWarnings(cmd.ErrOrStderr(), out)
				if jsonRequested(cmd) {
					return printJSON(cmd.OutOrStdout(), out)
				}
				return printMyProjectTrails(cmd.OutOrStdout(), out)
			}
			page, project, err := listProjectTrails(cmd, filter, pageSize, cursor)
			if err != nil {
				return err
			}
			items := page.Items
			if jsonRequested(cmd) {
				return printJSON(cmd.OutOrStdout(), page)
			}
			if err := printTable(cmd.OutOrStdout(), []string{colHeaderProject, "NUMBER", "ID", "PHASE", colHeaderTitle}, items, func(t api.ProjectTrail) []string {
				return []string{tuiutil.SanitizeTerminalLabel(project), strconv.Itoa(t.Number), t.ID, projectTrailPhaseLabel(t), tuiutil.SanitizeTerminalLabel(t.Title)}
			}); err != nil {
				return err
			}
			if len(items) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No matching trails on this page.")
			}
			if page.NextPageToken != nil && *page.NextPageToken != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Next page: --page-token %s\n", tuiutil.SanitizeTerminalText(*page.NextPageToken))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&filter.phase, "phase", "", "Filter by trail phase (planning, building, complete, closed)")
	// Keep the stored-status filter for existing scripts.
	cmd.Flags().StringVar(&filter.status, cmdStatus, "", "Filter by stored status (open, closed)")
	hideProjectTrailStatus(cmd)
	cmd.MarkFlagsMutuallyExclusive(cmdStatus, "phase")
	cmd.Flags().IntVarP(&pageSize, "limit", "n", 50, "Page size (1-100)")
	cmd.Flags().StringVar(&cursor, "page-token", "", "Continue from nextPageToken")
	cmd.Flags().BoolVar(&mine, "mine", false, "List trails you authored or are assigned, across every project and region")
	addJSONFlag(cmd)
	return cmd
}

func validProjectTrailStatus(status string) bool {
	return status == string(trail.StatusOpen) || status == string(trail.StatusClosed)
}

const (
	projectTrailIntentFlag = "intent"
	projectTrailBodyFlag   = "body" // Hidden compatibility spelling.
)

type projectTrailFields struct {
	Title, Intent, Status, Type, Priority string
	Assignees                             []string
}

func (f *projectTrailFields) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.Title, "title", "", "Trail title")
	cmd.Flags().StringVar(&f.Intent, projectTrailIntentFlag, "", "Trail intent (--intent= clears it on update)")
	cmd.Flags().StringVar(&f.Intent, projectTrailBodyFlag, "", "Compatibility alias for --intent")
	if err := cmd.Flags().MarkHidden(projectTrailBodyFlag); err != nil {
		panic(fmt.Sprintf("hide body flag: %v", err))
	}
	cmd.MarkFlagsMutuallyExclusive(projectTrailIntentFlag, projectTrailBodyFlag)
	cmd.Flags().StringVar(&f.Status, "status", "", "Close or reopen a trail without changes (closed, open)")
	cmd.Flags().StringVar(&f.Type, "type", "", fmt.Sprintf("Type (%s)", formatValidTypes()))
	cmd.Flags().StringVar(&f.Priority, "priority", "", fmt.Sprintf("Priority (%s)", formatValidPriorities()))
	cmd.Flags().StringSliceVar(&f.Assignees, "assignee", nil, "Assignee logins; replaces the complete list (--assignee= clears it)")
}

func validateProjectTrailStatusFlag(cmd *cobra.Command, status string) error {
	if cmd.Flags().Changed(cmdStatus) && !validProjectTrailStatus(status) {
		return errors.New("project trail status must be open or closed (merged belongs to a change)")
	}
	return nil
}

func (f *projectTrailFields) validate(cmd *cobra.Command, creating bool) error {
	if (creating || cmd.Flags().Changed("title")) && strings.TrimSpace(f.Title) == "" {
		return errors.New("--title is required and must not be empty")
	}
	if err := validateProjectTrailStatusFlag(cmd, f.Status); err != nil {
		return err
	}
	return validateTrailCreateEnums(cmd, f.Type, f.Priority)
}

func newProjectTrailUpdateCmd() *cobra.Command {
	var fields projectTrailFields
	var add, remove []string
	cmd := &cobra.Command{
		Use: "update [<trail>]", Short: "Update trail intent and metadata",
		Long: "Update trail intent and metadata. Use --status only to close or reopen a trail without changes. Once a change is linked, the trail phase follows its changes automatically.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := fields.validate(cmd, false); err != nil {
				return err
			}
			patch := projectTrailUpdatePatch(cmd, &fields)
			assigning := cmd.Flags().Changed("assignee") || cmd.Flags().Changed("add-assignee") || cmd.Flags().Changed("remove-assignee")
			if patch == (api.ProjectTrailUpdateRequest{}) && !assigning {
				return errors.New("provide at least one field to update")
			}
			selector := projectTrailSelector(args)
			target, err := resolveProjectTrail(cmd, selector)
			if err != nil {
				return err
			}
			current, etag, err := target.read(cmd.Context())
			if err != nil {
				return err
			}
			if etag == "" {
				return errors.New("project trail read returned no ETag; refusing an unprotected update")
			}
			if err := checkTrailStatusUpdate(current, target, patch.Status); err != nil {
				return err
			}
			path, err := projectTrailUpdatePath(cmd, selector, target, current)
			if err != nil {
				return err
			}
			if assigning {
				if patch.Assignees, err = projectTrailUpdateAssignees(cmd, current, fields.Assignees, add, remove); err != nil {
					return err
				}
			}
			// Announce only once nothing local can stop the write.
			if target.Change != nil && !isProjectTrailSelector(selector) {
				fmt.Fprintln(cmd.ErrOrStderr(), projectTrailParentUpdateNotice(current, target.Change, selector, cmd.Flags().Changed("title")))
			}
			var out api.ProjectTrail
			if _, err := target.Client.ProjectTrailRequest(cmd.Context(), http.MethodPatch, path, patch, http.Header{"If-Match": {etag}}, &out); err != nil {
				return projectTrailUpdateRefusal(fmt.Errorf("update project trail: %w", err), selector, target, current)
			}
			if err := target.validateResponse(out); err != nil {
				return err
			}
			return printProjectTrail(cmd, out, target.Change, nil)
		},
	}
	fields.flags(cmd)
	cmd.Flags().StringSliceVar(&add, "add-assignee", nil, "Add assignee logins")
	cmd.Flags().StringSliceVar(&remove, "remove-assignee", nil, "Remove assignee logins")
	cmd.MarkFlagsMutuallyExclusive("assignee", "add-assignee")
	cmd.MarkFlagsMutuallyExclusive("assignee", "remove-assignee")
	addProjectTrailSelectorFlags(cmd)
	addJSONFlag(cmd)
	return cmd
}

// projectTrailUpdatePatch carries only the intent fields given on the command
// line, so an omitted flag leaves that field as it is.
func projectTrailUpdatePatch(cmd *cobra.Command, fields *projectTrailFields) api.ProjectTrailUpdateRequest {
	var patch api.ProjectTrailUpdateRequest
	if cmd.Flags().Changed(projectTrailIntentFlag) || cmd.Flags().Changed(projectTrailBodyFlag) {
		patch.Body = &fields.Intent
	}
	for _, field := range []struct {
		name  string
		value *string
		dest  **string
	}{
		{"title", &fields.Title, &patch.Title},
		{"status", &fields.Status, &patch.Status}, {"type", &fields.Type, &patch.Type}, {"priority", &fields.Priority, &patch.Priority},
	} {
		if cmd.Flags().Changed(field.name) {
			*field.dest = field.value
		}
	}
	return patch
}

// projectTrailUpdateAssignees is the complete assignee list to send: --assignee
// replaces it, --add-assignee/--remove-assignee edit the current one, and an
// empty result is sent as [] to clear it.
func projectTrailUpdateAssignees(cmd *cobra.Command, current api.ProjectTrail, replace, add, remove []string) (*[]string, error) {
	assignees := current.Assignees
	if cmd.Flags().Changed("assignee") {
		assignees = replace
	}
	if len(add) > 0 || len(remove) > 0 {
		var err error
		if assignees, err = mergeProjectTrailAssignees(cmd.Context(), current, add, remove); err != nil {
			return nil, err
		}
	}
	if assignees == nil {
		assignees = []string{}
	}
	return &assignees, nil
}

// isProjectTrailSelector reports whether selector names the project trail
// itself (a number or ULID) rather than one of its changes.
func isProjectTrailSelector(selector string) bool {
	if selector == "" {
		return false
	}
	_, isChange := parseProjectTrailChangeSelector(selector)
	return !isChange
}

// projectTrailParentUpdateNotice names the trail an update reached through a
// change (no selector, --branch, or <repo>/<number>) writes to. Every update
// field belongs to the project trail and is shared by all of its changes,
// which a change selector or branch does not make obvious.
// When the update sets a new title, the current one is about to go away, so
// the notice names the trail by number only.
func projectTrailParentUpdateNotice(trail api.ProjectTrail, change *projectTrailCurrentChange, selector string, retitling bool) string {
	name := "trail " + trail.ID
	if trail.Number > 0 {
		name = fmt.Sprintf("trail #%d", trail.Number)
	}
	name = tuiutil.SanitizeDisplayLine(name)
	if !retitling {
		name += " \"" + tuiutil.SanitizeDisplayLine(trail.Title) + "\""
	}
	return fmt.Sprintf("Updating %s (parent of %s); these fields apply to the whole trail, not just this change.",
		name, tuiutil.SanitizeDisplayLine(projectTrailChangeLabel(trail, change, selector)))
}

// projectTrailChangeLabel names the change an update reached: a
// <repo>/<number> selector as given, else the trail's summary of that change
// as <repo>/<number> or its branch.
func projectTrailChangeLabel(trail api.ProjectTrail, change *projectTrailCurrentChange, selector string) string {
	if _, ok := parseProjectTrailChangeSelector(selector); ok {
		return selector
	}
	for _, c := range trail.Changes {
		if c.ID != change.ID {
			continue
		}
		repo := c.Repository
		if repo == "" {
			repo = change.Repo
		}
		if repo != "" && c.Number > 0 {
			return fmt.Sprintf("%s/%d", repo, c.Number)
		}
		if c.Branch != "" {
			return c.Branch
		}
	}
	return "the selected change"
}

// Local creation publishes the branch, then links it atomically with intent.
// The CLI never compensates a failed request by deleting shared remote work.
func newProjectTrailCreateCmd() *cobra.Command {
	var fields projectTrailFields
	var branch, base, action, key string
	var noBranch, checkout bool
	var addAssignees []string
	cmd := &cobra.Command{
		Use: cmdCreate, Short: "Create a trail and publish its branch",
		Long: "Create a repository-scoped project trail, then link its branch. In the current repository, publish the local branch first; no separate commit or push is required. Uses the current feature branch, or derives a new branch from the title when on the base branch. Use --branch to choose a branch, or --no-branch for intent only. With --no-branch, the current or --repo repository becomes the Trail scope and requires repository write access; --project without --repo creates unscoped intent instead. Repository writers can create scoped trails and link branches. Unscoped creation requires project management. With a branch, --idempotency-key applies only to linking; if linking fails, retry with trail link rather than creating another trail. With --repo, no local branch is published: link existing remote work or use --branch-action create to create it on the server from --base. This command does not commit changes, and does not change the local checkout unless --checkout switches to the published branch afterwards; otherwise it prints the git switch command when the linked branch is not the current one. Branches are preserved if creation fails.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := fields.validate(cmd, true); err != nil {
				return err
			}
			if !noBranch && fields.Status == string(trail.StatusClosed) {
				return errors.New("--status closed requires --no-branch; a trail with changes follows their phase automatically")
			}
			if noBranch && (cmd.Flags().Changed("branch") || cmd.Flags().Changed("base") || cmd.Flags().Changed("branch-action")) {
				return errors.New("--no-branch cannot be combined with --branch, --base, or --branch-action")
			}
			autoMerge, noAutoMerge := autoMergeFlags(cmd)
			if noBranch && (autoMerge || noAutoMerge) {
				return errors.New("--no-branch creates no change, so --auto-merge and --no-auto-merge do not apply")
			}
			if err := validateProjectTrailCreateCheckout(cmd, checkout, noBranch, action); err != nil {
				return err
			}
			request := api.ProjectTrailCreateRequest{
				Title: fields.Title, Body: fields.Intent, Status: fields.Status,
				Type: fields.Type, Priority: fields.Priority, Assignees: unionAssignees(fields.Assignees, addAssignees),
			}
			var current string
			if !noBranch {
				var err error
				branch, base, current, err = resolveProjectTrailCreateBranch(cmd, fields.Title, branch, base)
				if err != nil {
					return err
				}
			}
			if err := validateProjectTrailBranch(cmd, branch, action); err != nil {
				return err
			}
			if !noBranch || trailRepoFlag(cmd) != "" || projectTrailProjectFlag(cmd) == "" {
				change := projectTrailChangeRequest(fields.Status, "", branch, base, action)
				change.AutoMerge = declineAutoMerge(noAutoMerge)
				return createAndPrintRepositoryScopedProjectTrail(cmd, request, change, key, current, checkout)
			}
			return createUnscopedProjectTrail(cmd, request, key)
		},
	}
	fields.flags(cmd)
	hideProjectTrailStatus(cmd)
	cmd.Flags().BoolVar(&noBranch, "no-branch", false, "Create intent scoped to the current or --repo repository; --project alone creates unscoped intent")
	cmd.Flags().BoolVar(&checkout, "checkout", false, "Switch to the published branch after creating the trail")
	// Accepted for scripts written against the legacy create command.
	cmd.Flags().StringSliceVar(&addAssignees, "add-assignee", nil, "Assignee logins (alias of --assignee)")
	if err := cmd.Flags().MarkHidden("add-assignee"); err != nil {
		panic(fmt.Sprintf("hide add-assignee flag: %v", err))
	}
	addProjectTrailCreationFlags(cmd, &branch, &base, &action, &key)
	addAutoMergeCreationFlags(cmd)
	addJSONFlag(cmd)
	return cmd
}

// createAndPrintRepositoryScopedProjectTrail creates the trail, prints it, then
// switches to or names the published branch (see finishLocalTrailBranch).
// current is the branch checked out before publishing.
func createAndPrintRepositoryScopedProjectTrail(cmd *cobra.Command, request api.ProjectTrailCreateRequest, change api.ChangeCreateRequest, key, current string, checkout bool) error {
	if checkout && publishesLocalBranch(cmd, change) && change.BranchName != current {
		if err := refuseCheckoutHeldElsewhere(cmd.Context(), change.BranchName); err != nil {
			return err
		}
	}
	created, err := createRepositoryScopedProjectTrail(cmd, request, change, key)
	if err != nil {
		return err
	}
	if err := printProjectTrail(cmd, created, nil, nil); err != nil {
		return fmt.Errorf("trail #%d (%s) was created, but printing it failed: %w; do not rerun trail create", created.Number, created.ID, err)
	}
	if !publishesLocalBranch(cmd, change) {
		return nil
	}
	return finishLocalTrailBranch(cmd, created, change.BranchName, current, checkout)
}

// createUnscopedProjectTrail creates intent with no repository scope, which
// requires project management.
func createUnscopedProjectTrail(cmd *cobra.Command, request api.ProjectTrailCreateRequest, key string) error {
	target, err := resolveProjectTrailCollection(cmd)
	if err != nil {
		return err
	}
	key = projectTrailIdempotencyKey(cmd.ErrOrStderr(), key)
	var out api.ProjectTrail
	if _, err := target.Client.ProjectTrailRequest(cmd.Context(), http.MethodPost, target.BasePath, request, http.Header{"Idempotency-Key": {key}}, &out); err != nil {
		return fmt.Errorf("create project trail (retry with --idempotency-key %s and the same fields): %w", key, err)
	}
	if err := target.validateResponse(out); err != nil {
		return err
	}
	return printProjectTrail(cmd, out, nil, nil)
}

// --checkout needs a branch published from this clone; these modes leave the
// clone alone, so there is nothing local to switch to.
func validateProjectTrailCreateCheckout(cmd *cobra.Command, checkout, noBranch bool, action string) error {
	switch {
	case !checkout:
		return nil
	case noBranch:
		return errors.New("cannot combine --no-branch with --checkout")
	case trailRepoFlag(cmd) != "":
		return errors.New("cannot combine --repo with --checkout: --repo creates the trail remotely and leaves the local clone alone")
	case action == cmdCreate:
		return errors.New("cannot combine --branch-action create with --checkout: the server creates that branch, so there is nothing local to check out")
	}
	return nil
}

// unionAssignees merges --assignee and --add-assignee, keeping first-seen order.
func unionAssignees(lists ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for _, login := range list {
			if !seen[login] {
				seen[login] = true
				out = append(out, login)
			}
		}
	}
	return out
}

func addProjectTrailCreationFlags(cmd *cobra.Command, branch, base, action, key *string) {
	cmd.Flags().StringVar(branch, "branch", "", "Branch to use (defaults to the current feature branch; create derives one from the title on the base branch)")
	cmd.Flags().StringVar(base, "base", "", "Base branch the change merges into; with --branch-action create, the new branch also starts from it")
	cmd.Flags().StringVar(action, "branch-action", trailBranchActionLink, "Branch action: link existing remote work, or create a new branch")
	cmd.Flags().StringVar(key, "idempotency-key", "", "Retry key for linking a branch; with intent-only creation, requires project management")
}

func validateProjectTrailBranch(cmd *cobra.Command, branch, action string) error {
	if action != trailBranchActionLink && action != cmdCreate {
		return errors.New("--branch-action must be link or create")
	}
	if branch == "" && (cmd.Flags().Changed("base") || cmd.Flags().Changed("branch-action")) {
		return errors.New("--base and --branch-action require --branch")
	}
	return nil
}

func projectTrailIdempotencyKey(w io.Writer, key string) string {
	if key == "" {
		key = uuid.NewString()
	}
	fmt.Fprintf(w, "Idempotency key: %s\n", tuiutil.SanitizeTerminalText(key))
	return key
}

// The branch name is the Change title, so create and its link retry agree.
func projectTrailChangeRequest(status, repoID, branch, base, action string) api.ChangeCreateRequest {
	return api.ChangeCreateRequest{RepositoryID: repoID, Title: branch, BranchName: branch, Base: base, BranchAction: action, Status: status}
}

func projectTrailProjectLabel(item api.ProjectTrail) string {
	project := item.ProjectID
	if item.Project != nil && item.Project.Reference.Forge != "" && item.Project.Reference.Project != "" {
		project = item.Project.Reference.Forge + "/" + item.Project.Reference.Project
	}
	return tuiutil.SanitizeTerminalLabel(project)
}

func projectTrailPhaseLabel(item api.ProjectTrail) string {
	if strings.TrimSpace(item.Phase) == "" {
		return tuiutil.SanitizeTerminalLabel(item.Status)
	}
	return trailPhaseDisplay(tuiutil.SanitizeTerminalLabel(item.Phase))
}

func hideProjectTrailStatus(cmd *cobra.Command) {
	if err := cmd.Flags().MarkHidden(cmdStatus); err != nil {
		panic(fmt.Sprintf("hide status flag: %v", err))
	}
}
