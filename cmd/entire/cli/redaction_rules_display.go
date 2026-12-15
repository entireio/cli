package cli

import (
	"fmt"
	"io"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/spf13/cobra"
)

// writeEffectiveRedaction lists the redaction rule sets in effect here with
// their source (repo, user:all, user:repo <key>) and any user_redaction entry
// that was not applied. Silent when the user settings file has no
// user_redaction, so output for everyone else is unchanged. Patterns are
// counted, never printed.
func writeEffectiveRedaction(w io.Writer, s *settings.EntireSettings, user *settings.UserRedaction, indent string) {
	writeRedactionRuleSets(w, s.RepoRedactionSummary(), user, indent)
}

// writeRedactionRuleSets is writeEffectiveRedaction with the repository's
// line given, so doctor can report repository settings that failed to load
// instead of describing them as built-in rules only.
func writeRedactionRuleSets(w io.Writer, repo settings.RedactionRuleSetSummary, user *settings.UserRedaction, indent string) {
	if user.Empty() && len(user.Rejections) == 0 {
		return
	}
	fmt.Fprintf(w, "%sRedaction rules (each set applies in addition to the others):\n", indent)
	for _, set := range append([]settings.RedactionRuleSetSummary{repo}, user.Summary()...) {
		fmt.Fprintf(w, "%s  %s: %s\n", indent, set.Source, set.Rules)
	}
	for _, reason := range user.Rejections {
		fmt.Fprintf(w, "%s  ignoring user redaction: %s\n", indent, tuiutil.SanitizeDisplayText(reason))
	}
	if user.Unloaded != nil {
		fmt.Fprintf(w, "%s  ! commands that send redacted content off this machine (doctor bundle, session intent) refuse to run until this is fixed\n", indent)
	}
}

// redactionStatusJSON is `entire status --json`'s view of the redaction rule
// sets in effect, mirroring writeEffectiveRedaction.
type redactionStatusJSON struct {
	RuleSets []settings.RedactionRuleSetSummary `json:"rule_sets"`
	// Rejections are user_redaction parts that were not applied, one reason
	// each, including a scanner a user entry tried to turn off.
	Rejections []string `json:"rejections,omitempty"`
	// Unloaded is set when a user rule is not in effect, so commands that
	// send redacted content off the machine refuse to run.
	Unloaded string `json:"unloaded,omitempty"`
}

// effectiveRedaction is the rule sets in effect here, or nil when the user
// settings file has no user_redaction (status output is then unchanged).
func effectiveRedaction(s *settings.EntireSettings, user *settings.UserRedaction) *redactionStatusJSON {
	if user.Empty() && len(user.Rejections) == 0 {
		return nil
	}
	out := &redactionStatusJSON{
		RuleSets:   append([]settings.RedactionRuleSetSummary{s.RepoRedactionSummary()}, user.Summary()...),
		Rejections: user.Rejections,
	}
	if user.Unloaded != nil {
		out.Unloaded = user.Unloaded.Error()
	}
	return out
}

// checkUserRedaction is doctor's report on the user's redaction rules.
func checkUserRedaction(cmd *cobra.Command) {
	ctx := cmd.Context()
	user := settings.LoadUserRedactionHere(ctx)
	if user.Empty() && len(user.Rejections) == 0 {
		return
	}
	repo := settings.RedactionRuleSetSummary{Source: settings.RedactionRuleSetSourceRepo}
	if s, err := settings.Load(ctx); err != nil {
		repo.Rules = fmt.Sprintf("not listed, repository settings failed to load (%v)", err)
	} else {
		repo = s.RepoRedactionSummary()
	}
	w := cmd.OutOrStdout()
	switch {
	case user.Unloaded != nil:
		fmt.Fprintln(w, "User redaction rules: NOT ALL APPLIED")
	case user.Ignored != nil:
		fmt.Fprintln(w, "User redaction rules: NOT APPLIED (user settings file is a symlink)")
	default:
		fmt.Fprintln(w, "User redaction rules: OK")
	}
	writeRedactionRuleSets(w, repo, user, "  ")
	fmt.Fprintln(w)
}
