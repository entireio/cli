package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"charm.land/huh/v2"
	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/repobinding"
	"github.com/spf13/cobra"
)

// newAuthSwitchCmd switches the default login context, or with --this-repo
// binds the current repository to one through its entire.context.
func newAuthSwitchCmd() *cobra.Command {
	var thisRepo, unset bool
	cmd := &cobra.Command{
		Use:   "switch [context]",
		Short: "Switch the default login context, or this repo's",
		Long: "Switch the default login context, or bind this repository to one.\n\n" +
			"With no argument this lists the saved contexts and asks which to use;\n" +
			"pass a name to switch without being asked.\n\n" +
			"The login context is the identity for every authenticated operation:\n" +
			"`git clone entire://…`, the control-plane commands (auth status,\n" +
			"org/project/repo), and the data-API commands (activity, search,\n" +
			"trail, dispatch). The switch takes effect on the next operation.\n\n" +
			"Without --this-repo the default changes for every shell, worktree and\n" +
			"background git hook on this machine, except in repositories bound to a\n" +
			"login. --this-repo binds the current repository instead, by writing\n" +
			"entire.context to its git config, which all of its worktrees share;\n" +
			"--this-repo --unset removes that binding. entire.context set in any\n" +
			"other git config file, for example through includeIf, applies as well.\n\n" +
			"To act as another login for a single command, pass --context, or set\n" +
			"ENTIRE_CONTEXT for one shell or one git operation. Both outrank a\n" +
			"repository's binding, which outranks the default:\n\n" +
			"  entire --context staging activity\n" +
			"  ENTIRE_CONTEXT=staging git push\n" +
			"  entire auth switch work@us.auth.entire.io --this-repo",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeContextNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			if unset {
				if !thisRepo {
					return errors.New("--unset only applies with --this-repo")
				}
				if len(args) > 0 {
					return errors.New("--this-repo --unset takes no context name")
				}
			}
			if thisRepo {
				if err := requireRepoForBinding(cmd.Context()); err != nil {
					return err
				}
				if unset {
					return unsetRepoBinding(cmd)
				}
			}
			name, err := contextToSwitchTo(cmd, args, thisRepo)
			if err != nil || name == "" {
				return err
			}
			if thisRepo {
				return bindRepo(cmd, name)
			}
			return switchDefault(cmd, name)
		},
	}
	cmd.Flags().BoolVar(&thisRepo, "this-repo", false, "Bind the current repository to the login instead of changing the default")
	cmd.Flags().BoolVar(&unset, "unset", false, "With --this-repo, remove the repository's binding")
	return cmd
}

func requireRepoForBinding(ctx context.Context) error {
	err := repobinding.RequireRepo(ctx)
	if errors.Is(err, repobinding.ErrNotInRepo) {
		return errors.New("--this-repo must run inside a git repository")
	}
	return err //nolint:wrapcheck // already names the failed git call
}

func contextToSwitchTo(cmd *cobra.Command, args []string, thisRepo bool) (string, error) {
	if len(args) == 1 {
		return args[0], nil
	}
	preselect := ""
	if thisRepo {
		b, err := repobinding.Lookup(cmd.Context())
		if err != nil {
			return "", err //nolint:wrapcheck // names entire.context
		}
		preselect = b.Name
	}
	return selectContextToUse(cmd, thisRepo, preselect)
}

func switchDefault(cmd *cobra.Command, name string) error {
	if err := auth.SetCurrentContext(name); err != nil {
		return err //nolint:wrapcheck // already a user-facing message
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Now using context %q (global).\n", name)
	b, err := repobinding.Lookup(cmd.Context())
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Could not check this repo's binding: %v\n", err)
		return nil
	}
	if b.Name != "" && b.Name != name {
		fmt.Fprintf(cmd.OutOrStdout(), "This repo stays on %q (%s).\n", b.Name, repobinding.Describe(b.Origin))
	}
	return nil
}

