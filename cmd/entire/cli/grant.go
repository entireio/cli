package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/uiform"
	"github.com/entireio/cli/internal/coreapi"
)

// The `grant` subtrees under `entire org`, `entire project` and `entire repo`:
// one builder, three target descriptions. Every leaf gives a user access to a
// target — `add <target> <grantee> --role`, `list <target>`, `remove <target>
// <grantee>` — and only the target kind changes: how it is addressed, which
// roles it has, and which generated client calls it maps to. The builder owns
// the command shape and the shared plumbing; a grantTarget owns the typed calls.
//
// Grantees are addressed by a provider-qualified handle (e.g. github:alice),
// which the CLI resolves to the provider account behind the scenes, and by
// nothing else: ensureGranteeIsHandle refuses an account ULID on all three
// targets, before any lookup, on add and remove alike. Project and repo
// targets also take a team of the owning org as team:<name>.

// grantTarget describes one resource kind the shared `<noun> grant` subtree
// manages. Row is the wire type of one listing entry.
type grantTarget[Row any] struct {
	noun        string   // "org" | "project" | "repo": in Use, help and messages
	refUsage    string   // how a target is addressed, for Long: "name or ULID"; reads after "addressed by"
	exampleRef  string   // a target ref for the Example lines
	roles       []string // accepted --role values, in help order
	leastRole   string   // the least-privileged of roles; help order runs least-first for access but most-first for org, so it is named rather than indexed
	defaultRole string   // "" means --role is required; else the server default applied when --role is omitted
	outsider    string   // who `add` invites rather than grants, for Long: reads after "An account that is"
	// Keep add runnable for scripts, but point help to this command.
	addDocumentedAs string
	columns         []string
	row             func(Row) []string
	// fold merges the `list` table to one row per grantee; nil prints rows as sent.
	fold func([]Row) []Row

	// resolve turns the user's target ref into its ULID. project and repo wrap
	// theirs because those resolvers take an interface, not *coreapi.Client.
	resolve func(ctx context.Context, c *coreapi.Client, ref string) (string, error)
	// grant gives the provider account the role on the resolved target, or
	// invites it when it is outside the target's parent scope.
	grant            func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID, role string) (grantOutcome, error)
	list             func(ctx context.Context, c *coreapi.Client, id string, pageToken coreapi.OptString) ([]Row, coreapi.OptString, error)
	revokeByProvider func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID string) error
	// revokeByID revokes by the grantee ULID a listing row carries, which needs
	// no handle lookup and survives a rename. Only the remove picker reaches
	// it — a typed ULID is refused — so it is nil on org, whose rows are
	// addressed by handle because org membership has no such route.
	revokeByID func(ctx context.Context, c *coreapi.Client, id, granteeType, granteeID string) error
	// owningOrg returns the org whose teams can hold the target. It and
	// grantTeam are nil on org, which takes no team grantee.
	owningOrg func(ctx context.Context, c *coreapi.Client, id string) (string, error)
	grantTeam func(ctx context.Context, c *coreapi.Client, id, teamID, role string) (grantOutcome, error)
	// candidates lists who could be granted this target for the interactive
	// picker: members of the owning org with no direct grant on it, plus the
	// counts an empty pool needs to say why. nil where no pool is enumerable
	// (org), which is what leaves `org grant add` exactly as it was.
	candidates func(ctx context.Context, c *coreapi.Client, id string) (memberPool, error)
	// holders lists the grants on this target that revoking would actually
	// remove, for the remove picker, and reports whether the listing stopped at
	// the fetch budget with more left. Set on all three targets: the members to
	// remove from an org ARE an enumerable list, which is what the add side
	// lacks.
	holders func(ctx context.Context, c *coreapi.Client, id string) ([]grantCandidate, listWindow, error)
	// ownerNotOrg phrases an ownerNotOrgError for this target, given the name of
	// the account-owned project. The repo wording has to name the project
	// standing between the repo and the missing org, so one shared sentence
	// cannot serve both.
	ownerNotOrg func(pt grantPickerTarget, project string) string

	// unwritableRef reports a ref that names something this target's `add` and
	// `remove` cannot write — the repo target's GitHub mirrors, whose access is
	// the upstream repository's. Checked before required flags are validated or
	// anything is dialed, so the answer is about the repo the user named rather
	// than a missing --role they would then supply for nothing. nil where every
	// ref a target parses is writable (org, project).
	unwritableRef func(ref string) error

	// listBranch is the second reading `list` gives a target ref, for a target
	// whose refs do not all name the same thing: a repo is an Entire repository
	// or a GitHub mirror, and only the first has grants. nil for org and
	// project, which have one kind of target each.
	listBranch *grantListBranch

	// webURLRefs reads a pasted entire.com URL as the path it spells
	// (canonicalizeRepoRef) before anything classifies the ref. Set for the
	// repo target alone: org and project refs are names, which no entire.com
	// URL spells.
	webURLRefs bool
}

// typedRef is the target ref every leaf works from, computed once from the
// argument before claims, unwritableRef or resolve sees it: they all read
// canon, and errors are passed through wrapErr so they echo what was typed.
// Without webURLRefs the argument is used exactly as given.
func (t grantTarget[Row]) typedRef(arg string) typedRef {
	if !t.webURLRefs {
		return typedRef{typed: arg, canon: arg}
	}
	return newTypedRef(arg)
}

// grantListBranch is the second answer a `list` leaf can give: claims reports
// which refs it answers for, leaving every other ref to the target's own
// resolver, and list answers one of them. long and example become the leaf's
// help, because a leaf taking two kinds of ref is the only one with more to say
// than its Short.
type grantListBranch struct {
	long    string
	example string
	claims  func(ref string) bool
	list    func(cmd *cobra.Command, ref string) error
}

func newOrgGrantCmd() *cobra.Command     { return newGrantSubtreeCmd(orgGrantTarget) }
func newProjectGrantCmd() *cobra.Command { return newGrantSubtreeCmd(projectGrantTarget) }
func newRepoGrantCmd() *cobra.Command    { return newGrantSubtreeCmd(repoGrantTarget) }

func newGrantSubtreeCmd[Row any](t grantTarget[Row]) *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdGrant,
		Short: "Manage " + t.noun + " access",
	}
	if t.addDocumentedAs != "" {
		cmd.Long = fmt.Sprintf("List and remove %s access. To give someone access, invite them with `%s`.", t.noun, t.addDocumentedAs)
	}
	cmd.AddCommand(newGrantAddCmd(t), newGrantListCmd(t), newGrantRemoveCmd(t))
	return requireSubcommand(cmd)
}

