package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/spf13/cobra"
)

// newSessionIntentsCmd lists what the agent sessions in the current repository
// say they are working on.
func newSessionIntentsCmd() *cobra.Command {
	var jsonFlag, insecureHTTP bool
	cmd := &cobra.Command{
		Use:   "intents",
		Short: "List what active agent sessions in this repository are working on",
		Long: `List the intents of agent sessions in the current repository heard from
within the last day, as their agents stated them. Each line shows the agent,
session, branch and owner, when the session was last seen (it reports in at
most every 15 minutes, from its tool calls and the start and end of each turn)
and when it stated its intent. Ended sessions are not listed. Sessions publish an intent unless it is
turned off (entire configure --session-intent=false).`,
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
			out := cmd.OutOrStdout()
			if jsonFlag {
				return printJSON(out, sessionIntentList{SessionIntents: rows})
			}
			writeSessionIntents(out, forge+"/"+owner+"/"+repo, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Print the intents as JSON")
	addInsecureHTTPAuthFlag(cmd, &insecureHTTP)
	return cmd
}

func writeSessionIntents(w io.Writer, repo string, rows []sessionIntentRow) {
	if len(rows) == 0 {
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
