package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// writeSessionCopyLines adds to `entire status` the session copies from
// outside this repository waiting to push, why they are held, and why a
// session that committed here got no copy. Nothing when there is none.
func writeSessionCopyLines(ctx context.Context, b *strings.Builder, sty statusStyles) {
	for _, line := range sessionCopyLines(strategy.SessionCopyStatus(ctx)) {
		b.WriteString("\n  ")
		b.WriteString(sty.render(sty.dim, line))
	}
}

// sessionCopyLines renders rep for status and doctor.
func sessionCopyLines(rep strategy.SessionCopyReport) []string {
	var lines []string
	if rep.Queued > 0 {
		switch {
		case !rep.Enabled:
			lines = append(lines, fmt.Sprintf("Session copies: %d local, deleted on the next push (copies are off)", rep.Queued))
		case !rep.Acknowledged:
			lines = append(lines, fmt.Sprintf("Session copies: %d held on this machine; to push them with checkpoints: %s",
				rep.Queued, strategy.SessionCopyShareRemedy))
		default:
			lines = append(lines, fmt.Sprintf("Session copies: %d waiting to push", rep.Queued))
		}
	}
	return append(lines, rep.Notes...)
}

// reportSessionCopies says in `entire doctor` whether sessions started
// outside a repository are copied to the repositories they commit in, and
// what is waiting or stopped in this one.
func reportSessionCopies(cmd *cobra.Command) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	w := cmd.OutOrStdout()
	rep := strategy.SessionCopyStatus(ctx)
	lines := sessionCopyLines(rep)
	if len(lines) == 0 && rep.Copies == 0 {
		return
	}
	switch {
	case rep.SettingErr != nil:
		fmt.Fprintf(w, "Session copies: off, the session_copies setting cannot be read (%v)\n", rep.SettingErr)
	case !rep.Enabled:
		fmt.Fprintln(w, "Session copies: off (marker checkpoints only)")
	case !rep.Acknowledged:
		fmt.Fprintf(w, "Session copies: on, not shared yet (%s)\n", strategy.SessionCopyShareRemedy)
	default:
		fmt.Fprintln(w, "Session copies: on and shared; stop with: entire personal-repo share-copies --off")
	}
	if rep.Copies > 0 {
		fmt.Fprintf(w, "  %d %s from outside this repository copied here\n", rep.Copies, pluralize("session", rep.Copies))
	}
	for _, line := range lines {
		fmt.Fprintf(w, "  %s\n", line)
	}
	fmt.Fprintln(w)
}