func newGrantAddCmd[Row any](t grantTarget[Row]) *cobra.Command {
	var role string
	required := t.defaultRole == ""
	example := fmt.Sprintf("  entire %s grant add %s github:alice", t.noun, t.exampleRef)
	roleHelp := "Role: one of " + strings.Join(t.roles, ", ")
	if required {
		example += " --role " + t.roles[0]
		roleHelp += " (required; asked for if omitted on a terminal)"
	} else {
		roleHelp += " (default " + t.defaultRole + ")"
	}
	// A target with no candidate pool (org) keeps the two-argument shape, so
	// cobra reports a missing grantee exactly as it always has.
	use := fmt.Sprintf("add <%s> <grantee>", t.noun)
	long := fmt.Sprintf("Grant a user (addressed as provider:handle, e.g. github:alice) %s access. The %s is addressed by %s.", t.noun, t.noun, t.refUsage)
	long += fmt.Sprintf(" An account that is %s is invited instead: it has no access until it accepts, and the command prints the invitation and when it expires.", t.outsider)
	args := cobra.ExactArgs(2)
	if t.candidates != nil {
		use = fmt.Sprintf("add <%s> [grantee]", t.noun)
		long += fmt.Sprintf(" Omit the grantee on a terminal to choose from the members of the owning org who do not have %s access yet, and set a role for each.", t.noun)
		args = cobra.RangeArgs(1, 2)
	}
	if t.grantTeam != nil {
		long += " To grant a team of the owning org, name it as team:<name>; a team grant is always direct."
		example += fmt.Sprintf("\n  entire %s grant add %s team:platform --role %s", t.noun, t.exampleRef, t.leastRole)
	}
	if t.addDocumentedAs != "" {
		long += fmt.Sprintf(" This spelling is kept for scripts; `%s` is the documented command.", t.addDocumentedAs)
	}
	cmd := &cobra.Command{
		Use:     use,
		Short:   fmt.Sprintf("Grant %s %s access", granteeNoun(t), t.noun),
		Long:    long,
		Hidden:  t.addDocumentedAs != "",
		Example: example,
		Args:    args,
		PreRunE: refuseUnwritableRef(t),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			// A role the user typed is always checked, an explicit `--role=`
			// included: an empty value is not the same as leaving the flag out.
			// An omitted --role means the server default where the target has
			// one, and otherwise is resolved per grantee below.
			if cmd.Flags().Changed("role") {
				if err := validateChoice("role", role, t.roles); err != nil {
					return err
				}
			}
			tr := t.typedRef(args[0])
			// The canonical path is what later output names the repo by; a
			// ref left URL-shaped is redacted, since it is echoed unquoted.
			pt := grantPickerTarget{noun: t.noun, ref: redactRefForError(tr.canon), roles: t.roles, least: t.leastRole}
			grantee := ""
			if len(args) == 2 {
				grantee = args[1]
				if err := ensureGranteeAccepted(t, grantee); err != nil {
					return err
				}
			}
			// Both refusals a non-interactive run can hit are decided from the
			// command line alone, so they are settled before any request: an
			// unanswerable prompt must not cost a lookup, and an omitted --role
			// must not reach the API — the property cobra's required-flag check
			// used to provide.
			if !interactive.CanPromptInteractively() {
				if grantee == "" {
					return pickerUnavailable(pt, "no grantee given")
				}
				if role == "" && required {
					return missingRoleErr(t.roles)
				}
			}
			return tr.wrapErr(runCore(cmd, func(ctx context.Context, c *coreapi.Client) error {
				id, err := t.resolve(ctx, c, tr.canon)
				if err != nil {
					return err
				}
				picked, err := resolveGrantSelections(ctx, cmd, c, t, pt, grantee, id, role, required)
				if err != nil {
					return err
				}
				return grantEach(ctx, cmd, c, t, pt, id, picked, grantee != "")
			}))
		},
	}
	cmd.Flags().StringVar(&role, "role", "", roleHelp)
	addJSONFlag(cmd)
	return cmd
}

const (
	granteeTypeTeam   = "team"
	teamGranteePrefix = granteeTypeTeam + ":"
)

// granteeNoun names who can hold a grant on the target.
func granteeNoun[Row any](t grantTarget[Row]) string {
	if t.grantTeam != nil {
		return "a user or team"
	}
	return "a user"
}

// teamGranteeName reports whether a grantee is team:<name>, and the name. The
// name can be empty, so the caller can refuse it as a team.
func teamGranteeName(ref string) (string, bool) {
	return strings.CutPrefix(ref, teamGranteePrefix)
}

// ensureGranteeAccepted checks a typed grantee before any request: a team
// where the target takes teams, and otherwise a provider-qualified handle.
func ensureGranteeAccepted[Row any](t grantTarget[Row], grantee string) error {
	if name, ok := teamGranteeName(grantee); ok {
		// A target that takes no team refuses every team: form alike, as
		// ensureMemberIsHandle does. Only a target that takes teams asks for a name.
		if t.grantTeam == nil {
			return fmt.Errorf("%s is a team; a team cannot hold %s access, so grant it a project or repo instead", grantee, t.noun)
		}
		if name == "" {
			return fmt.Errorf("%s names no team; write team:<name>, e.g. team:platform", grantee)
		}
		return nil
	}
	return ensureGranteeIsHandle(grantee)
}

// resolveGrantTeam finds a team by name in the org that owns the target.
func resolveGrantTeam[Row any](ctx context.Context, c *coreapi.Client, t grantTarget[Row], pt grantPickerTarget, id, name string) (string, error) {
	orgID, err := t.owningOrg(ctx, c, id)
	if err != nil {
		var notOrg *ownerNotOrgError
		if errors.As(err, &notOrg) {
			return "", fmt.Errorf("%w; only an org's projects and repos take team grants", err)
		}
		return "", err
	}
	team, ok, err := findTeam(ctx, c, orgID, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("no team named %q in the org that owns %s (run `entire org team list %s` to see team names)", name, pt.describe(), orgID)
	}
	return team.ID, nil
}

