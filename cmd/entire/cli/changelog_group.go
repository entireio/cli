package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/changelog"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/mdrender"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/spf13/cobra"
)

func newChangelogCmd() *cobra.Command {
	return newChangelogCmdWithClient(nil)
}

func newChangelogCmdWithClient(client *changelog.Client) *cobra.Command {
	var limit int
	var asJSON bool
	var onlyCLI bool
	var since string
	run := func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if limit <= 0 {
			return errors.New("--limit must be positive")
		}
		if cmd.Flags().Changed("since") {
			if _, err := time.Parse(time.DateOnly, since); err != nil {
				return fmt.Errorf("--since must be a date in YYYY-MM-DD format, got %q", since)
			}
		}
		query := ""
		if len(args) > 0 {
			query = args[0]
		}
		if client == nil {
			var err error
			client, err = changelog.NewClient(nil, "")
			if err != nil {
				return fmt.Errorf("create changelog client: %w", err)
			}
		}
		stop := func(bool) {}
		if !asJSON && !IsAccessibleMode() && interactive.ShouldStyle(cmd.OutOrStdout()) {
			message := "Loading changelog"
			if query != "" {
				message = "Searching changelog"
			}
			stop = startSpinner(cmd.ErrOrStderr(), message)
		}
		entries, err := client.Read(cmd.Context(), limit, query, onlyCLI, since)
		stop(false)
		if err != nil {
			return fmt.Errorf("read product changelog: %w", err)
		}
		return writeChangelog(cmd.OutOrStdout(), entries, asJSON)
	}
	cmd := &cobra.Command{
		Use:     "changelog",
		Short:   "Read Entire product updates",
		Long:    "Read full product announcements from entire.com and CLI releases from GitHub, newest first.\nNo login, Git repository, or Entire setup is required.",
		Example: "  entire changelog\n  entire changelog --limit 10 --json\n  entire changelog search \"git network\"",
		Args:    cobra.NoArgs,
		RunE:    run,
	}
	cmd.PersistentFlags().IntVar(&limit, "limit", 5, "Maximum number of entries (positive integer)")
	cmd.PersistentFlags().BoolVar(&onlyCLI, "only-cli", false, "Show only CLI releases")
	cmd.PersistentFlags().BoolVar(&asJSON, "json", false, "Output full entries as a JSON array")
	cmd.AddCommand(newChangelogSearchCmd(run, &since))
	return cmd
}

func writeChangelog(w io.Writer, entries []changelog.Entry, asJSON bool) error {
	if asJSON {
		if entries == nil {
			entries = []changelog.Entry{}
		}
		if err := json.NewEncoder(w).Encode(entries); err != nil {
			return fmt.Errorf("write changelog JSON: %w", err)
		}
		return nil
	}
	var markdown strings.Builder
	if len(entries) == 0 {
		markdown.WriteString("No changelog entries found.\n")
	}
	for i, entry := range entries {
		if i > 0 {
			markdown.WriteString("\n---\n\n")
		}
		// Entries are server text: strip escape sequences and control runes
		// before they reach the terminal, in both rendered and plain output.
		fmt.Fprintf(&markdown, "# %s\n\n%s · %s\n\n%s\n",
			tuiutil.SanitizeDisplayLine(entry.Title),
			tuiutil.SanitizeDisplayLine(entry.Date),
			tuiutil.SanitizeDisplayLine(entry.URL),
			tuiutil.SanitizeTerminalText(entry.Content))
	}
	output := markdown.String()
	if !IsAccessibleMode() {
		// Source Markdown remains useful if terminal rendering fails.
		if rendered, err := mdrender.RenderForWriter(w, output); err == nil {
			output = rendered
		}
	}
	if _, err := io.WriteString(w, output); err != nil {
		return fmt.Errorf("write changelog: %w", err)
	}
	return nil
}
