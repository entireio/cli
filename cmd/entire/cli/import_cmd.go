package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agentimport"
	"github.com/entireio/cli/cmd/entire/cli/dispatch"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

func newImportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "import",
		Short:  "Import pre-existing agent history into Entire (experimental)",
		Hidden: true,
		RunE:   func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	// One subcommand per registered importer, so adding an agent is just a new
	// agentimport.Importer registration — no command wiring needed here.
	for _, imp := range agentimport.All() {
		cmd.AddCommand(newImportAgentCmd(imp))
	}
	return cmd
}

func newImportAgentCmd(imp agentimport.Importer) *cobra.Command {
	var pathFlag string
	var dryRun bool
	var sessions []string
	var sinceFlag string
	var allHistory bool

	cmd := &cobra.Command{
		Use:   imp.Name(),
		Short: fmt.Sprintf("Import existing %s transcripts as read-only checkpoints", imp.AgentType()),
		Long: fmt.Sprintf(`Import pre-existing %s transcripts for this repo as read-only
checkpoints. Imported history is searchable and explainable, but read-only:
imported sessions cannot be resumed.

By default import reaches back %d days, by each transcript's last
modification. --since <date|duration> (such as 2026-06-01 or 180d) moves that
bound, and --all imports every transcript that belongs to this repository.
Naming sessions with --session imports them whatever their age. A wider window
is safe to run after a narrower one: turns already imported are skipped.

Import needs a commit to anchor imported sessions to, so it fails — including
with --dry-run — in a repository with no resolvable commit.`, imp.AgentType(), agentimport.LookbackDays),
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ctx := c.Context()
			now := time.Now()
			window, err := resolveImportWindow(now, sinceFlag, allHistory, len(sessions) > 0)
			if err != nil {
				return err
			}
			repoRoot, err := paths.WorktreeRoot(ctx)
			if err != nil {
				c.SilenceUsage = true
				fmt.Fprintln(c.ErrOrStderr(), "Not a git repository. Run 'entire enable' from within a git repository.")
				return NewSilentError(err)
			}
			repo, err := openRepository(ctx)
			if err != nil {
				return fmt.Errorf("open repository: %w", err)
			}
			defer repo.Close()

			// Load repo/user-configured redaction (opt-in PII, custom_redactions,
			// redactor packs) before any checkpoint write. Imported transcripts
			// are redacted with redact.JSONLBytes, which honors this config; without
			// it only always-on secret scanning would run on imported history.
			if err := strategy.EnsureRedactionConfigured(ctx); err != nil {
				return fmt.Errorf("configuring redaction: %w", err)
			}

			linkCommitSHA, err := resolveImportLinkCommitSHA(ctx, repo)
			if err != nil {
				return err
			}
			// Logged so support can tell a stale anchor (origin tip not
			// fetched, so the import anchored to an older commit than the user
			// expects) from a correct one. The resolver logs its rejections;
			// this is the winner, which no rejection records.
			logging.Debug(ctx, "import: resolved link commit", "commit_sha", linkCommitSHA)

			if dryRun {
				fmt.Fprintln(c.OutOrStdout(), describeImportWindow(window))
			}

			progress, stopProgress := newImportProgressReporter(c.OutOrStdout(), string(imp.AgentType()))
			res, err := agentimport.Run(ctx, repo, imp, agentimport.Options{
				RepoRoot: repoRoot, OverridePath: pathFlag, SessionFilter: sessions,
				Now: now, DryRun: dryRun,
				Since: window.since, AllHistory: window.all,
				LinkCommitSHA:   linkCommitSHA,
				Progress:        progress,
				ReadRemotes:     strategy.CheckpointReadRemotes(ctx),
				RemoteRefLister: ListCheckpointRefsOnRemote,
			})
			stopProgress(err == nil)
			if err != nil {
				// Ctrl-C is not a failure: report the partial import (turns
				// already written stay written, and a re-run resumes where
				// this one stopped) instead of a raw "context canceled".
				if errors.Is(err, context.Canceled) {
					c.SilenceUsage = true
					fmt.Fprintf(c.OutOrStdout(), "Import interrupted after %d turn(s). Re-run to finish.\n", res.TurnsImported)
					return NewSilentError(err)
				}
				return fmt.Errorf("import %s: %w", imp.Name(), err)
			}
			verb := "Imported"
			if dryRun {
				verb = "Would import"
			}
			fmt.Fprintf(c.OutOrStdout(), "%s %d turn(s) from %d session(s) (%d already imported).\n",
				verb, res.TurnsImported, res.SessionsScanned, res.TurnsSkipped)
			// A dry run writes nothing locally, so there is nothing to sync.
			if !dryRun {
				warnIfImportNotSynced(c.OutOrStdout(), res.TurnsImported > 0 || res.TurnsSkipped > 0)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&pathFlag, "path", "", "Override the transcript directory to import from")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report what would be imported without writing")
	cmd.Flags().StringSliceVar(&sessions, "session", nil, "Import only these session IDs (repeatable), whatever their age")
	cmd.Flags().StringVar(&sinceFlag, "since", "", fmt.Sprintf("Import transcripts modified since a date or duration, such as 2026-06-01 or 180d (default: the last %d days)", agentimport.LookbackDays))
	cmd.Flags().BoolVar(&allHistory, "all", false, "Import every transcript for this repository, however old")
	cmd.MarkFlagsMutuallyExclusive("since", "all")
	return cmd
}

// importWindow is how far back one `entire import <agent>` run reaches.
type importWindow struct {
	// since is the oldest transcript modification time imported; zero means
	// the default window, unless all is set.
	since time.Time
	all   bool
	// sessionsNamed reports that --session lifted the default window.
	sessionsNamed bool
	now           time.Time
}

// resolveImportWindow turns --since and --all into the window agentimport
// reads. Without either flag the default window applies, except that sessions
// the user named are imported whatever their age: a named session the window
// silently skipped would read as imported.
func resolveImportWindow(now time.Time, since string, all, sessionsNamed bool) (importWindow, error) {
	w := importWindow{all: all, now: now}
	if since != "" {
		parsed, err := dispatch.ParseSinceAtNow(since, now)
		if err != nil {
			return importWindow{}, fmt.Errorf("--since: %w", err)
		}
		if parsed.After(now) {
			return importWindow{}, fmt.Errorf("--since %q is in the future", since)
		}
		w.since = parsed
	}
	if !w.all && w.since.IsZero() && sessionsNamed {
		w.all, w.sessionsNamed = true, true
	}
	return w, nil
}

// describeImportWindow is the dry-run line naming the effective window.
func describeImportWindow(w importWindow) string {
	switch {
	case w.sessionsNamed:
		return "Window: the named sessions, whatever their age"
	case w.all:
		return "Window: all history"
	case !w.since.IsZero():
		return "Window: transcripts modified since " + w.since.Local().Format(time.RFC3339)
	default:
		return fmt.Sprintf("Window: transcripts modified since %s (the last %d days; widen with --since or --all)",
			agentimport.DefaultCutoff(w.now).Local().Format(time.RFC3339), agentimport.LookbackDays)
	}
}