// teamGrantErr names the team and the target in Core's 404 for a team grant.
// resolveGrantTeam already refused a target that no org owns.
//
// Core's message goes in as text, not wrapped: the renderer prints only the
// message of a Core error it finds anywhere in the chain.
func teamGrantErr(err error, pt grantPickerTarget, name string) error {
	if coreapi.APIErrorStatus(err) == http.StatusNotFound {
		return fmt.Errorf("team %s is not a team of the org that owns %s: %s", name, pt.describe(), coreapi.APIError(err))
	}
	return err
}

// resolveGrantSelections turns the command line into the grantee/role pairs to
// grant. A grantee argument is one pair, taking --role or the prompt; an omitted
// grantee opens the picker.
//
// --role is deliberately NOT cobra-required, even where the target has no server
// default: cobra enforces required flags before RunE, which would make a role
// impossible to prompt for. The property that used to guarantee — an omitted
// role never reaching validation, a lookup, or the API — is kept here instead,
// by resolving one before anything is granted.
func resolveGrantSelections[Row any](ctx context.Context, cmd *cobra.Command, c *coreapi.Client, t grantTarget[Row], pt grantPickerTarget, grantee, id, role string, roleRequired bool) ([]grantSelection, error) {
	if grantee != "" {
		// A grantee with no --role where the target has no server default still
		// needs one; prompting for it is the one-row version of the picker's
		// second screen. The non-interactive case was refused before any request.
		if role == "" && roleRequired {
			return grantPicker(cmd, pt, nil, []string{grantee}, "")
		}
		return []grantSelection{{handle: grantee, role: role}}, nil
	}
	pool, err := t.candidates(ctx, c, id)
	if err != nil {
		var notOrg *ownerNotOrgError
		if errors.As(err, &notOrg) {
			return nil, pickerUnavailable(pt, t.ownerNotOrg(pt, notOrg.project))
		}
		return nil, err
	}
	if len(pool.candidates) == 0 {
		// Every sentence below is a statement about the WHOLE org, and a
		// truncated walk read the first N of it — so on a partial pool none of
		// them can be said, and this is the one empty pool that is not a clean
		// success: the state the user wanted may not hold at all, it simply was
		// not looked for past the budget. Name the way through instead.
		if pool.window.partial {
			return nil, pickerUnavailable(pt, fmt.Sprintf("none of the first %d members of the org owning %s can be added here, and it has more", pool.window.scanned, pt.describe()))
		}
		// An empty pool is otherwise not a failure. Nothing went wrong, nothing
		// is left for the user to fix, and in the common case the state they
		// wanted already holds — the same reasoning that makes revoking an
		// already-revoked grant a success rather than a 404. So this reports
		// and stops, and the command exits 0.
		//
		// Three different answers to "who can I add?", so three messages. The
		// last is not "already has access": a member holding the target only
		// through its project is still offered, so reaching it means every one
		// of them holds a grant on this target itself.
		var reason string
		switch {
		case pool.window.scanned == 0:
			reason = pt.describe() + " has no org members to choose from"
		case pool.addressable == 0:
			reason = fmt.Sprintf("no member of the org owning %s can be granted access here", pt.describe())
		default:
			reason = fmt.Sprintf("every member of the org owning %s already has a grant on it", pt.describe())
		}
		reportNothingToAdd(cmd, reason)
		return nil, nil
	}
	if pool.window.partial {
		pt.poolNote = partialPoolNote(pool.window, "members of the org owning "+pt.describe())
	}
	return grantPicker(cmd, pt, pool.candidates, nil, role)
}

// reportNothingToAdd says why a pool came back empty. The reason is the human
// output; with --json the stdout shape has to stay parseable, so it moves to
// stderr and grantEach puts the empty array that "no grants were made" means
// on stdout instead.
func reportNothingToAdd(cmd *cobra.Command, reason string) {
	w := cmd.OutOrStdout()
	if jsonRequested(cmd) {
		w = cmd.ErrOrStderr()
	}
	fmt.Fprintln(w, reason)
}

type grantOutcome struct {
	role    string
	invited *coreapi.AccountInvited
	wire    any
}

func grantedOutcome(role string, wire any) grantOutcome {
	return grantOutcome{role: role, wire: wire}
}

func invitedOutcome(role string, inv *coreapi.AccountInvited) grantOutcome {
	// Keep undeclared invitation fields out of --json.
	inv.AdditionalProps = nil
	return grantOutcome{role: role, invited: inv, wire: inv}
}

func unexpectedGrantResponse(res any) error {
	return fmt.Errorf("unexpected response %T from the control plane", res)
}

// A refusal for one account fails the command but doesn't stop the batch.
func grantEach[Row any](ctx context.Context, cmd *cobra.Command, c *coreapi.Client, t grantTarget[Row], pt grantPickerTarget, id string, picked []grantSelection, single bool) error {
	wires := make([]any, 0, len(picked))
	var tally grantTally
	for i, p := range picked {
		outcome, err := grantOne(ctx, c, t, pt, id, p)
		if err != nil {
			if single {
				return errors.Join(withRoleMismatchHint(t, pt, err), emitGrantJSON(cmd, wires, single))
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "✗ %s was not added to %s: %v\n", displayGranteeName(p.handle), pt.describe(), renderCoreError(err))
			if hint := roleMismatchHint(t, pt, err); hint != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), "  "+hint)
			}
			if grantFailureIsFatal(err) {
				tally.failed, tally.skipped = 1, len(picked)-i-1
				break
			}
			tally.refused++
			continue
		}
		wires = append(wires, outcome.wire)
		if outcome.invited != nil {
			tally.invited++
		} else {
			tally.granted++
		}
		if !jsonRequested(cmd) {
			fmt.Fprintln(cmd.OutOrStdout(), grantOutcomeLine(p.handle, pt, outcome))
		}
	}
	if single || len(picked) == 0 {
		return emitGrantJSON(cmd, wires, single)
	}
	tally.report(cmd)
	if err := emitGrantJSON(cmd, wires, single); err != nil {
		return err
	}
	if tally.refused+tally.failed > 0 {
		return NewSilentError(fmt.Errorf("%d of %d grantees were not added to %s", tally.refused+tally.failed+tally.skipped, len(picked), pt.describe()))
	}
	return nil
}

func grantOne[Row any](ctx context.Context, c *coreapi.Client, t grantTarget[Row], pt grantPickerTarget, id string, p grantSelection) (grantOutcome, error) {
	if name, ok := teamGranteeName(p.handle); ok {
		teamID, err := resolveGrantTeam(ctx, c, t, pt, id, name)
		if err != nil {
			return grantOutcome{}, err
		}
		outcome, err := t.grantTeam(ctx, c, id, teamID, p.role)
		if err != nil {
			return grantOutcome{}, teamGrantErr(err, pt, name)
		}
		return outcome, nil
	}
	provider, providerUserID, err := resolveGranteeProvider(ctx, c, p.handle, t.grantTeam != nil)
	if err != nil {
		return grantOutcome{}, err
	}
	return t.grant(ctx, c, id, provider, providerUserID, p.role)
}