func bindRepo(cmd *cobra.Command, name string) error {
	all, _, err := auth.StoredContexts()
	if err != nil {
		return err //nolint:wrapcheck // already a user-facing message
	}
	if !slices.ContainsFunc(all, func(c *contexts.Context) bool { return c != nil && c.Name == name }) {
		return fmt.Errorf("no login context named %q (run `entire auth contexts` to list)", name)
	}
	if err := repobinding.SetLocal(cmd.Context(), name); err != nil {
		return err //nolint:wrapcheck // names entire.context
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Now using context %q (this repo).\n", name)
	b, err := repobinding.Lookup(cmd.Context())
	switch {
	case err != nil:
		fmt.Fprintf(cmd.ErrOrStderr(), "Could not check whether other config overrides it: %v\n", err)
	case b.Name != name:
		fmt.Fprintf(cmd.OutOrStdout(), "But %s overrides it here with %q.\n", repobinding.Describe(b.Origin), b.Name)
	}
	return nil
}

func unsetRepoBinding(cmd *cobra.Command) error {
	removed, err := repobinding.UnsetLocal(cmd.Context())
	if err != nil {
		return err //nolint:wrapcheck // names entire.context
	}
	out := cmd.OutOrStdout()
	if removed {
		fmt.Fprintln(out, "Removed this repo's login binding.")
	} else {
		fmt.Fprintln(out, "This repo's own config has no login binding; nothing to remove.")
	}
	b, err := repobinding.Lookup(cmd.Context())
	if err != nil {
		return err //nolint:wrapcheck // names entire.context
	}
	if b.Name != "" {
		fmt.Fprintf(out, "This repo still uses %q (%s).\n", b.Name, repobinding.Describe(b.Origin))
	}
	return nil
}

// selectContextToUse asks which saved context to switch to, starting on
// preselect, or on the stored default when that is empty. It returns the chosen
// name, or "" when there is nothing to switch to and the reason has already
// been written for the user.
//
// The candidates come from StoredContexts, not Contexts: resolving the acting
// identity would fail outright on a dangling `--context`, $ENTIRE_CONTEXT or
// entire.context, one of the situations someone runs this command to get out
// of.
func selectContextToUse(cmd *cobra.Command, thisRepo bool, preselect string) (string, error) {
	all, current, err := auth.StoredContexts()
	if err != nil {
		return "", err //nolint:wrapcheck // already a user-facing message
	}
	if preselect != "" {
		current = preselect
	}

	// A nameless entry can only come from a hand-edited or corrupted
	// contexts.json; it is not selectable, since SetCurrentContext looks a
	// context up by name.
	named := make([]*contexts.Context, 0, len(all))
	for _, c := range all {
		if c != nil && c.Name != "" {
			named = append(named, c)
		}
	}

	switch len(named) {
	case 0:
		fmt.Fprintln(cmd.OutOrStdout(), "No login contexts. Run 'entire login' to authenticate.")
		return "", nil
	case 1:
		// One saved login is the only answer a picker could give.
		return named[0].Name, nil
	}

	if !interactive.CanPromptInteractively() {
		example := "entire auth switch " + named[0].Name
		if thisRepo {
			example += " --this-repo"
		}
		return "", fmt.Errorf("%d login contexts saved; name one, e.g. `%s` (list them with `entire auth contexts`): %s",
			len(named), example, strings.Join(contextNames(named), ", "))
	}

	header, options := contextPickerTable(named, current)
	title, description := "Switch the default login context", "The default supplies the identity for every authenticated operation, except in repos bound to a login."
	if thisRepo {
		title, description = "Bind this repo to a login context", "The bound login supplies the identity for every authenticated operation in this repo."
	}

	selected := current
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title(title).
				Description(description + "\n" + header).
				Options(options...).
				Value(&selected),
		),
	)
	if err := form.RunWithContext(cmd.Context()); err != nil {
		// handleFormCancellation prints "Switch cancelled." and returns nil for a
		// Ctrl+C / cancelled-context abort; a real form error propagates.
		if cerr := handleFormCancellation(cmd.ErrOrStderr(), "Switch", err); cerr != nil {
			return "", cerr
		}
		return "", nil
	}
	if selected == "" {
		// The form succeeded but handed back nothing that was on offer. Nothing
		// has been printed here, so this must NOT be a SilentError — main.go
		// suppresses those and the command would exit non-zero with no message.
		return "", fmt.Errorf("no context selected from the %d offered", len(named))
	}
	return selected, nil
}

// contextPickerTable lays the saved contexts out as the picker's rows: the
// same table `entire auth contexts` prints, built by contextTableLines, with
// each row valued by context name (which is what SetCurrentContext takes).
//
// The header is returned separately because it is not selectable: it goes in
// the field description, above the options, indented by selectOptionIndent so
// the columns line up with the option text rather than with huh's cursor.
//
// Rows carry no styling. huh renders each through its selected/unselected
// option style, and a color embedded here would fight it — so the styles go in
// unset, which authTableStyles already treats as "render plain text".
func contextPickerTable(all []*contexts.Context, current string) (string, []huh.Option[string]) {
	lines := contextTableLines(authTableStyles{}, all, current, "")

	options := make([]huh.Option[string], 0, len(all))
	for i, c := range all {
		options = append(options, huh.NewOption(lines[i+1], c.Name))
	}
	return selectOptionIndent + lines[0], options
}

// contextNames lists the context names, for the no-terminal error that points
// at the positional form.
func contextNames(all []*contexts.Context) []string {
	out := make([]string, 0, len(all))
	for _, c := range all {
		out = append(out, c.Name)
	}
	return out
}

