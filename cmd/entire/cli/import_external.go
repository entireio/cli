package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/agentimport"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/review/devin"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

// newImportDevinCmd imports Devin sessions, which the external agent hands over.
// The command is there without it, so that it can say what is missing.
func newImportDevinCmd() *cobra.Command {
	var dryRun, force bool
	var sessions []string
	cmd := &cobra.Command{
		Use:   devin.AgentName,
		Short: "Import existing Devin sessions as read-only checkpoints",
		Long: fmt.Sprintf(`Import Devin sessions from this machine (the past %d days) as read-only
checkpoints. Imported history is searchable and explainable, but read-only:
imported sessions cannot be resumed.

Devin keeps one folder for a session and not where each part of it was written.
So only sessions whose folder is this repository are imported, and of those only
the turns that edited files here and nowhere else. The rest is counted.

Name a session with --session to import all of it, whatever its age. That is
refused if it edited files in another folder. Otherwise Entire asks first, because
the session may have done other things elsewhere. Without a terminal, --force says
that the user agreed.

This needs the entire-agent-devin plugin, enabled with
'entire enable --agent devin'.`, agentimport.LookbackDays),
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			// An empty name must not turn into an import of everything.
			if c.Flags().Changed("session") && (len(sessions) == 0 || slices.Contains(sessions, "")) {
				return errors.New("--session needs the ID of a session")
			}
			return runImportExternal(c, devin.AgentName, sessions, dryRun, force)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report what would be imported without writing")
	cmd.Flags().StringSliceVar(&sessions, "session", nil, "Import these sessions whole (repeatable)")
	cmd.Flags().BoolVar(&force, "force", false, "Import named sessions without asking")
	return cmd
}

func runImportExternal(c *cobra.Command, name types.AgentName, sessions []string, dryRun, force bool) error {
	ctx := c.Context()
	c.SilenceUsage = true
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		fmt.Fprintln(c.ErrOrStderr(), "Not a git repository. Run 'entire enable' from within a git repository.")
		return NewSilentError(err)
	}
	external.DiscoverAndRegister(ctx)
	ag, err := agent.Get(name)
	if err != nil {
		return fmt.Errorf("the %s agent is not available: install entire-agent-%s and run 'entire enable --agent %s'", name, name, name)
	}
	source, ok := agent.AsSessionImporter(ag)
	if !ok {
		return fmt.Errorf("the installed entire-agent-%s cannot import sessions; update it", name)
	}

	// Raw transcripts, readable by this user only, for as long as the import runs.
	dir, err := os.MkdirTemp("", "entire-import-")
	if err != nil {
		return fmt.Errorf("create a folder for the transcripts: %w", err)
	}
	defer os.RemoveAll(dir)
	now := time.Now()
	resp, err := source.ImportSessions(ctx, agent.ImportSessionsRequest{
		Since: now.AddDate(0, 0, -agentimport.LookbackDays), SessionIDs: sessions, OutputDir: dir,
	})
	if err != nil {
		return fmt.Errorf("import %s: %w", name, err)
	}

	if len(sessions) > 0 {
		for _, s := range resp.LeftOut {
			fmt.Fprintf(c.ErrOrStderr(), "Session %s is not imported: the session %s.\n", tuiutil.SanitizeTerminalLabel(s.SessionID), tuiutil.SanitizeTerminalLabel(s.Reason))
		}
		if len(resp.Sessions) == 0 {
			return errors.New("no session was imported")
		}
		if !dryRun {
			warning := []string{fmt.Sprintf("This imports %s.", pluralSessions(len(resp.Sessions))), unreportedSessionWarning, checkpointDestination(ctx)}
			if err := confirmAttach(c.OutOrStdout(), c.ErrOrStderr(), warning, force); err != nil {
				if errors.Is(err, errAttachDeclined) {
					return nil
				}
				return err
			}
		}
	}
	if err := runImport(c, &externalImporter{ag: ag, sessions: resp.Sessions}, agentimport.Options{Now: now, DryRun: dryRun}); err != nil {
		return err
	}
	if !dryRun {
		fmt.Fprintln(c.OutOrStdout(), checkpointDestination(ctx))
	}
	if len(sessions) == 0 {
		printLeftOut(c.OutOrStdout(), string(name), resp)
	} else if len(resp.LeftOut) > 0 {
		return NewSilentError(errors.New("not every named session was imported"))
	}
	return nil
}