const problemTypeRoleMismatch = "https://entire.com/errors/invitation/role-mismatch"

func roleMismatchHint[Row any](t grantTarget[Row], pt grantPickerTarget, err error) string {
	if coreapi.APIErrorType(err) != problemTypeRoleMismatch {
		return ""
	}
	return inviteHint(t.noun, pt.ref)
}

func withRoleMismatchHint[Row any](t grantTarget[Row], pt grantPickerTarget, err error) error {
	hint := roleMismatchHint(t, pt, err)
	if hint == "" {
		return err
	}
	return errors.New(renderCoreError(err).Error() + "\n" + hint)
}

const problemTypeSSORequired = "https://entire.com/errors/invitation/sso-required"

// The scope was already resolved: a 404 here is about the grantee, not the scope.
func grantFailureIsFatal(err error) bool {
	status := coreapi.APIErrorStatus(err)
	switch {
	case status == 0:
		var unresolved *granteeUnresolvedError
		return !errors.As(err, &unresolved)
	case status == http.StatusUnauthorized, status == http.StatusMisdirectedRequest, status >= http.StatusInternalServerError:
		return true
	case status == http.StatusForbidden:
		return coreapi.APIErrorType(err) != problemTypeSSORequired
	default:
		return false
	}
}

func grantOutcomeLine(handle string, pt grantPickerTarget, o grantOutcome) string {
	name := displayGranteeName(handle)
	if o.invited == nil {
		return fmt.Sprintf("✓ Granted %s %s access to %s", name, o.role, pt.describe())
	}
	return fmt.Sprintf("✓ Invited %s to %s as %s (%s). No access until they accept; the invitation expires %s.",
		name, pt.describe(), o.role, o.invited.InvitationID, o.invited.ExpiresAt.Format("2006-01-02"))
}

type grantTally struct {
	granted, invited, refused, failed, skipped int
}

// report writes the tally where the per-grantee lines went, or to stderr under
// --json so stdout stays parseable.
func (g grantTally) report(cmd *cobra.Command) {
	w := cmd.OutOrStdout()
	if jsonRequested(cmd) {
		w = cmd.ErrOrStderr()
	}
	line := fmt.Sprintf("%d granted, %d invited", g.granted, g.invited)
	if g.refused > 0 {
		line += fmt.Sprintf(", %d refused", g.refused)
	}
	if g.failed > 0 {
		line += fmt.Sprintf(", %d failed, %d not attempted", g.failed, g.skipped)
	}
	if g.invited > 0 {
		line += " (an invitation counts as done: access starts when it is accepted)"
	}
	fmt.Fprintln(w, line)
}

// emitGrantJSON writes the wire objects for --json; text mode has already
// printed a line per grant as it went.
//
// The shape follows the INVOCATION, not the outcome. A grantee named on the
// command line is one mutation and emits the bare wire object, which is what
// every other mutation's --json emits (`org create`, `project create`, and what
// `grant add` itself emitted through runCoreMutation before the picker existed)
// — so the scripted form neither breaks nor makes this the one command in the
// CLI answering a mutation with an array. The picker grants a set and emits an
// array, one entry per grant that landed, including none, so a caller reading
// it never has to branch.
//
// Deciding on the OUTCOME instead — an array only once more than one landed —
// is the version to avoid: it makes a picker run that granted one person
// indistinguishable from a typed one, so the shape depends on what the user
// happened to click.
func emitGrantJSON(cmd *cobra.Command, wires []any, single bool) error {
	if !jsonRequested(cmd) {
		return nil
	}
	if single {
		// A failed single grant emits nothing, as runCoreMutation always did.
		if len(wires) == 0 {
			return nil
		}
		return printJSON(cmd.OutOrStdout(), wires[0])
	}
	return printJSON(cmd.OutOrStdout(), wires)
}

// missingRoleErr replaces cobra's required-flag message for --role, which no
// longer marks it required (see resolveGrantSelections).
func missingRoleErr(roles []string) error {
	return fmt.Errorf("--role is required: one of %s", strings.Join(roles, ", "))
}

func newGrantListCmd[Row any](t grantTarget[Row]) *cobra.Command {
	cmd := &cobra.Command{
		Use:   fmt.Sprintf("list <%s>", t.noun),
		Short: fmt.Sprintf("List who has %s access", t.noun),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Canonical before claims: a raw https://entire.com/et/... URL
			// declares no forge, so the mirror branch would claim it.
			tr := t.typedRef(args[0])
			if t.listBranch != nil && t.listBranch.claims(tr.canon) {
				return tr.wrapErr(t.listBranch.list(cmd, tr.canon))
			}
			view := listView[Row]{
				table: func([]Row) ([]string, func(Row) []string) { return t.columns, t.row },
				fold:  t.fold,
			}
			return tr.wrapErr(runCoreListShaped(cmd, "No grants found.", view, func(ctx context.Context, c *coreapi.Client) ([]Row, error) {
				id, err := t.resolve(ctx, c, tr.canon)
				if err != nil {
					return nil, err
				}
				return pagedList(ctx, func(ctx context.Context, pageToken coreapi.OptString) ([]Row, coreapi.OptString, error) {
					return t.list(ctx, c, id, pageToken)
				})
			}))
		},
	}
	addJSONFlag(cmd)
	if t.listBranch != nil {
		cmd.Long, cmd.Example = t.listBranch.long, t.listBranch.example
	}
	return cmd
}

func grantRemoveHelp[Row any](t grantTarget[Row]) (long, example string) {
	long = fmt.Sprintf("Revoke a grantee's %s access. The %s is addressed by %s; the grantee is a "+
		"provider-qualified handle (e.g. github:alice). Omit the grantee on a terminal to choose "+
		"from who holds %s access now.", t.noun, t.noun, t.refUsage, t.noun)
	example = fmt.Sprintf("  entire %s grant remove %s github:alice", t.noun, t.exampleRef)
	if t.grantTeam != nil {
		long += " A team is named as team:<name>."
		example += fmt.Sprintf("\n  entire %s grant remove %s team:platform", t.noun, t.exampleRef)
	}
	return long, example
}

