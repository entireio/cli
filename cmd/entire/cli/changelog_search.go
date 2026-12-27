package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func newChangelogSearchCmd(run func(*cobra.Command, []string) error, since *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "search <query>",
		Short:   "Search the complete product changelog",
		Long:    "Find a case-insensitive literal phrase in titles, descriptions, or full Markdown bodies.\nResults are newest first. Search covers product posts and CLI releases. A no-match search may fetch every published changelog post.",
		Example: "  entire changelog search subagent\n  entire changelog search \"git network\" --limit 10 --json\n  entire changelog search subagent --since 2026-09-01",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return fmt.Errorf("changelog search: %w", err)
			}
			if strings.TrimSpace(args[0]) == "" {
				return errors.New("search query must not be blank")
			}
			return nil
		},
		RunE: run,
	}
	cmd.Flags().StringVar(since, "since", "", "Only search entries published on or after this date (YYYY-MM-DD)")
	return cmd
}