// checkpointDestination says where new checkpoints go, as far as it is known
// before a push.
func checkpointDestination(ctx context.Context) string {
	if held, err := strategy.CheckpointsHeldForManualPush(ctx); held || err != nil {
		return "The checkpoints stay on this machine until you upload them with 'entire checkpoint push'."
	}
	remote, err := strategy.ResolveCheckpointSyncRemote(ctx)
	if err != nil {
		return "Entire can't tell where the checkpoints go with your next git push: " + err.Error()
	}
	target, disabled, err := strategy.CheckpointPushTarget(ctx, remote.Name)
	switch {
	case disabled:
		return "The checkpoints stay on this machine: pushing sessions is turned off."
	case err != nil:
		return "Entire can't tell where the checkpoints go with your next git push: " + err.Error()
	case target == "":
		return "The checkpoints stay on this machine until the repository has a remote. Then they go there with your next git push."
	}
	if target == remote.Name {
		if urls, err := gitremote.GetPushURLs(ctx, target); err == nil {
			for i, url := range urls {
				urls[i] = gitremote.RedactURLOrPath(url)
			}
			target += " (" + strings.Join(urls, ", ") + ")"
		}
	} else {
		target = gitremote.RedactURLOrPath(target)
	}
	return "Your next git push sends the checkpoints to " + target + ", for everyone who can read it."
}

// printLeftOut says what a bulk import left out and how to import it.
func printLeftOut(w io.Writer, name string, resp *agent.ImportSessionsResponse) {
	turns := 0
	for _, s := range resp.Sessions {
		turns += s.TurnsLeftOut
	}
	if turns > 0 {
		fmt.Fprintf(w, "Left out %s that did not edit files in this repository only.\n", pluralCount(turns, "turn", "turns"))
	}
	counts := map[string]int{}
	for _, s := range resp.LeftOut {
		counts[s.Reason]++
	}
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(w, "Left out %s: the session %s.\n", pluralSessions(counts[reason]), tuiutil.SanitizeTerminalLabel(reason))
	}
	if turns > 0 || len(counts) > 0 {
		fmt.Fprintf(w, "To import a session whole, name it: entire import %s --session <id>\n", name)
	}
}

// externalImporter gives agentimport the sessions that an external agent wrote.
type externalImporter struct {
	ag       agent.Agent
	sessions []agent.ImportedSession
}

func (i *externalImporter) Name() string               { return string(i.ag.Name()) }
func (i *externalImporter) AgentType() types.AgentType { return i.ag.Type() }

// Discover returns all sessions: the agent was asked for those of this repository.
func (i *externalImporter) Discover(string, string, time.Time, []string) ([]agentimport.SessionFile, error) {
	files := make([]agentimport.SessionFile, 0, len(i.sessions))
	for _, s := range i.sessions {
		files = append(files, agentimport.SessionFile{Path: s.SessionFile, SessionID: s.SessionID})
	}
	return files, nil
}

func (i *externalImporter) SplitTurns(sf agentimport.SessionFile, full []byte) ([]agentimport.Turn, error) {
	lines := bytes.Count(full, []byte("\n"))
	for _, s := range i.sessions {
		if s.SessionID != sf.SessionID {
			continue
		}
		turns := make([]agentimport.Turn, 0, len(s.Turns))
		for _, t := range s.Turns {
			if t.LineEnd > lines {
				return nil, fmt.Errorf("turn %s ends at line %d of %d", t.ID, t.LineEnd, lines)
			}
			turns = append(turns, agentimport.Turn{
				LineStart: t.LineStart, LineEnd: t.LineEnd, UUID: t.ID,
				Prompt: t.Prompt, Model: t.Model, CreatedAt: t.CreatedAt, Tokens: t.TokenUsage,
			})
		}
		return turns, nil
	}
	return nil, nil
}