func newGrantRemoveCmd[Row any](t grantTarget[Row]) *cobra.Command {
	long, example := grantRemoveHelp(t)
	cmd := &cobra.Command{
		Use:     fmt.Sprintf("remove <%s> [grantee]", t.noun),
		Short:   fmt.Sprintf("Revoke %s access from %s", t.noun, granteeNoun(t)),
		Long:    long,
		Example: example,
		Args:    cobra.RangeArgs(1, 2),
		PreRunE: refuseUnwritableRef(t),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			tr := t.typedRef(args[0])
			pt := grantPickerTarget{noun: t.noun, ref: redactRefForError(tr.canon), roles: t.roles, least: t.leastRole}
			if len(args) == 2 {
				if err := ensureGranteeAccepted(t, args[1]); err != nil {
					return err
				}
			}
			// Decided before any request, like the add side: without a prompt
			// the list of who holds the target has no use here.
			if len(args) == 1 && !interactive.CanPromptInteractively() {
				return granteeRequiredErr(pt)
			}
			return tr.wrapErr(runCore(cmd, func(ctx context.Context, c *coreapi.Client) error {
				id, err := t.resolve(ctx, c, tr.canon)
				if err != nil {
					return err
				}
				// Either way the set is grantCandidates: a typed grantee is
				// its own ref and label, while a picked row is reported by the
				// name the picker showed rather than the id it acts on.
				typed := len(args) == 2
				picked := []grantCandidate{}
				if typed {
					picked = append(picked, handleCandidate(args[1]))
				} else if picked, err = pickGrantsToRevoke(ctx, cmd, c, t, pt, id); err != nil {
					return err
				}
				// Nobody chosen: nothing to confirm and nothing to revoke.
				// Confirming anyway asked "Revoke 0 grants on …?".
				if len(picked) == 0 {
					return nil
				}
				// Only the picker confirms, once for the whole set it chose.
				//
				// A typed grantee is already an explicit instruction naming who
				// to revoke, and it is the form a script uses: `entire <noun>
				// grant remove <ref> github:alice` revoked without asking before
				// this command grew a picker, and still does — whether or not a
				// terminal happens to be attached, so a redirected stdin cannot
				// turn it into a prompt nobody answers. What a confirmation is
				// for is a set clicked off a list, where the user chose rows
				// rather than names. Gating only that path is also what leaves
				// nothing to bypass: no caller who wanted --force ever meets it.
				if !typed {
					proceed, err := revokeConfirmed(cmd, pt, picked)
					if err != nil {
						return err
					}
					if !proceed {
						// Declined. revokeConfirmed said so where the prompt
						// was and nothing has been revoked, so this is a clean
						// stop — kept a branch of its own, because folding it
						// into the one above returns a known-nil err to mean
						// success and hides which outcome this is.
						return nil
					}
				}
				for _, p := range picked {
					if err := revokeOne(ctx, cmd, c, t, pt, id, p); err != nil {
						return err
					}
				}
				return nil
			}))
		},
	}
	return cmd
}

// revokeConfirmed is the seam the confirmation sits behind, matching
// removePicker's role for the picker: the form needs a terminal, which `go
// test` does not have, so a test answers it here instead.
//
// It is the picker's own prompt rather than confirmControlPlaneDeletion's.
// That gate exists to refuse without a terminal and offers --force to get past
// the refusal; this one has neither, because it only ever runs behind the
// picker. And it must be read where the picker was shown: runPromptForm puts
// the question on a writer the user can see, where huh's accessible mode would
// otherwise print it to stdout, in among the `✓ Revoked` lines.
var revokeConfirmed = func(cmd *cobra.Command, pt grantPickerTarget, picked []grantCandidate) (bool, error) {
	label, detail := revokeConfirmation(pt, picked)
	return confirmPrompt(cmd, "Revocation", "Revoke "+label+"?", detail, nil)
}

// revokeConfirmation describes what is about to be revoked. A single grantee
// reads as one sentence; several are counted in the title and listed under it,
// so the prompt never hides who is in the set behind a number.
func revokeConfirmation(pt grantPickerTarget, picked []grantCandidate) (label, detail string) {
	if len(picked) == 1 {
		return picked[0].option() + " from " + pt.describe(), ""
	}
	var b strings.Builder
	for _, p := range picked {
		fmt.Fprintf(&b, "%s%s\n", uiform.SelectOptionIndent, p.option())
	}
	return fmt.Sprintf("%d grants on %s", len(picked), pt.describe()), b.String()
}

// pickGrantsToRevoke offers who holds the target now. An empty pool is an
// error rather than a silent success: the user asked to revoke something and
// nothing was revoked.
func pickGrantsToRevoke[Row any](ctx context.Context, cmd *cobra.Command, c *coreapi.Client, t grantTarget[Row], pt grantPickerTarget, id string) ([]grantCandidate, error) {
	holders, window, err := t.holders(ctx, c, id)
	if err != nil {
		return nil, err
	}
	if len(holders) == 0 {
		// "has no grants" is a statement about the target; a truncated walk
		// only read the first N rows on it, which is a different claim and a
		// different remedy.
		if window.partial {
			return nil, revokeUnavailable(pt, fmt.Sprintf("none of the first %d grants on %s can be revoked here, and it has more", window.scanned, pt.describe()))
		}
		return nil, fmt.Errorf("%s has no grants that can be revoked here", pt.describe())
	}
	if window.partial {
		pt.poolNote = partialPoolNote(window, "grants on "+pt.describe())
	}
	// Whole rows, so the confirmation can name what was shown rather than the
	// id it acts on.
	return removePicker(cmd, pt, holders)
}

// revokeOne revokes a single grantee. It routes on g.byID — set by the pool
// that built the row, never sniffed from the ref's shape (see
// grantCandidate.byID) — so a picked project or repo row goes by ULID, while a
// typed grantee, which is always a handle, resolves its provider identity first.
func revokeOne[Row any](ctx context.Context, cmd *cobra.Command, c *coreapi.Client, t grantTarget[Row], pt grantPickerTarget, id string, g grantCandidate) error {
	if g.byID {
		return revokeGrant(cmd, g.label+" from "+pt.describe(), func() error {
			return t.revokeByID(ctx, c, id, cmp.Or(g.granteeType, granteeTypeAccount), g.ref)
		})
	}
	if name, ok := teamGranteeName(g.ref); ok {
		teamID, err := resolveGrantTeam(ctx, c, t, pt, id, name)
		if err != nil {
			return err
		}
		return revokeGrant(cmd, g.label+" from "+pt.describe(), func() error {
			return t.revokeByID(ctx, c, id, granteeTypeTeam, teamID)
		})
	}
	provider, providerUserID, err := resolveGranteeProvider(ctx, c, g.ref, t.grantTeam != nil)
	if err != nil {
		return err
	}
	return revokeGrant(cmd, g.label+" from "+pt.describe(), func() error {
		return t.revokeByProvider(ctx, c, id, provider, providerUserID)
	})
}

