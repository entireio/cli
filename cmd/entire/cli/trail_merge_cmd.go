package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"charm.land/huh/v2"
	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/spf13/cobra"
)

const (
	trailComparisonAvailable = "available"
	trailConflictConflicting = "conflicting"
	trailMergeUnknown        = "unknown"
	trailBypassPolicyNobody  = "nobody"

	trailActionEnabled       = "enabled"
	trailMergeOverrideDenied = "merge_gates_bypass_forbidden"

	trailGateStateDisabled = "disabled"
	trailGateFailed        = "failed"
	trailGatePending       = "pending"
	trailGateError         = "error"

	// Why the server kept a merged native trail's branch (branchKeptReason).
	trailBranchKeptNotRequested  = "not_requested"
	trailBranchKeptDisabled      = "disabled"
	trailBranchKeptBase          = "base"
	trailBranchKeptStacked       = "stacked"
	trailBranchKeptClaimed       = "claimed"
	trailBranchKeptMoved         = "moved"
	trailBranchKeptProtected     = "protected"
	trailBranchKeptDefaultBranch = "default_branch"
	trailBranchKeptFailed        = "failed"
)

type trailMergeOptions struct {
	Selector string
	Branch   string
	DryRun   bool
	Force    bool
	Yes      bool
	JSON     bool
	// DeleteBranch is --delete-branch (true) or --no-delete-branch (false);
	// nil leaves it to the repo's delete-branch-on-merge setting.
	DeleteBranch *bool
	// ReadStack enables native stack reporting, dry-run checks and bypass confirmation.
	ReadStack bool
	// PromptOut is the command's error stream: the bypass prompt renders there,
	// or on the terminal when it is redirected, never on stdout.
	PromptOut io.Writer
}

