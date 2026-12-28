package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agentimport"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

func newImportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "import",
		Short:  "Import pre-existing agent history into Entire (experimental)",
		Hidden: true,
	}
	// One subcommand per registered importer, so adding an agent is just a new
	// agentimport.Importer registration — no command wiring needed here.
	for _, imp := range agentimport.All() {
		cmd.AddCommand(newImportAgentCmd(imp))
	}
	cmd.AddCommand(newImportDevinCmd())
	return requireSubcommand(cmd)
}

func newImportAgentCmd(imp agentimport.Importer) *cobra.Command {
	var pathFlag string
	var dryRun bool
	var sessions []string

	cmd := &cobra.Command{
		Use:   imp.Name(),
		Short: fmt.Sprintf("Import existing %s transcripts as read-only checkpoints", imp.AgentType()),
		Long: fmt.Sprintf(`Import pre-existing %s transcripts for this repo (the past month) as
read-only checkpoints. Imported history is searchable and explainable, but
read-only: imported sessions cannot be resumed.

Import needs a commit to anchor imported sessions to, so it fails — including
with --dry-run — in a repository with no resolvable commit.`, imp.AgentType()),
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runImport(c, imp, agentimport.Options{OverridePath: pathFlag, SessionFilter: sessions, Now: time.Now(), DryRun: dryRun})
		},
	}
	cmd.Flags().StringVar(&pathFlag, "path", "", "Override the transcript directory to import from")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report what would be imported without writing")
	cmd.Flags().StringSliceVar(&sessions, "session", nil, "Import only these session IDs (repeatable)")
	return cmd
}

// runImport imports what imp finds into the current repository and reports it.
// The caller sets which sessions; the rest of opts is filled here.
func runImport(c *cobra.Command, imp agentimport.Importer, opts agentimport.Options) error {
	ctx := c.Context()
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

	progress, stopProgress := newImportProgressReporter(c.OutOrStdout(), string(imp.AgentType()))
	opts.RepoRoot = repoRoot
	opts.LinkCommitSHA = linkCommitSHA
	opts.Progress = progress
	opts.ReadRemotes = strategy.CheckpointReadRemotes(ctx)
	opts.RemoteRefLister = ListCheckpointRefsOnRemote
	res, err := agentimport.Run(ctx, repo, imp, opts)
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
	if opts.DryRun {
		verb = "Would import"
	}
	fmt.Fprintf(c.OutOrStdout(), "%s %d turn(s) from %d session(s) (%d already imported).\n",
		verb, res.TurnsImported, res.SessionsScanned, res.TurnsSkipped)
	printCapturedSessionsSkipped(c.OutOrStdout(), res)
	// A dry run writes nothing locally, so there is nothing to sync.
	if !opts.DryRun {
		warnIfImportNotSynced(c.OutOrStdout(), res.TurnsImported > 0 || res.TurnsSkipped > 0)
	}
	return nil
}

// printCapturedSessionsSkipped names the sessions import left out because
// Entire captured them live, so their checkpoints already hold those turns.
func printCapturedSessionsSkipped(w io.Writer, res agentimport.Result) {
	if res.SessionsCaptured > 0 {
		fmt.Fprintf(w, "Skipped %d session(s) Entire already captured.\n", res.SessionsCaptured)
	}
}