// granteeRequiredErr is the no-terminal case of revokeUnavailable: nothing to
// choose on, so the grantee has to be named. One message serves all three
// targets, because all three accept the same single form.
func granteeRequiredErr(pt grantPickerTarget) error {
	return revokeUnavailable(pt, "no grantee given")
}

// refuseUnwritableRef is the write verbs' first question: does this ref name
// something the target can write at all? Cobra runs PreRunE before it validates
// required flags, which is the point — `repo grant add /gh/acme/widget alice`
// is answered with what is wrong (a mirror's access lives on GitHub) rather
// than sending the user to add a --role that changes nothing. nil for a target
// with no such ref, which leaves the hook off the command entirely.
func refuseUnwritableRef[Row any](t grantTarget[Row]) func(*cobra.Command, []string) error {
	if t.unwritableRef == nil {
		return nil
	}
	return func(cmd *cobra.Command, args []string) error {
		tr := t.typedRef(args[0])
		if err := t.unwritableRef(tr.canon); err != nil {
			cmd.SilenceUsage = true
			return tr.wrapErr(err)
		}
		return nil
	}
}

// validateChoice rejects a value outside an enum flag's set at the CLI
// boundary so the user gets a clear message instead of a server 422. The
// generated bodies type these fields as enums, so callers cast the validated
// string to whichever type they need. flag is the flag name without dashes.
func validateChoice(flag, value string, allowed []string) error {
	if slices.Contains(allowed, value) {
		return nil
	}
	return fmt.Errorf("invalid --%s %q: must be one of %s", flag, value, strings.Join(allowed, ", "))
}

// revokeGrant runs a grant-removal API call idempotently. A 404 means the
// grantee already has no such grant — the desired end state — so it's reported
// as a no-op rather than surfaced as a raw error, matching runControlPlaneDelete.
// subject describes the grant, e.g. "github:alice from repo /et/acme/web".
func revokeGrant(cmd *cobra.Command, subject string, revoke func() error) error {
	return revokeResource(cmd, subject, "grant", revoke)
}

// revokeResource reports a missing grant or invitation as a successful no-op.
func revokeResource(cmd *cobra.Command, subject, kind string, revoke func() error) error {
	if err := revoke(); err != nil {
		if isCoreNotFound(err) {
			fmt.Fprintf(cmd.OutOrStdout(), "%s: no such %s; nothing to revoke\n", subject, kind)
			return nil
		}
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "✓ Revoked %s\n", subject)
	return nil
}

// orgMemberColumns / grantColumns are the human table views of the
// membership/grant listings. Both lead with GRANTEE, the friendly name the
// server resolved (a provider:handle, or an org name), falling back to the
// ULID. Org membership is flat, so it carries the membership STATUS instead
// of provenance; project and repo grants include owner and inherited rows,
// so they add SOURCE and TYPE. No table prints an internal id: the grantee
// ULID is in the --json output for anyone who needs it.
//
// Both also carry NAME, the account's display name where the server sent one:
// a Google account's handle is only a subject id, so the name is what tells two
// of them apart. Org and team grantees never have one, and neither does an
// account the server sent none for; those show "-".
var (
	orgMemberColumns = []string{colHeaderGrantee, colHeaderName, colHeaderRole, colHeaderStatus}
	grantColumns     = []string{colHeaderGrantee, colHeaderName, colHeaderRole, colHeaderSource, colHeaderType}
)

func orgMemberRow(m coreapi.OrgMemberListItem) []string {
	return []string{granteeName(m.Handle, m.AccountId), orDash(granteeDisplayName(m.DisplayName)), m.Role, m.Status}
}

// granteeDisplayName is the account's display name, or "" when the server sent
// none. The grant listings fill it best-effort, so its absence never means more
// than "no name to show".
func granteeDisplayName(name coreapi.OptString) string {
	return strings.TrimSpace(name.Or(""))
}

func projectGrantRow(g coreapi.ProjectGrant) []string {
	return []string{grantRowName(g.GranteeType, g.GranteeName.Or(""), g.GranteeId), orDash(granteeDisplayName(g.DisplayName)), g.Role, g.Source, g.GranteeType}
}

// repoGrantRow mirrors projectGrantRow; RepoGrant and ProjectGrant share the
// grantee/name/role/source shape, so both reuse grantColumns.
func repoGrantRow(g coreapi.RepoGrant) []string {
	return []string{grantRowName(g.GranteeType, g.GranteeName.Or(""), g.GranteeId), orDash(granteeDisplayName(g.DisplayName)), g.Role, g.Source, g.GranteeType}
}

// grantRowName is a listing row's grantee in the spelling the grant commands
// take: team:<name> for a team, else granteeNameOr.
func grantRowName(granteeType, name, granteeID string) string {
	if granteeType == granteeTypeTeam && name != "" {
		return teamGranteePrefix + name
	}
	return granteeNameOr(name, granteeID)
}

// grantRoleOrder ranks grant roles weakest first; the owning org's row outranks
// them all and an unknown role ranks below all.
var grantRoleOrder = append(slices.Clone(accessRoles), roleOwner)

// effectiveGrants folds a listing to one row per grantee, in first-seen order.
// The kept row is the grantee's strongest source, so ROLE is the effective role.
// SOURCE names every source, strongest first and direct first among equals; a
// source weaker than the effective role carries its own role, e.g.
// "project:web, direct (reader)".
func effectiveGrants[Row any](rows []Row, to func(Row) grantRow, setSource func(*Row, string)) []Row {
	grants := mapRows(rows, to)
	var order []string
	byGrantee := make(map[string][]int)
	for i, g := range grants {
		key := g.granteeType + "/" + g.granteeID
		if _, seen := byGrantee[key]; !seen {
			order = append(order, key)
		}
		byGrantee[key] = append(byGrantee[key], i)
	}
	out := make([]Row, 0, len(order))
	for _, key := range order {
		idx := byGrantee[key]
		slices.SortStableFunc(idx, func(a, b int) int { return compareGrantSources(grants[a], grants[b]) })
		top := rows[idx[0]]
		setSource(&top, joinGrantSources(grants, idx))
		out = append(out, top)
	}
	return out
}