func newTrailMergeCmd(mode *trailMode) *cobra.Command {
	var opts trailMergeOptions
	var deleteBranch, noDeleteBranch bool

	cmd := &cobra.Command{
		Use:   "merge [<trail>]",
		Short: mode.help("Merge a trail's branch into its base", "Merge one of a trail's changes into its base"),
		Long: mode.help(`Merge a trail's branch into its base branch.

If <trail> (a number, id, or branch) is omitted, merges the trail for the
current branch (or --branch).`, `Merge one change of a project trail into its repository's base branch.

<trail> is a project trail number, ID, or <repo>/<number>. Without one, merges
the current branch's change. A project trail with one open change merges it, in
any repository; with several, they are listed with their review state so you
can pass one as <repo>/<number> or select it with --branch and --repo. Merging
one change never merges the trail's other changes, except the ones beneath it
in its stack.`) + `

The trail's gates (approvals, CI checks, the base branch's CI, being up to date,
and any other configured gates) are checked first. When a blocking gate fails
or is still pending, the blocking gates are listed and nothing is merged. A
trail that conflicts with its base is never merged; resolve the conflicts first.

Pass --force to merge anyway. This bypasses the blocking gates and is recorded
on the trail; the repo's bypass policy decides who may do it. You are asked to
confirm the bypass unless --yes is passed; without a terminal to prompt on (or
with --json), --force requires --yes.

Pass --dry-run to only report whether the trail can be merged; it exits
non-zero when the merge would be refused, so it can gate CI.

Merging a trail in a stack also merges every trail beneath it, into the stack's
base: all of them land, or none. The readiness report lists them on its Stack
line. Each trail beneath must be open and pass its own gates; --force bypasses
the gates of this trail only. --dry-run also checks that each trail beneath is
mergeable, but not whether its branch has commits the one above it lacks.
--delete-branch and --no-delete-branch apply to the branch of every trail merged.

After merging a native trail, the server deletes the trail's branch when the
repo's delete-branch-on-merge setting is on; your local branch is not touched.
Pass --delete-branch or --no-delete-branch to override that setting for this
merge. Before deleting the branch, the server moves any open trails based on
it onto this trail's base. It keeps the branch when one of them cannot be
moved, or for another reason the output gives. A GitHub-backed trail's
branch is left to GitHub's own auto-delete setting, so both flags are refused
there.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Selector = selectorFromArgs(args)
			// --delete-branch=false keeps the branch, while
			// --no-delete-branch=false only declines to keep it and, like the
			// other --no-* flags, leaves the repo setting in charge.
			switch flags := cmd.Flags(); {
			case flags.Changed("delete-branch"):
				opts.DeleteBranch = &deleteBranch
			case noDeleteBranch:
				keep := false
				opts.DeleteBranch = &keep
			}
			if err := ensureTrailRepoHasTarget(cmd, opts.Selector != "" || strings.TrimSpace(opts.Branch) != "", "pass a trail selector or --branch"); err != nil {
				return err
			}
			if mode.project {
				return runProjectTrailMerge(cmd, mode, opts)
			}
			return runTrailMerge(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), trailInsecureHTTP(cmd), trailRepoFlag(cmd), opts)
		},
	}

	cmd.Flags().StringVar(&opts.Branch, "branch", "", mode.help("Branch of the trail (defaults to current); cannot be combined with a trail selector", "Select a repository branch within the trail"))
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Only check whether the trail can be merged; do not merge")
	cmd.Flags().BoolVar(&opts.Force, "force", false, "Merge even when blocking gates fail (requires bypass permission)")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "Skip the confirmation prompt before --force bypasses gates")
	cmd.Flags().BoolVar(&opts.JSON, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&deleteBranch, "delete-branch", false, "Delete the branch of the trail, and of each trail merged beneath it, overriding the repo setting (native trails only)")
	cmd.Flags().BoolVar(&noDeleteBranch, "no-delete-branch", false, "Keep the branch of the trail, and of each trail merged beneath it, overriding the repo setting (native trails only)")
	cmd.MarkFlagsMutuallyExclusive("delete-branch", "no-delete-branch")

	return cmd
}

// trailMergeResultJSON is `trail merge --json`. It is written for every
// outcome once mergeability has been read, including refusals, which still
// exit non-zero.
type trailMergeResultJSON struct {
	Number int `json:"number"`
	// Change is the project trail change merged, as <repo>/<number>, in
	// Project's project trail Trail; Number is then that change's
	// repository-local number. All three are omitted for legacy trails.
	Change         string                  `json:"change,omitempty"`
	Project        string                  `json:"project,omitempty"`
	Trail          int                     `json:"trail,omitempty"`
	Branch         string                  `json:"branch"`
	Base           string                  `json:"base"`
	HeadSha        *string                 `json:"headSha"`
	Mergeable      bool                    `json:"mergeable"`
	ConflictStatus string                  `json:"conflictStatus"`
	BypassPolicy   string                  `json:"bypassPolicy"`
	Blockers       []trailMergeBlockerJSON `json:"blockers"`
	// Reasons explains a blocked trail that reports no blocking gates, the
	// same fallback the human-readable report prints.
	Reasons  []string `json:"reasons,omitempty"`
	DryRun   bool     `json:"dryRun"`
	Merged   bool     `json:"merged"`
	Bypassed bool     `json:"bypassed"`
	// WouldBypass is set by --dry-run --force when the merge would go
	// through only by bypassing the blocking gates.
	WouldBypass    bool   `json:"wouldBypass"`
	MergeCommitSha string `json:"mergeCommitSha,omitempty"`
	// DeleteBranchOnMerge is the repo's setting, not the effective choice;
	// omitted for a GitHub-backed trail and when the server does not report
	// it. BranchDeleted and BranchKeptReason are the server's report on a
	// native trail's branch after a merge; both are omitted when nothing was
	// merged and for a GitHub-backed trail.
	DeleteBranchOnMerge *bool  `json:"deleteBranchOnMerge,omitempty"`
	BranchDeleted       *bool  `json:"branchDeleted,omitempty"`
	BranchKeptReason    string `json:"branchKeptReason,omitempty"`
	// MergedTrails and MergedBase report a stack merge: the numbers merged,
	// bottom first, and the branch they landed on.
	MergedTrails []int  `json:"mergedTrails,omitempty"`
	MergedBase   string `json:"mergedBase,omitempty"`
}

type trailMergeBlockerJSON struct {
	GateKey   string `json:"gateKey"`
	GateType  string `json:"gateType"`
	Status    string `json:"status"`
	Rationale string `json:"rationale,omitempty"`
	URL       string `json:"url,omitempty"`
}

func newTrailMergeResultJSON(t *api.TrailResource, ref trailChangeRef, m *api.TrailMergeabilityResponse, gates []api.TrailGate, dryRun bool) *trailMergeResultJSON {
	out := &trailMergeResultJSON{
		Number: t.Number, Change: ref.Change, Project: ref.Project, Trail: ref.Trail, Branch: t.Branch, Base: t.Base, HeadSha: m.HeadSHA,
		Mergeable: m.Mergeable, ConflictStatus: m.ConflictStatus, BypassPolicy: m.BypassPolicy,
		Blockers: make([]trailMergeBlockerJSON, 0, len(gates)), DryRun: dryRun,
		DeleteBranchOnMerge: m.DeleteBranchOnMerge,
	}
	for _, g := range gates {
		b := trailMergeBlockerJSON{GateKey: g.GateKey, GateType: g.GateType, Status: g.Status, URL: trailGateWebURL(g)}
		if g.Rationale != nil {
			b.Rationale = strings.TrimSpace(*g.Rationale)
		}
		out.Blockers = append(out.Blockers, b)
	}
	if !m.Mergeable && len(gates) == 0 {
		out.Reasons = describeMergeabilityBlockers(ref, m)
	}
	return out
}

func runTrailMerge(ctx context.Context, out, errW io.Writer, insecureHTTP bool, repoOverride string, opts trailMergeOptions) error {
	if opts.Selector != "" && strings.TrimSpace(opts.Branch) != "" {
		return errors.New("pass a trail selector or --branch, not both")
	}
	// With --json the human-readable report is dropped and stdout carries
	// only the JSON result.
	w := out
	if opts.JSON {
		w = io.Discard
	}
	opts.PromptOut = errW
	return runAuthenticatedTrailAPI(ctx, errW, insecureHTTP, repoOverride, func(ctx context.Context, client *api.Client, repoID string) error {
		forge, owner, repoName, err := resolveTrailRepoOrRemote(ctx, repoOverride)
		if err != nil {
			return err
		}
		// The server ignores the choice for a GitHub-backed trail, so merging
		// anyway could do the opposite of what the flag asked.
		if opts.DeleteBranch != nil && forge == gitremote.ForgeGitHub {
			return errTrailMergeDeleteBranchGitHub
		}
		opts.ReadStack = forge != gitremote.ForgeGitHub
		basePath, err := trailRepoBasePath(repoID)
		if err != nil {
			return err
		}
		found, err := resolveNumberedTrailAtPath(ctx, client, basePath, forge, owner, repoName, opts.Selector, opts.Branch)
		if err != nil {
			return err
		}
		ref := legacyTrailChangeRef(found.Number)
		return mergeResolvedTrail(ctx, out, w, client, repoID, found, ref, opts)
	})
}

// runProjectTrailMerge merges the one change a project trail selector resolves
// to, through that change's repository, which need not be this clone's.
func runProjectTrailMerge(cmd *cobra.Command, mode *trailMode, opts trailMergeOptions) error {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	if opts.JSON {
		w = io.Discard
	}
	selected, err := mode.workingContext(cmd, opts.Selector, opts.Branch, false)
	if err != nil {
		return err
	}
	if opts.DeleteBranch != nil && selected.Host == gitremote.ForgeGitHub {
		return errTrailMergeDeleteBranchGitHub
	}
	opts.ReadStack = selected.Host != gitremote.ForgeGitHub
	opts.PromptOut = cmd.ErrOrStderr()
	if selected.Work.Number <= 0 {
		return errors.New("the selected change has no number yet")
	}
	ref := projectTrailChangeRef(selected.Repo, selected.Work.Number, selected.Parent.Number, selected.Target.Host+"/"+selected.Target.Project)
	return mergeResolvedTrail(ctx, cmd.OutOrStdout(), w, selected.Client, selected.RepoID, &selected.Work, ref, opts)
}

var errTrailMergeDeleteBranchGitHub = errors.New("--delete-branch and --no-delete-branch apply to native trails only; GitHub's own auto-delete setting decides for a GitHub-backed trail")

// trailChangeRef names the trail or change a command acts on (merge, close,
// auto-merge), in messages and in the commands hints suggest. A legacy trail
// is its repository number. A project trail change is <repo>/<number> plus
// its project: a bare number there means a project trail, and a change
// selector without --project resolves in origin's owner, which a fork or
// another project's clone does not share.
type trailChangeRef struct {
	Label string // "trail #7", "change widget/7 of trail #42"
	Args  string // what follows `entire trail <verb>` in hints: "7", "widget/7 --project gh/acme"
	// Details is the command that explains a block, or "" when the merge
	// output's own readiness report is all there is (project changes).
	Details string
	// For --json; empty for legacy trails.
	Change  string // <repo>/<number>
	Project string // <forge>/<project>
	Trail   int    // the project trail number
}

func legacyTrailChangeRef(number int) trailChangeRef {
	n := strconv.Itoa(number)
	return trailChangeRef{Label: "trail #" + n, Args: n, Details: "entire trail show " + n}
}

func projectTrailChangeRef(repo string, number, parent int, project string) trailChangeRef {
	change := repo + "/" + strconv.Itoa(number)
	return trailChangeRef{
		Label:   fmt.Sprintf("change %s of trail #%d", change, parent),
		Args:    change + " --project " + shellArg(project),
		Change:  change,
		Project: project,
		Trail:   parent,
	}
}

// Title is Label for the start of a sentence.
func (r trailChangeRef) Title() string {
	if r.Label == "" {
		return r.Label
	}
	return strings.ToUpper(r.Label[:1]) + r.Label[1:]
}

// mergeResolvedTrail reads mergeability and merges, once the trail (or the
// project trail change) and its repository are known.
func mergeResolvedTrail(ctx context.Context, out, w io.Writer, client *api.Client, repoID string, found *api.TrailResource, ref trailChangeRef, opts trailMergeOptions) error {
	// repo_id-addressed for every forge: the name-addressed routes were retired.
	mergePath, err := trailRepoIDNumberPath(repoID, found.Number)
	if err != nil {
		return err
	}
	m, actions, err := fetchTrailMergeDetail(ctx, client, mergePath)
	if err != nil {
		return err
	}
	stackPlan := ""
	var beneath trailMergeBeneath
	if opts.ReadStack {
		beneath = fetchTrailMergeBeneath(ctx, client, mergePath)
		// An interrupt during the read is not an unreadable stack.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("read trail stack: %w", err)
		}
		stackPlan = beneath.plan(ref)
	}
	printTrailMergeReadiness(w, found, ref, m, trailMergeBranchPlan(m.DeleteBranchOnMerge, opts.DeleteBranch, found.Base), stackPlan)

	gates := trailMergeBlockingGates(m)
	result := newTrailMergeResultJSON(found, ref, m, gates, opts.DryRun)
	checkBeneath := func() error {
		err := checkTrailsBeneath(ctx, client, repoID, ref, beneath)
		if err != nil {
			result.Mergeable = false
			result.Reasons = append(result.Reasons, err.Error())
		}
		return err
	}
	err = trailMergeAfterRead(ctx, w, client, mergePath, found, ref, m, trailBypassVerdictFor(m, actions), gates, opts, stackPlan, checkBeneath, result)
	return finishTrailJSONResult(out, opts.JSON, result, err)
}

// checkTrailsBeneath fails a dry run when a trail the merge would take cannot be
// merged, or when the stack is unknown. The merge itself leaves this to the server.
func checkTrailsBeneath(ctx context.Context, client *api.Client, repoID string, ref trailChangeRef, beneath trailMergeBeneath) error {
	if beneath.unavailable {
		return fmt.Errorf("cannot tell whether %s can be merged: its stack could not be read, and any trails beneath it merge too", ref.Label)
	}
	for _, n := range beneath.numbers {
		path, err := trailRepoIDNumberPath(repoID, n)
		if err != nil {
			return err
		}
		m, _, err := fetchTrailMergeDetail(ctx, client, path)
		if err != nil {
			return fmt.Errorf("check %s beneath %s: %w", ref.member(n), ref.Label, err)
		}
		if !m.Mergeable {
			// Without Details: that command explains the picked trail, not this one.
			beneathRef := ref
			beneathRef.Details = ""
			return fmt.Errorf("cannot merge %s with its stack: %s beneath it blocks the merge: %s", ref.Label, ref.member(n),
				strings.Join(describeTrailMergeBlockers(beneathRef, m, trailMergeBlockingGates(m)), "; "))
		}
	}
	return nil
}

// trailMergeBeneath is the trails a stack merge lands with the merged one, bottom
// first, and the branch they all land on.
type trailMergeBeneath struct {
	numbers     []int
	base        string
	unavailable bool
}

// fetchTrailMergeBeneath reads the trails beneath the one at trailPath.
// An unavailable stack still leaves the server to decide what the merge takes.
func fetchTrailMergeBeneath(ctx context.Context, client *api.Client, trailPath string) (beneath trailMergeBeneath) {
	stack, ok := readTrailStack(ctx, client, trailPath)
	if !ok {
		return trailMergeBeneath{unavailable: true}
	}
	if stack == nil {
		return beneath
	}
	beneath.base = looseJSONLabel(stack.Base)
	for _, raw := range stack.PullRequests {
		var member trailStackPullRequest
		if decodeTrailReadItem(raw, &member) != nil {
			return trailMergeBeneath{unavailable: true}
		}
		if member.Current {
			return beneath
		}
		if member.TrailNumber == nil {
			return trailMergeBeneath{unavailable: true}
		}
		beneath.numbers = append(beneath.numbers, *member.TrailNumber)
	}
	return trailMergeBeneath{unavailable: true}
}

// readTrailStack reads the stack of the trail at trailPath. It returns nil and
// true for a trail in no stack, and false when the stack could not be read.
func readTrailStack(ctx context.Context, client *api.Client, trailPath string) (*trailStack, bool) {
	resp, err := client.Get(ctx, trailPath+"/stack")
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	var out trailStackResponse
	if checkTrailResponse(resp) != nil || api.DecodeJSON(resp, &out) != nil {
		return nil, false
	}
	return out.Stack, out.Stack != nil || !out.Unavailable
}

// members names stack members in this ref's own terms: "#5" beside a
// repository trail, "widget/5" beside a project change, whose "#" numbers
// are project trails.
func (r trailChangeRef) members(numbers []int) string {
	repo, _, isChange := strings.Cut(r.Change, "/")
	labels := make([]string, len(numbers))
	for i, n := range numbers {
		labels[i] = "#" + strconv.Itoa(n)
		if isChange {
			labels[i] = tuiutil.SanitizeDisplayText(repo) + "/" + strconv.Itoa(n)
		}
	}
	return strings.Join(labels, ", ")
}

// member names one stack member as a noun: "trail #5", or "change widget/5"
// beside a project change.
func (r trailChangeRef) member(number int) string {
	if r.Change != "" {
		return "change " + r.members([]int{number})
	}
	return "trail " + r.members([]int{number})
}

// plan is the readiness line saying what else the merge lands, or "" when
// nothing does.
func (b trailMergeBeneath) plan(ref trailChangeRef) string {
	if b.unavailable {
		return "could not be read; any trails beneath this one merge too"
	}
	if len(b.numbers) == 0 {
		return ""
	}
	plan := "also merges " + ref.members(b.numbers) + " beneath it"
	if base := tuiutil.SanitizeDisplayText(b.base); base != "" {
		plan += ", all into " + base
	}
	return plan
}

// finishTrailJSONResult writes result as the --json output, whatever err says, and
// returns err. Shared with `trail close`, whose result has its own shape.
func finishTrailJSONResult(out io.Writer, jsonOut bool, result any, err error) error {
	if !jsonOut {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if encErr := enc.Encode(result); encErr != nil {
		return errors.Join(err, encErr)
	}
	return err
}

// trailMergeAfterRead decides and performs the merge once mergeability is in
// hand, recording the outcome on result for --json.
func trailMergeAfterRead(ctx context.Context, w io.Writer, client *api.Client, mergePath string, found *api.TrailResource, ref trailChangeRef,
	m *api.TrailMergeabilityResponse, v trailBypassVerdict, gates []api.TrailGate, opts trailMergeOptions, stackPlan string, checkBeneath func() error, result *trailMergeResultJSON,
) error {
	bypassable := len(gates)
	if !m.Mergeable {
		fmt.Fprintln(w, "Blocked by:")
		for _, b := range describeTrailMergeBlockers(ref, m, gates) {
			fmt.Fprintf(w, "  - %s\n", b)
		}
	}
	// Checked before --force and --dry-run: a conflict is not a gate, so
	// no bypass can get past it and no hint may suggest one.
	if m.ConflictStatus == trailConflictConflicting {
		return trailMergeConflictError(found, ref)
	}
	bypass := !m.Mergeable
	if bypass {
		if !opts.Force || bypassable == 0 {
			return withAutoMergeHint(trailMergeBlockedError(ref, v, gates), found, ref, gates)
		}
		if !v.allowed {
			return fmt.Errorf("cannot merge %s with --force: %s", ref.Label, v.denial)
		}
		if trailMergeHead(m) == "" {
			return fmt.Errorf("cannot merge %s with --force: the server did not report its head commit, so the bypass cannot be pinned to the commit whose gates were checked", ref.Label)
		}
	}
	// The setting is null when readiness is unavailable and absent from a
	// server that predates it, which would reject deleteBranch as an unknown
	// field. Checked after the trail's own blockers, which say more.
	if opts.DeleteBranch != nil && m.DeleteBranchOnMerge == nil {
		return fmt.Errorf("cannot merge %s: the server did not report the repo's delete-branch-on-merge setting, so it may not support --delete-branch or --no-delete-branch; rerun without them", ref.Label)
	}

	if !opts.DryRun && bypass {
		proceed, err := confirmTrailMergeBypass(ctx, w, opts.PromptOut, found, ref, gates, stackPlan, opts.Yes, !opts.JSON && trailMergeCanPrompt())
		if err != nil || !proceed {
			return err
		}
		// The prompt can stay open indefinitely, and gates (approvals, base
		// CI) can change without the head moving, so re-read before bypassing.
		if !opts.Yes {
			if err := recheckTrailMergeBypass(ctx, client, mergePath, ref, m, gates); err != nil {
				return err
			}
			if err := recheckTrailMergeStack(ctx, client, mergePath, ref, opts.ReadStack, stackPlan); err != nil {
				return err
			}
		}
	}

	if opts.DryRun {
		// After this trail's own blockers, which the caller must see first.
		if err := checkBeneath(); err != nil {
			return err
		}
		switch {
		case bypass && v.confirmed:
			result.WouldBypass = true
			fmt.Fprintf(w, "%s is blocked; --force would bypass %d blocking %s (dry run; no merge performed).\n",
				ref.Title(), bypassable, pluralize("gate", bypassable))
		case bypass:
			result.WouldBypass = true
			fmt.Fprintf(w, "%s is blocked; --force would bypass %d blocking %s, subject to the repo's bypass policy (%s) (dry run; no merge performed).\n",
				ref.Title(), bypassable, pluralize("gate", bypassable), trailBypassPolicyDisplay(m.BypassPolicy))
		default:
			fmt.Fprintf(w, "%s is mergeable (dry run; no merge performed).\n", ref.Title())
		}
		return nil
	}

	// A trail that was mergeable when read merges without bypass, so a gate
	// failing in between is refused rather than bypassed unseen. A bypass is
	// pinned to the head only: the server takes no gate set, so a gate that
	// changes on the same head after the recheck is bypassed too.
	req := api.TrailMergeRequest{Bypass: bypass, ExpectedHeadSha: trailMergeHead(m), DeleteBranch: opts.DeleteBranch}
	res, err := postTrailMerge(ctx, client, mergePath, ref, req, v, m.BypassPolicy)
	if err != nil {
		return err
	}
	recordTrailMergeResult(w, found, ref, res, result, bypass, bypassable)
	return nil
}

func recordTrailMergeResult(w io.Writer, found *api.TrailResource, ref trailChangeRef, res *api.TrailMergeResponse, result *trailMergeResultJSON, bypass bool, bypassable int) {
	result.Merged, result.Bypassed, result.MergeCommitSha = true, bypass, res.MergeCommitSha
	// The server reports an outcome only for a native trail: deleted, or kept
	// with a reason.
	if res.BranchDeleted || res.BranchKeptReason != "" {
		result.BranchDeleted, result.BranchKeptReason = &res.BranchDeleted, res.BranchKeptReason
	}

	// The server sends no SHA both for a fast-forward and when the base
	// already had the head, and does not say which.
	commit := "no merge commit"
	if sha := tuiutil.SanitizeDisplayText(strings.TrimSpace(res.MergeCommitSha)); sha != "" {
		commit = sha
	}
	result.MergedTrails, result.MergedBase = res.MergedTrails, res.MergedBase
	base := tuiutil.SanitizeDisplayText(strings.TrimSpace(res.MergedBase))
	if base == "" {
		base = tuiutil.SanitizeDisplayText(strings.TrimSpace(found.Base))
	}
	merged := ref.Label
	if beneath := len(res.MergedTrails) - 1; beneath > 0 {
		merged = fmt.Sprintf("%s and the %d beneath it in the stack (%s)", ref.Label, beneath, ref.members(res.MergedTrails[:beneath]))
	}
	if base == "" {
		base = "its base"
	}
	if bypass {
		fmt.Fprintf(w, "Merged %s into %s (%s), bypassing %d blocking %s\n",
			merged, base, commit, bypassable, pluralize("gate", bypassable))
	} else {
		fmt.Fprintf(w, "Merged %s into %s (%s)\n", merged, base, commit)
	}
	if line := trailMergeBranchOutcome(found.Branch, res); line != "" {
		fmt.Fprintln(w, line)
	}
}

// trailMergeBranchPlan returns what the merge will do with the trail's branch,
// given the repo setting and the flag override, or "" when the server reports
// no setting (a GitHub-backed trail, or the setting is unknown). A delete
// also moves the open trails based on the branch onto base; the readiness
// read does not say whether there are any. The server can still keep a branch
// it was asked to delete; trailMergeBranchOutcome says why.
func trailMergeBranchPlan(repoDefault, override *bool, base string) string {
	if repoDefault == nil {
		return ""
	}
	del, source := *repoDefault, "repo default"
	if override != nil {
		del, source = *override, "requested"
	}
	if !del {
		return "keep after merge (" + source + ")"
	}
	if base = tuiutil.SanitizeDisplayText(strings.TrimSpace(base)); base == "" {
		base = "this trail's base"
	}
	return "delete after merge (" + source + "); open trails based on it move to " + base
}

// trailMergeBranchOutcome returns the line saying what the merge did with the
// trail's branch, or "" when the server reports nothing (a GitHub-backed
// trail).
func trailMergeBranchOutcome(branch string, res *api.TrailMergeResponse) string {
	subject := "the trail's branch"
	if branch = tuiutil.SanitizeDisplayText(strings.TrimSpace(branch)); branch != "" {
		subject = "branch " + branch
	}
	if res.BranchDeleted {
		return "Deleted " + subject
	}
	var why string
	switch reason := strings.TrimSpace(res.BranchKeptReason); reason {
	case "":
		return ""
	case trailBranchKeptNotRequested:
		why = "the merge was asked to keep it"
	case trailBranchKeptDisabled:
		why = "the repo's delete-branch-on-merge setting is off"
	case trailBranchKeptBase:
		why = "it is the trail's base"
	case trailBranchKeptStacked:
		why = "an open trail based on it could not be moved"
	case trailBranchKeptClaimed:
		why = "another trail claims its name"
	case trailBranchKeptMoved:
		why = "it no longer points at the merged commit"
	case trailBranchKeptProtected:
		why = "it is protected"
	case trailBranchKeptDefaultBranch:
		why = "it is the repo's default branch"
	case trailBranchKeptFailed:
		why = "deleting it, or moving the trails based on it, failed"
	default:
		why = tuiutil.SanitizeDisplayText(reason)
	}
	return "Kept " + subject + ": " + why
}

// Seams for tests: whether a terminal can be prompted, and the prompt itself.
var (
	trailMergeCanPrompt    = interactive.CanPromptInteractively
	trailMergeBypassPrompt = promptTrailMergeBypass
)

// confirmTrailMergeBypass decides whether a --force bypass should proceed,
// mirroring confirmTrailDeletion: --yes proceeds silently; otherwise it needs
// an interactive terminal, and without one it refuses rather than bypassing
// unprompted. A declined or aborted prompt is a clean cancel; a cancelled
// context is an interruption, returned as an error wrapping ctx.Err().
func confirmTrailMergeBypass(ctx context.Context, w, promptOut io.Writer, t *api.TrailResource, ref trailChangeRef, gates []api.TrailGate, stackPlan string, yes, canPrompt bool) (bool, error) {
	if yes {
		return true, nil
	}
	n := len(gates)
	if !canPrompt {
		return false, fmt.Errorf("refusing to bypass %d blocking %s on %s without confirmation; pass --yes", n, pluralize("gate", n), ref.Label)
	}
	// huh opens the TTY during form startup regardless of context state.
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("trail merge confirmation cancelled: %w", err)
	}
	base := tuiutil.SanitizeDisplayText(strings.TrimSpace(t.Base))
	if base == "" {
		base = "its base"
	}
	// The gates go in the title, not a description: accessible mode renders
	// only a field's title and options.
	lines := make([]string, 0, n+3)
	if stackPlan == "" {
		lines = append(lines, fmt.Sprintf("Bypass %d blocking %s and merge %s into %s?", n, pluralize("gate", n), ref.Label, base))
	} else {
		// The stack lands on its own base, which need not be this trail's.
		lines = append(lines,
			fmt.Sprintf("Bypass %d blocking %s and merge %s?", n, pluralize("gate", n), ref.Label),
			"Stack: "+stackPlan)
	}
	lines = append(lines, "The bypass is recorded on the trail. Gates bypassed:")
	for _, g := range gates {
		lines = append(lines, "  - "+describeGateFailure(g))
	}
	confirmed, err := trailMergeBypassPrompt(ctx, promptOut, strings.Join(lines, "\n"))
	if err != nil {
		return false, err
	}
	if !confirmed {
		fmt.Fprintln(w, "Trail merge cancelled.")
		return false, nil
	}
	return true, nil
}

func promptTrailMergeBypass(ctx context.Context, errOut io.Writer, title string) (bool, error) {
	return promptTrailConfirm(ctx, errOut, "trail merge", title)
}

// promptTrailConfirm asks a yes/no question titled title; action ("trail
// merge") names the command in its errors. It renders on errOut when that is a
// terminal and otherwise on the controlling terminal, so the question stays
// visible when stdout or stderr is redirected.
func promptTrailConfirm(ctx context.Context, errOut io.Writer, action, title string) (bool, error) {
	confirmed := false
	form := NewAccessibleForm(
		huh.NewGroup(huh.NewConfirm().Title(title).Value(&confirmed)),
	)
	_, err := runPromptFormOn(ctx, errOut, form, nil)
	// Before inspecting err: a cancelled context surfaces as a form error too,
	// and it is an interruption, not an answer.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("%s confirmation cancelled: %w", action, ctxErr)
	}
	if err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			return false, nil
		}
		return false, fmt.Errorf("%s prompt: %w", action, err)
	}
	return confirmed, nil
}

// recheckTrailMergeBypass refuses the bypass when the blocking gates or head
// differ from what the user confirmed.
func recheckTrailMergeBypass(ctx context.Context, client *api.Client, mergePath string, ref trailChangeRef,
	confirmed *api.TrailMergeabilityResponse, confirmedGates []api.TrailGate,
) error {
	now, _, err := fetchTrailMergeDetail(ctx, client, mergePath)
	if err != nil {
		return err
	}
	if trailMergeHead(now) == trailMergeHead(confirmed) && !now.Mergeable &&
		trailGateFingerprint(trailMergeBlockingGates(now)) == trailGateFingerprint(confirmedGates) {
		return nil
	}
	return fmt.Errorf("%s changed while you were confirming the bypass; nothing was merged\nhint: rerun 'entire trail merge %s --force' to review the current gates", ref.Label, ref.Args)
}

// recheckTrailMergeStack refuses the merge when the stack the prompt named has
// changed while the prompt was open.
func recheckTrailMergeStack(ctx context.Context, client *api.Client, mergePath string, ref trailChangeRef, stack bool, confirmedPlan string) error {
	if !stack {
		return nil
	}
	beneath := fetchTrailMergeBeneath(ctx, client, mergePath)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("read trail stack: %w", err)
	}
	if beneath.plan(ref) == confirmedPlan {
		return nil
	}
	return fmt.Errorf("the stack of %s changed while you were confirming the bypass; nothing was merged\nhint: rerun 'entire trail merge %s --force' to review the current stack", ref.Label, ref.Args)
}

// trailGateFingerprint identifies a set of blocking gates by key and status.
func trailGateFingerprint(gates []api.TrailGate) string {
	parts := make([]string, 0, len(gates))
	for _, g := range gates {
		parts = append(parts, g.GateKey+"="+g.Status)
	}
	slices.Sort(parts)
	return strings.Join(parts, "\x00")
}

func trailMergeHead(m *api.TrailMergeabilityResponse) string {
	if m.HeadSHA == nil {
		return ""
	}
	return strings.TrimSpace(*m.HeadSHA)
}

// trailBypassVerdict is whether this caller may bypass the trail's gates.
// confirmed means the server said so for this caller; otherwise only the
// repo policy was known and the server decides at merge time. denial is the
// reason, when not allowed, phrased to follow "cannot ...: ".
type trailBypassVerdict struct {
	allowed   bool
	confirmed bool
	denial    string
}

// trailBypassVerdictFor reads the caller's merge_with_bypass action, falling
// back to the repo policy when the server sends none.
func trailBypassVerdictFor(m *api.TrailMergeabilityResponse, actions *api.TrailActions) trailBypassVerdict {
	policy := trailBypassPolicyDisplay(m.BypassPolicy)
	if strings.TrimSpace(m.BypassPolicy) == trailBypassPolicyNobody {
		return trailBypassVerdict{denial: fmt.Sprintf("this repo's bypass policy (%s) does not allow bypassing gates", policy)}
	}
	// A mergeable trail reports bypass_not_required, which says nothing about
	// the caller; nothing is bypassed then anyway.
	if actions == nil || strings.TrimSpace(actions.MergeWithBypass.State) == "" || m.Mergeable {
		return trailBypassVerdict{allowed: true}
	}
	a := actions.MergeWithBypass
	if strings.TrimSpace(a.State) == trailActionEnabled {
		return trailBypassVerdict{allowed: true, confirmed: true}
	}
	reason := ""
	if a.Reason != nil {
		reason = tuiutil.SanitizeDisplayText(strings.TrimSpace(*a.Reason))
	}
	if reason == trailMergeOverrideDenied {
		return trailBypassVerdict{denial: fmt.Sprintf("this repo's bypass policy (%s) does not allow you to bypass gates", policy)}
	}
	if reason == "" {
		reason = tuiutil.SanitizeDisplayText(strings.TrimSpace(a.State))
	}
	return trailBypassVerdict{denial: fmt.Sprintf("the server reports that bypassing gates is not available for this trail (%s)", reason)}
}

func trailBypassPolicyDisplay(policy string) string {
	policy = tuiutil.SanitizeDisplayText(strings.TrimSpace(policy))
	if policy == "" {
		return trailMergeUnknown
	}
	return policy
}

func trailMergeConflictError(t *api.TrailResource, ref trailChangeRef) error {
	base := tuiutil.SanitizeDisplayText(strings.TrimSpace(t.Base))
	if base == "" {
		base = "its base branch"
	} else {
		base = "its base branch " + base
	}
	return fmt.Errorf("%s conflicts with %s; resolve the conflicts and push before merging (--force cannot bypass a merge conflict)", ref.Label, base)
}

// fetchTrailMergeDetail reads the trail detail for its mergeability snapshot
// and the caller's merge actions (nil when the server sends none).
func fetchTrailMergeDetail(ctx context.Context, client *api.Client, trailPath string) (*api.TrailMergeabilityResponse, *api.TrailActions, error) {
	resp, err := client.Get(ctx, trailPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to check mergeability: %w", err)
	}
	defer resp.Body.Close()
	if err := checkTrailResponse(resp); err != nil {
		return nil, nil, err
	}
	var d api.TrailMergeDetail
	if err := api.DecodeJSON(resp, &d); err != nil {
		return nil, nil, fmt.Errorf("failed to decode trail detail: %w", err)
	}
	if d.Mergeability == nil {
		return nil, nil, errors.New("the server did not report the trail's mergeability; try again shortly")
	}
	return d.Mergeability, d.Actions, nil
}

func postTrailMerge(ctx context.Context, client *api.Client, trailPath string, ref trailChangeRef, req api.TrailMergeRequest, v trailBypassVerdict, bypassPolicy string) (*api.TrailMergeResponse, error) {
	resp, err := client.Post(ctx, trailPath+"/merge", req)
	if err != nil {
		return nil, fmt.Errorf("failed to merge trail: %w", err)
	}
	defer resp.Body.Close()
	// Not checkTrailResponse: it would report a bypass denial (403) as an expired login.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		checkErr := api.CheckResponse(resp)
		var httpErr *api.HTTPError
		if errors.As(checkErr, &httpErr) {
			if mapped := trailMergeRefusal(httpErr, ref, v, bypassPolicy); mapped != nil {
				return nil, mapped
			}
			switch resp.StatusCode {
			case http.StatusUnauthorized:
				return nil, fmt.Errorf("%w (run 'entire login' to re-authenticate)", checkErr)
			case http.StatusForbidden:
				// On merge a 403 is a missing permission, not an expired login.
				return nil, fmt.Errorf("%w (you may not have permission to merge trails in this repo)", checkErr)
			}
		}
		return nil, fmt.Errorf("trail API: %w", checkErr)
	}
	var res api.TrailMergeResponse
	if err := api.DecodeJSON(resp, &res); err != nil {
		return nil, fmt.Errorf("failed to decode merge response: %w", err)
	}
	if !res.OK {
		return nil, fmt.Errorf("trail API did not confirm merge of %s", ref.Label)
	}
	return &res, nil
}

func trailMergeRefusal(e *api.HTTPError, ref trailChangeRef, v trailBypassVerdict, bypassPolicy string) error {
	code := strings.TrimSpace(e.Code)
	if code == "" {
		code = strings.TrimSpace(e.Message)
	}
	// The server names a trail beneath that caused the refusal. Only then do its
	// words replace this trail's own hints, which could not explain it.
	if e.BlockingTrail > 0 {
		reason := tuiutil.SanitizeDisplayText(e.Message)
		if detail := tuiutil.SanitizeDisplayText(e.Detail); detail != "" {
			reason = fmt.Sprintf("%s (%s)", detail, reason)
		}
		return fmt.Errorf("cannot merge %s with its stack: %s beneath it blocks the merge: %s", ref.Label, ref.member(e.BlockingTrail), reason)
	}
	forceHint := ""
	if v.allowed {
		forceHint = fmt.Sprintf(", or rerun 'entire trail merge %s --force' to bypass", ref.Args)
	}
	switch {
	case e.StatusCode == http.StatusForbidden && code == trailMergeOverrideDenied:
		return fmt.Errorf("cannot merge %s with --force: this repo's bypass policy (%s) does not allow you to bypass failing gates", ref.Label, trailBypassPolicyDisplay(bypassPolicy))
	case e.StatusCode == http.StatusUnprocessableEntity && code == "merge_gates_failed":
		return fmt.Errorf("%s is not mergeable: a blocking gate failed when the merge was attempted\nhint: run 'entire trail merge %s --dry-run' to see why%s", ref.Label, ref.Args, forceHint)
	case e.StatusCode == http.StatusUnprocessableEntity && code == "merge_gates_pending":
		return fmt.Errorf("%s is not mergeable yet: a blocking gate is still pending\nhint: wait for it to finish%s", ref.Label, forceHint)
	case e.StatusCode == http.StatusConflict && strings.HasPrefix(code, "merge_head_mismatch"):
		return fmt.Errorf("%s changed while it was being merged (%s)\nhint: rerun 'entire trail merge %s' to merge the new head", ref.Label, tuiutil.SanitizeDisplayText(code), ref.Args)
	case e.StatusCode == http.StatusConflict && code == "merge_in_progress":
		return fmt.Errorf("%s is already being merged; try again shortly", ref.Label)
	}
	return nil
}

// trailMergeBlockedError explains why the merge stopped. It says "pending"
// rather than "failing" when nothing has failed, and suggests --force only
// when there are gates to bypass and this caller may bypass them.
func trailMergeBlockedError(ref trailChangeRef, v trailBypassVerdict, gates []api.TrailGate) error {
	if len(gates) == 0 {
		if ref.Details == "" {
			return fmt.Errorf("%s is not mergeable", ref.Label)
		}
		return fmt.Errorf("%s is not mergeable\nhint: run '%s' for details", ref.Label, ref.Details)
	}
	pending := 0
	for _, g := range gates {
		if g.Status == trailGatePending {
			pending++
		}
	}
	failing := len(gates) - pending
	var msg string
	switch {
	case failing == 0:
		msg = fmt.Sprintf("%s is not mergeable yet: %d blocking %s pending", ref.Label, pending, pluralize("gate", pending))
	case pending == 0:
		msg = fmt.Sprintf("%s is not mergeable: %d blocking %s failing", ref.Label, failing, pluralize("gate", failing))
	default:
		msg = fmt.Sprintf("%s is not mergeable: %d blocking %s failing, %d pending", ref.Label, failing, pluralize("gate", failing), pending)
	}
	wait := ""
	if failing == 0 {
		wait = "wait for the pending gates to finish"
	}
	switch {
	case !v.allowed && wait != "":
		return fmt.Errorf("%s\nhint: %s; %s", msg, wait, v.denial)
	case !v.allowed:
		return fmt.Errorf("%s\nhint: %s", msg, v.denial)
	case wait != "":
		return fmt.Errorf("%s\nhint: %s, or rerun 'entire trail merge %s --force' to bypass them", msg, wait, ref.Args)
	default:
		return fmt.Errorf("%s\nhint: rerun 'entire trail merge %s --force' to merge anyway, bypassing the blocking gates", msg, ref.Args)
	}
}

// printTrailMergeReadiness renders the mergeability read with the same view
// `trail show` uses, plus how far the branch is behind its base and, when
// known, what the merge will do with the branch.
func printTrailMergeReadiness(w io.Writer, t *api.TrailResource, ref trailChangeRef, m *api.TrailMergeabilityResponse, branchPlan, stackPlan string) {
	styles := newStatusStyles(w)
	label := func(s string) string { return styles.render(styles.yellow, s) }
	fmt.Fprintf(w, "%s\n", styles.render(styles.yellow, fmt.Sprintf("%s (%s → %s)", ref.Title(),
		tuiutil.SanitizeDisplayText(t.Branch), tuiutil.SanitizeDisplayText(t.Base))))
	printTrailMergeability(w, styles, label, &m.TrailMergeability)
	if m.ComparisonStatus == trailComparisonAvailable && m.BehindBy > 0 {
		fmt.Fprintf(w, "  %s%d %s behind its base\n", label("Behind:     "), m.BehindBy, pluralize("commit", m.BehindBy))
	}
	if stackPlan != "" {
		fmt.Fprintf(w, "  %s%s\n", label("Stack:      "), stackPlan)
	}
	if branchPlan != "" {
		fmt.Fprintf(w, "  %s%s\n", label("Branch:     "), branchPlan)
	}
	if line := autoMergeShowLine(t.AutoMerge.Project()); line != "" {
		fmt.Fprintf(w, "  %s%s\n", label("Auto-merge: "), line)
	}
}

// trailMergeBlockingGates returns the gates that block the merge, mirroring
// the server's rollup: blocking, enabled, and failed, pending, or errored.
// They come from the mergeability read itself, which is evaluated for the
// current head (the /gates route only reports persisted results).
func trailMergeBlockingGates(m *api.TrailMergeabilityResponse) []api.TrailGate {
	var out []api.TrailGate
	for _, g := range m.Gates {
		if !g.Blocking || g.State == trailGateStateDisabled {
			continue
		}
		switch g.Status {
		case trailGateFailed, trailGatePending, trailGateError:
			out = append(out, g)
		}
	}
	return out
}

func describeTrailMergeBlockers(ref trailChangeRef, m *api.TrailMergeabilityResponse, gates []api.TrailGate) []string {
	blockers := make([]string, 0, len(gates)+1)
	for _, g := range gates {
		blockers = append(blockers, describeGateFailure(g))
	}
	if len(gates) == 0 {
		blockers = append(blockers, describeMergeabilityBlockers(ref, m)...)
	}
	if m.ConflictStatus == trailConflictConflicting {
		blockers = append(blockers, "branch conflicts with its base; resolve the conflicts first (--force cannot bypass this)")
	}
	if len(blockers) == 0 {
		blockers = append(blockers, "the trail is not in a mergeable state")
	}
	return blockers
}

func describeGateFailure(g api.TrailGate) string {
	name := strings.TrimSpace(g.GateKey)
	if name == "" {
		name = strings.TrimSpace(g.GateType)
	}
	reason := ""
	if g.Rationale != nil {
		reason = strings.TrimSpace(*g.Rationale)
	}
	if reason == "" {
		reason = strings.TrimSpace(g.Status)
	}
	line := name + ": " + reason
	if u := trailGateWebURL(g); u != "" {
		line += " (" + u + ")"
	}
	return tuiutil.SanitizeDisplayText(line)
}

// trailGateWebURL is the link a gate's value carries (e.g. the base branch's
// CI build), or "".
func trailGateWebURL(g api.TrailGate) string {
	var value struct {
		WebURL string `json:"web_url"`
	}
	if len(g.Value) == 0 || json.Unmarshal(g.Value, &value) != nil {
		return ""
	}
	return strings.TrimSpace(value.WebURL)
}

// describeMergeabilityBlockers explains a blocked trail that reports no
// blocking gates, from the CI runs and branch comparison in the same read.
func describeMergeabilityBlockers(ref trailChangeRef, m *api.TrailMergeabilityResponse) []string {
	var reasons []string
	if m.Checks.Availability == api.TrailChecksAvailable {
		var failed, running int
		for _, r := range m.Checks.Runs {
			switch {
			case r.Status != statusCompleted:
				running++
			case r.Conclusion != nil && trailFailedCheckConclusions[*r.Conclusion]:
				failed++
			}
		}
		switch {
		case failed > 0:
			reasons = append(reasons, "CI checks failed")
		case running > 0:
			reasons = append(reasons, "CI checks are still running")
		}
	}
	if m.ComparisonStatus == trailComparisonAvailable && m.BehindBy > 0 {
		reasons = append(reasons, fmt.Sprintf("branch is %d %s behind its base", m.BehindBy, pluralize("commit", m.BehindBy)))
	}
	if len(reasons) == 0 && m.ConflictStatus != trailConflictConflicting {
		reason := "a blocking gate failed"
		if ref.Details != "" {
			reason += fmt.Sprintf(" (run '%s' for details)", ref.Details)
		}
		reasons = append(reasons, reason)
	}
	return reasons
}
