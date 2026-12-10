package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/spf13/cobra"
)

// loadUserRedactionHere resolves the user redaction rule set for the current
// repository, or for no repository when there is none.
func loadUserRedactionHere(ctx context.Context) *settings.UserRedaction {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		root = ""
	}
	return settings.LoadUserRedaction(ctx, root)
}

// writeEffectiveRedaction lists the redaction rule sets in effect here with
// their source (repo, user:all, user:repo <key>) and any user_redaction entry
// that was not applied. Silent when the user settings file has no
// user_redaction, so output for everyone else is unchanged. Patterns are
// counted, never printed.
func writeEffectiveRedaction(w io.Writer, s *settings.EntireSettings, user *settings.UserRedaction, indent string) {
	if user.Empty() && len(user.Rejections) == 0 {
		return
	}
	fmt.Fprintf(w, "%sRedaction rules (each set applies in addition to the others):\n", indent)
	fmt.Fprintf(w, "%s  %s\n", indent, s.RepoRedactionSummary())
	for _, line := range user.Summary() {
		fmt.Fprintf(w, "%s  %s\n", indent, line)
	}
	for _, reason := range user.Rejections {
		fmt.Fprintf(w, "%s  ignoring user redaction: %s\n", indent, reason)
	}
	if user.Unloaded != nil {
		fmt.Fprintf(w, "%s  ! commands that send redacted content off this machine (doctor bundle, session intent) refuse to run until this is fixed\n", indent)
	}
}

// checkUserRedaction is doctor's report on the user's redaction rules.
func checkUserRedaction(cmd *cobra.Command) {
	ctx := cmd.Context()
	user := loadUserRedactionHere(ctx)
	if user.Empty() && len(user.Rejections) == 0 {
		return
	}
	s, err := settings.Load(ctx)
	if err != nil {
		s = &settings.EntireSettings{}
	}
	w := cmd.OutOrStdout()
	if user.Unloaded != nil {
		fmt.Fprintln(w, "User redaction rules: NOT ALL APPLIED")
	} else {
		fmt.Fprintln(w, "User redaction rules: OK")
	}
	writeEffectiveRedaction(w, s, user, "  ")
	fmt.Fprintln(w)
}