// compareGrantSources orders the stronger role first, then the direct source.
func compareGrantSources(a, b grantRow) int {
	if c := cmp.Compare(slices.Index(grantRoleOrder, b.role), slices.Index(grantRoleOrder, a.role)); c != 0 {
		return c
	}
	aDirect, bDirect := a.source == grantSourceDirect, b.source == grantSourceDirect
	switch {
	case aDirect == bDirect:
		return 0
	case aDirect:
		return -1
	default:
		return 1
	}
}

func joinGrantSources(grants []grantRow, idx []int) string {
	effective := grants[idx[0]].role
	parts := make([]string, len(idx))
	for i, j := range idx {
		parts[i] = grants[j].source
		if grants[j].role != effective {
			parts[i] += " (" + grants[j].role + ")"
		}
	}
	return strings.Join(parts, ", ")
}

// granteeName returns the friendly name when the server resolved one, in the
// spelling users type (see displayGranteeName), falling back to the ULID.
func granteeName(name coreapi.OptString, granteeID string) string {
	return granteeNameOr(name.Or(""), granteeID)
}

// granteeNameOr is granteeName for a name already unwrapped from the wire.
func granteeNameOr(name, granteeID string) string {
	if name != "" {
		return displayGranteeName(name)
	}
	return granteeID
}

const granteeTypeAccount = "account"

// accessRoles are the project and repo grant roles; the two targets share the
// set because the server's SpiceDB relations are the same for both. They are
// listed least-privileged first: grantRoleOrder ranks roles by this order.
var accessRoles = []string{leastAccessRole, "writer", roleAdmin}

const leastAccessRole = "reader"

// orgRoles are the org membership roles, in help order. Invitations share the
// set: accepting one creates a membership.
var orgRoles = []string{roleOwner, roleAdmin, orgRoleMember}

const (
	roleOwner     = "owner"
	roleAdmin     = "admin"
	orgRoleMember = "member" // the least-privileged role and the server's default
)

// grantAccessBody builds the request body the project and repo grant routes
// share. Provider and providerUserId are optional on the wire because the
// route also accepts an accountId; the CLI always addresses a grantee by
// provider handle, so it always sends the pair.
//
// Every add allows an invitation (here and on the org add): the CLI reads the
// 202, and without the opt-in Core refuses an account outside the parent scope.
func grantAccessBody(provider, providerUserID, role string) *coreapi.GrantAccessBody {
	return &coreapi.GrantAccessBody{
		Provider:        coreapi.NewOptString(provider),
		ProviderUserId:  coreapi.NewOptString(providerUserID),
		Role:            coreapi.GrantAccessBodyRole(role),
		AllowInvitation: coreapi.NewOptBool(true),
	}
}

// teamGrantBody grants a team. Core refuses allow_invitation on it: a team
// grant is always direct.
func teamGrantBody(teamID, role string) *coreapi.GrantAccessBody {
	return &coreapi.GrantAccessBody{
		GranteeType: coreapi.NewOptGrantAccessBodyGranteeType(coreapi.GrantAccessBodyGranteeTypeTeam),
		TeamID:      coreapi.NewOptString(teamID),
		Role:        coreapi.GrantAccessBodyRole(role),
	}
}

// orgGrantTarget is org membership: roles owner/admin/member with member as
// the server default, a target addressed by name or ULID, and no typed-id
// revoke route — members are removed by their provider identity.
var orgGrantTarget = grantTarget[coreapi.OrgMemberListItem]{
	noun:        cmdOrg,
	refUsage:    "name or ULID",
	exampleRef:  "acme",
	roles:       orgRoles,
	leastRole:   orgRoleMember,
	defaultRole: orgRoleMember,
	outsider:    "not a member of the org yet",
	// On the customer API no org add is direct: a non-member is invited and a
	// member is refused. `org invite send --account` makes the same call under
	// the name for what it does, so this add is its hidden spelling.
	addDocumentedAs: "entire org invite send <org> --account <provider:handle>",
	columns:         orgMemberColumns,
	row:             orgMemberRow,
	resolve:         resolveOrgRef,
	grant: func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID, role string) (grantOutcome, error) {
		body := &coreapi.AddOrgMemberInputBody{Provider: provider, ProviderUserId: providerUserID, AllowInvitation: coreapi.NewOptBool(true)}
		if role != "" {
			body.Role = coreapi.NewOptAddOrgMemberInputBodyRole(coreapi.AddOrgMemberInputBodyRole(role))
		}
		res, err := c.AddOrgMember(ctx, body, coreapi.AddOrgMemberParams{OrgId: id})
		if err != nil {
			return grantOutcome{}, err
		}
		switch out := res.(type) {
		case *coreapi.Membership:
			return grantedOutcome(out.Role, out), nil
		case *coreapi.AccountInvited:
			return invitedOutcome(cmp.Or(role, orgRoleMember), out), nil
		default:
			return grantOutcome{}, unexpectedGrantResponse(res)
		}
	},
	list: func(ctx context.Context, c *coreapi.Client, id string, pageToken coreapi.OptString) ([]coreapi.OrgMemberListItem, coreapi.OptString, error) {
		out, err := c.ListOrgMembers(ctx, coreapi.ListOrgMembersParams{OrgId: id, PageToken: pageToken})
		if err != nil {
			return nil, coreapi.OptString{}, err
		}
		return out.Members, out.NextPageToken, nil
	},
	revokeByProvider: func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID string) error {
		return c.RemoveOrgMember(ctx, coreapi.RemoveOrgMemberParams{OrgId: id, Provider: provider, ProviderUserId: providerUserID})
	},
	holders: orgMemberHolders,
}