// completeContextNames is the ValidArgsFunction for commands taking a single
// <context> positional. It offers the stored context names, each annotated
// (shell-completion descriptions, after a tab) with its core URL and an
// "(active)" marker for the current context. Errors are swallowed because
// completion runs on every TAB press; a failed read just yields no suggestions.
func completeContextNames(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) != 0 {
		// <context> is a single positional; nothing to complete past it.
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	all, current, err := auth.Contexts()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	out := make([]string, 0, len(all))
	for _, c := range all {
		desc := c.CoreURL
		if c.Name == current {
			desc += " (active)"
		}
		out = append(out, c.Name+"\t"+strings.TrimSpace(desc))
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// newAuthContextsCmd lists the stored login contexts and marks the active
// one. Purely local — it reads contexts.json, no network.
func newAuthContextsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "contexts",
		Short: "List stored login contexts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAuthContexts(cmd.OutOrStdout())
		},
	}
}

func runAuthContexts(w io.Writer) error {
	choice, err := auth.ChooseContext()
	var unknown *contexts.UnknownContextError
	if err != nil && !errors.As(err, &unknown) {
		return err //nolint:wrapcheck // already a user-facing message
	}
	if len(choice.All) == 0 {
		fmt.Fprintln(w, "No login contexts. Run 'entire login' to authenticate.")
		if unknown != nil {
			fmt.Fprintf(w, "\n%s\n", unknownSelectionNote(unknown))
		}
		return nil
	}
	var active string
	if choice.Selection.Context != nil {
		active = choice.Selection.Context.Name
	}
	renderContextsTable(w, choice.All, active, choice.Default)
	switch {
	case unknown != nil:
		fmt.Fprintf(w, "\n%s\n", unknownSelectionNote(unknown))
	case choice.Selection.Explicit():
		fmt.Fprintf(w, "\nActive here: %q, set by %s.\n", active, contextSourceLabel(choice.Selection.Source, choice.Selection.Origin))
	}
	return nil
}

func unknownSelectionNote(e *contexts.UnknownContextError) string {
	note := fmt.Sprintf("%s selects %q, which is not saved.", contextSourceLabel(e.Source, e.Origin), e.Name)
	if e.Source == contexts.RepoBindingKey {
		note += "\nBind another with `entire auth switch <name> --this-repo`, or remove the binding with `entire auth switch --this-repo --unset`."
	}
	return note
}

// contextSourceLabel names what chose a login: --context, $ENTIRE_CONTEXT,
// or entire.context and the git config file it came from.
func contextSourceLabel(source, origin string) string {
	if source == contexts.RepoBindingKey {
		return repobinding.Describe(origin)
	}
	return source
}

// activeContextMarker flags the context in use. It sits in a trailing column
// in both the listing and the picker, rather than as a leading "*": huh draws
// its cursor in the leading column and the cursor *moves*, so a marker there
// would make whichever row you are sitting on read as the current one.
const activeContextMarker = "(active)"

// defaultContextMarker flags the stored default when another login is acting.
const defaultContextMarker = "(default)"

// contextTableLines lays the saved contexts out in aligned CONTEXT /
// LOGIN SERVER columns, with activeContextMarker on the context in use and
// defaultContextMarker on the stored default when that differs, and returns
// the header line followed by one line per context.
//
// One function because `entire auth contexts` and the `entire auth switch` picker
// print the same table; they differ only in styling, and sty carries that. An
// unset authTableStyles renders every cell plain, which is what the picker
// passes.
func contextTableLines(sty authTableStyles, all []*contexts.Context, current, dflt string) []string {
	header := []string{
		sty.render(sty.header, "CONTEXT"),
		sty.render(sty.header, "LOGIN SERVER"),
		"", // the marker column heads itself
	}

	rows := make([][]string, 0, len(all))
	for _, c := range all {
		marker := ""
		name := sty.render(sty.value, c.Name)
		switch c.Name {
		case current:
			marker = sty.render(sty.id, activeContextMarker)
			name = sty.render(sty.name, c.Name)
		case dflt:
			marker = sty.render(sty.value, defaultContextMarker)
		}
		rows = append(rows, []string{
			name,
			sty.render(sty.value, orDash(c.CoreURL)),
			marker,
		})
	}

	return alignTableLines(header, rows)
}

// renderContextsTable prints the saved login contexts as a styled, aligned
// table with column headers. Purely local data — no network, no timestamps —
// so it reuses the auth-table styles but only the header/name/value/accent
// slots.
func renderContextsTable(w io.Writer, all []*contexts.Context, current, dflt string) {
	for _, line := range contextTableLines(newAuthTableStyles(w), all, current, dflt) {
		fmt.Fprintln(w, line)
	}
}
