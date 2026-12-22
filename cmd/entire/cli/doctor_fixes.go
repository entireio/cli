package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/interactive"
)

// doctorFix is one repair a doctor check found and can make itself.
type doctorFix struct {
	// title names the repair as an action ("Reinstall Entire git hooks"). It is
	// the picker's row, and with a question mark the prompt for a lone fix.
	title string
	// optIn leaves the fix unselected in the picker. For repairs that delete
	// something, so accepting the picker as shown never removes anything.
	optIn bool
	// headless is what the check prints when there is nobody to ask, in place
	// of the default pointer at `entire doctor --force`.
	headless []string
	// apply makes the repair and reports what it did on the command's output.
	apply func() error
}

// doctorFixes collects the repairs one doctor run found. Checks only report
// and offer; the run asks once, for all of them, after the whole report is on
// screen, so a repo with several faults gets one question instead of a prompt
// between every two checks.
//
// What offer does depends on who is there to answer:
//   - with --force the repair is made on the spot;
//   - without a terminal (agents, CI) nothing changes and the check says how
//     to apply it;
//   - at a terminal the repair is queued for resolve.
type doctorFixes struct {
	force   bool
	pending []doctorFix
}

func newDoctorFixes(force bool) *doctorFixes {
	return &doctorFixes{force: force}
}

// doctorForceHint is the default headless pointer at the repair.
const doctorForceHint = "  Run `entire doctor --force` to apply it."

// offer hands a repair to the run. The returned error is the repair's own, and
// only under --force: a queued repair reports its failure from resolve.
func (f *doctorFixes) offer(w io.Writer, fix doctorFix) error {
	if f.force {
		return fix.apply()
	}
	// Degrade to report-only when there is nobody to ask: an agent or CI run
	// must not be blocked on a prompt, and changing a repo unasked is worse
	// than naming the command that does it.
	if !interactive.CanPromptInteractively() {
		lines := fix.headless
		if lines == nil {
			lines = []string{doctorForceHint}
		}
		for _, line := range lines {
			fmt.Fprintln(w, line)
		}
		return nil
	}
	f.pending = append(f.pending, fix)
	fmt.Fprintln(w, "  Doctor offers this fix below.")
	return nil
}

// resolve asks which of the queued repairs to make and makes them in the order
// the checks found them, which is the order the checks depend on each other
// in. One repair failing does not stop the next: each touches its own state.
// A failure is printed and becomes doctor's error, like a failed check; with
// none, prev is returned unchanged.
func (f *doctorFixes) resolve(cmd *cobra.Command, prev error) error {
	if len(f.pending) == 0 {
		return prev
	}
	pending := f.pending
	f.pending = nil

	w := cmd.OutOrStdout()
	chosen, err := selectDoctorFixes(cmd.Context(), w, pending)
	if err != nil {
		return reportCheckError(cmd, prev, "fix selection", err)
	}
	if len(chosen) == 0 {
		fmt.Fprintln(w, "No fixes applied. Run `entire doctor` again to be asked again.")
		fmt.Fprintln(w)
		return prev
	}
	for _, i := range chosen {
		fix := pending[i]
		fmt.Fprintf(w, "%s:\n", fix.title)
		if err := fix.apply(); err != nil {
			prev = reportCheckError(cmd, prev, fix.title, err)
		}
	}
	if skipped := len(pending) - len(chosen); skipped > 0 {
		fmt.Fprintf(w, "Left %s unapplied. Run `entire doctor` again to be asked again.\n", pluralCount(skipped, "fix", "fixes"))
	}
	fmt.Fprintln(w)
	return prev
}

// selectDoctorFixes asks which of fixes to apply and returns their indexes in
// ascending order. A seam so tests can answer without a terminal.
var selectDoctorFixes = promptDoctorFixes

// promptDoctorFixes asks about a lone fix with a yes/no and about several with
// one list, where every fix that deletes nothing starts selected. Declining,
// aborting (Ctrl+C), context cancellation and a non-interactive environment all
// select nothing with no error.
func promptDoctorFixes(ctx context.Context, w io.Writer, fixes []doctorFix) ([]int, error) {
	if len(fixes) == 1 {
		proceed, err := confirmDoctorFix(ctx, w, fixes[0].title+"?")
		if err != nil || !proceed {
			return nil, err
		}
		return []int{0}, nil
	}
	// huh opens the TTY during form startup regardless of context state, and
	// must never be opened when there is nobody to ask.
	if ctx.Err() != nil || !interactive.CanPromptInteractively() {
		return nil, nil //nolint:nilerr // a cancelled context is a clean skip, not an error
	}

	options, selected := doctorFixOptions(fixes)
	form := NewAccessibleForm(huh.NewGroup(
		huh.NewMultiSelect[int]().
			Title(fmt.Sprintf("Doctor can fix %d issues. Which should it fix?", len(fixes))).
			Description("Space toggles, enter confirms. The ones you leave out stay as they are.").
			Options(options...).
			Value(&selected),
	))
	if err := form.RunWithContext(ctx); err != nil {
		if errors.Is(err, huh.ErrUserAborted) || errors.Is(err, context.Canceled) {
			return nil, nil
		}
		return nil, fmt.Errorf("prompt failed: %w", err)
	}
	slices.Sort(selected)
	return selected, nil
}

// doctorFixOptions builds the picker's rows and its starting selection: every
// fix except the optIn ones, so accepting the list as shown deletes nothing.
func doctorFixOptions(fixes []doctorFix) ([]huh.Option[int], []int) {
	options := make([]huh.Option[int], len(fixes))
	var selected []int
	for i, fix := range fixes {
		options[i] = huh.NewOption(fix.title, i).Selected(!fix.optIn)
		if !fix.optIn {
			selected = append(selected, i)
		}
	}
	return options, selected
}