// projectGrantTarget is project access: roles reader/writer/admin, required,
// on a project addressed as et/<name> or gh/<owner>.
var projectGrantTarget = grantTarget[coreapi.ProjectGrant]{
	noun:       "project",
	refUsage:   "et/<name> or gh/<owner>",
	exampleRef: "et/widgets",
	roles:      accessRoles,
	leastRole:  leastAccessRole,
	outsider:   "neither a member of the owning org nor granted on the project",
	columns:    grantColumns,
	row:        projectGrantRow,
	fold: func(gs []coreapi.ProjectGrant) []coreapi.ProjectGrant {
		return effectiveGrants(gs, projectGrantRowOf, func(g *coreapi.ProjectGrant, s string) { g.Source = s })
	},
	resolve: func(ctx context.Context, c *coreapi.Client, ref string) (string, error) {
		return resolveProjectRef(ctx, c, ref)
	},
	candidates: projectGrantCandidates,
	holders:    projectGrantHolders,
	ownerNotOrg: func(pt grantPickerTarget, _ string) string {
		// The project the user named IS the account-owned one, so its name is
		// already in pt.ref and the error's copy would just repeat it.
		return pt.describe() + " is owned by an account, so it has no member list to choose from"
	},
	grant: func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID, role string) (grantOutcome, error) {
		return grantProject(ctx, c, id, role, grantAccessBody(provider, providerUserID, role))
	},
	owningOrg: owningOrgOf,
	grantTeam: func(ctx context.Context, c *coreapi.Client, id, teamID, role string) (grantOutcome, error) {
		return grantProject(ctx, c, id, role, teamGrantBody(teamID, role))
	},
	list: func(ctx context.Context, c *coreapi.Client, id string, pageToken coreapi.OptString) ([]coreapi.ProjectGrant, coreapi.OptString, error) {
		out, err := c.ListProjectMembers(ctx, coreapi.ListProjectMembersParams{ProjectId: id, PageToken: pageToken})
		if err != nil {
			return nil, coreapi.OptString{}, err
		}
		return out.Members, out.NextPageToken, nil
	},
	revokeByProvider: func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID string) error {
		return c.RevokeProjectAccessByProvider(ctx, coreapi.RevokeProjectAccessByProviderParams{ProjectId: id, Provider: provider, ProviderUserId: providerUserID})
	},
	revokeByID: func(ctx context.Context, c *coreapi.Client, id, granteeType, granteeID string) error {
		return c.RevokeProjectAccess(ctx, coreapi.RevokeProjectAccessParams{ProjectId: id, GranteeType: granteeType, GranteeId: granteeID})
	},
}

func grantProject(ctx context.Context, c *coreapi.Client, id, role string, body *coreapi.GrantAccessBody) (grantOutcome, error) {
	res, err := c.GrantProjectAccess(ctx, body, coreapi.GrantProjectAccessParams{ProjectId: id})
	if err != nil {
		return grantOutcome{}, err
	}
	switch out := res.(type) {
	case *coreapi.GrantProjectAccessOutputBody:
		return grantedOutcome(role, out), nil
	case *coreapi.AccountInvited:
		return invitedOutcome(role, out), nil
	default:
		return grantOutcome{}, unexpectedGrantResponse(res)
	}
}

// repoGrantTarget is repo access: roles reader/writer/admin, required, on a
// repo addressed by its /et/<project>/<repo> path or its entire.com URL
// spelling. `list`
// alone also answers a GitHub mirror ref, from the upstream collaborators the
// placement materializes — see mirrorGrantListing.
var repoGrantTarget = grantTarget[coreapi.RepoGrant]{
	noun:          cmdRepo,
	refUsage:      "its /" + nativeCloneForge + "/<project>/<repo> path or entire.com URL",
	exampleRef:    "/" + nativeCloneForge + "/acme/web",
	roles:         accessRoles,
	leastRole:     leastAccessRole,
	outsider:      "neither a member of the owning org nor granted on the repo or its project",
	columns:       grantColumns,
	row:           repoGrantRow,
	listBranch:    mirrorGrantListing,
	unwritableRef: mirrorGrantsAreUpstream,
	webURLRefs:    true,
	fold: func(gs []coreapi.RepoGrant) []coreapi.RepoGrant {
		return effectiveGrants(gs, repoGrantRowOf, func(g *coreapi.RepoGrant, s string) { g.Source = s })
	},
	resolve: func(ctx context.Context, c *coreapi.Client, ref string) (string, error) {
		return resolveRepoPath(ctx, c, ref)
	},
	candidates: repoGrantCandidates,
	holders:    repoGrantHolders,
	ownerNotOrg: func(pt grantPickerTarget, project string) string {
		// A repo's pool comes from its project's org, so the refusal names the
		// project in between rather than leaving the user to find it.
		return fmt.Sprintf("%s is in project %s, which is owned by an account, so it has no member list to choose from", pt.describe(), project)
	},
	grant: func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID, role string) (grantOutcome, error) {
		return grantRepo(ctx, c, id, role, grantAccessBody(provider, providerUserID, role))
	},
	owningOrg: repoOwningOrg,
	grantTeam: func(ctx context.Context, c *coreapi.Client, id, teamID, role string) (grantOutcome, error) {
		return grantRepo(ctx, c, id, role, teamGrantBody(teamID, role))
	},
	list: func(ctx context.Context, c *coreapi.Client, id string, pageToken coreapi.OptString) ([]coreapi.RepoGrant, coreapi.OptString, error) {
		out, err := c.ListRepoGrants(ctx, coreapi.ListRepoGrantsParams{RepoId: id, PageToken: pageToken})
		if err != nil {
			return nil, coreapi.OptString{}, err
		}
		return out.Grants, out.NextPageToken, nil
	},
	revokeByProvider: func(ctx context.Context, c *coreapi.Client, id, provider, providerUserID string) error {
		return c.RevokeRepoAccessByProvider(ctx, coreapi.RevokeRepoAccessByProviderParams{RepoId: id, Provider: provider, ProviderUserId: providerUserID})
	},
	revokeByID: func(ctx context.Context, c *coreapi.Client, id, granteeType, granteeID string) error {
		return c.RevokeRepoAccess(ctx, coreapi.RevokeRepoAccessParams{RepoId: id, GranteeType: granteeType, GranteeId: granteeID})
	},
}

func grantRepo(ctx context.Context, c *coreapi.Client, id, role string, body *coreapi.GrantAccessBody) (grantOutcome, error) {
	res, err := c.GrantRepoAccess(ctx, body, coreapi.GrantRepoAccessParams{RepoId: id})
	if err != nil {
		return grantOutcome{}, err
	}
	switch out := res.(type) {
	case *coreapi.GrantRepoAccessOutputBody:
		return grantedOutcome(role, out), nil
	case *coreapi.AccountInvited:
		return invitedOutcome(role, out), nil
	default:
		return grantOutcome{}, unexpectedGrantResponse(res)
	}
}
