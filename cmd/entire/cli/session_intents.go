package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/spf13/cobra"
)

// newSessionIntentsCmd lists what the agent sessions in the current repository
// say they are working on.
func newSessionIntentsCmd() *cobra.Command {
	var jsonFlag, othersFlag, insecureHTTP bool
	cmd := &cobra.Command{
		Use:   "intents",
		Short: "List what active agent sessions in this repository are working on",
		Long: `List the intents of agent sessions in the current repository heard from
within the last day, as their agents stated them. Each line shows the agent,
session, branch and owner, when the session was last seen (it reports in at
most every 15 minutes, from its tool calls and the start and end of each turn)
and when it stated its intent. Ended sessions are not listed. Sessions publish an intent unless it is
turned off (entire configure --session-intent=false). With --others the
session running this command is left out, when Entire can tell which one it is.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			forge, owner, repo, err := gitremote.ResolveRemoteRepo(ctx, "origin")
			if err != nil {
				return fmt.Errorf("resolve origin: %w", err)
			}
			client, repoID, err := newTrailAPIClient(ctx, insecureHTTP, forge, owner, repo)
			switch {
			case errors.Is(err, auth.ErrNotLoggedIn):
				return fmt.Errorf("not logged in (run 'entire login' first): %w", err)
			case err != nil:
				return fmt.Errorf("open %s/%s on Entire: %w", owner, repo, err)
			}
			rows, err := listSessionIntents(ctx, client, repoID)
			if err != nil {
				return err
			}
			if rows == nil {
				rows = []sessionIntentRow{}
			}
			othersOnly := false
			if othersFlag {
				rows, othersOnly = withoutCallerSession(rows, strategy.ResolveCallerSession(ctx))
				if !othersOnly {
					fmt.Fprintln(cmd.ErrOrStderr(), "Could not tell which session is calling, so every session is listed.")
				}
			}
			out := cmd.OutOrStdout()
			if jsonFlag {
				return printJSON(out, sessionIntentList{SessionIntents: rows})
			}
			writeSessionIntents(out, forge+"/"+owner+"/"+repo, rows, othersOnly)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Print the intents as JSON")
	cmd.Flags().BoolVar(&othersFlag, "others", false, "Leave out the session running this command, when Entire can tell which one it is")
	addInsecureHTTPAuthFlag(cmd, &insecureHTTP)
	return cmd
}

// withoutCallerSession leaves out the row of the session running this
// command, and reports whether that session was identified. Only an
// identified caller removes a row: the weaker resolutions name a guess, and
// hiding a guessed session would hide someone else's work. A row's session ID
// is the agent's own, the same ID the caller resolves to.
func withoutCallerSession(rows []sessionIntentRow, caller strategy.ResolvedSession) ([]sessionIntentRow, bool) {
	if !caller.Resolution.IsCaller() || caller.SessionID == "" {
		return rows, false
	}
	others := make([]sessionIntentRow, 0, len(rows))
	for _, row := range rows {
		if row.SessionID != caller.SessionID {
			others = append(others, row)
		}
	}
	return others, true
}

func writeSessionIntents(w io.Writer, repo string, rows []sessionIntentRow, othersOnly bool) {
	if len(rows) == 0 {
		if othersOnly {
			fmt.Fprintf(w, "No other active session intents in %s.\n", repo)
			return
		}
		fmt.Fprintf(w, "No active session intents in %s.\n", repo)
		return
	}
	for i, row := range rows {
		if i > 0 {
			fmt.Fprintln(w)
		}
		// Anyone who can write a session intent sets these fields, so no
		// escape sequence they hold may reach the terminal.
		fmt.Fprintln(w, terminalSafe(row.Intent))
		parts := []string{terminalSafe(row.Agent), terminalSafe(shortSessionIntentID(row.SessionID))}
		if row.Branch != "" {
			parts = append(parts, terminalSafe(row.Branch))
		}
		if who := row.Owner.name(); who != "" {
			parts = append(parts, terminalSafe(who))
		}
		if !row.LastSeenAt.IsZero() {
			parts = append(parts, "seen "+timeAgo(row.LastSeenAt))
		}
		if !row.IntentAt.IsZero() {
			parts = append(parts, "intent "+timeAgo(row.IntentAt))
		}
		fmt.Fprintf(w, "  %s\n", strings.Join(parts, " · "))
	}
}

func shortSessionIntentID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
