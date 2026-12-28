package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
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
	var opts externalImportOptions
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

With --cloud, sessions come from Devin's cloud instead. Without --session that
only lists the ones Devin has for the repository that the remote "origin" names.
It needs DEVIN_API_KEY, the key of a Devin service user that only has the
permission ViewOrgSessions, and DEVIN_ORG_ID in the environment. Entire does not
store the key. Devin's API gives the conversation but no tool calls or changed
files. This follows https://docs.devin.ai/v3-openapi.json and has only run against
a stand-in server, never the real API.

This needs the entire-agent-devin plugin, enabled with
'entire enable --agent devin'.`, agentimport.LookbackDays),
		// Arguments are checked before anything else runs, and so before the key
		// could reach a git that the command starts.
		Args: func(c *cobra.Command, args []string) (err error) {
			if opts.cloudEnv, err = takeDevinCloudEnv(); err != nil {
				return err
			}
			return cobra.NoArgs(c, args)
		},
		RunE: func(c *cobra.Command, _ []string) error {
			// An empty name must not turn into an import of everything.
			if c.Flags().Changed("session") && (len(opts.sessions) == 0 || slices.Contains(opts.sessions, "")) {
				return errors.New("--session needs the ID of a session")
			}
			return runImportExternal(c, devin.AgentName, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Report what would be imported without writing")
	cmd.Flags().StringSliceVar(&opts.sessions, "session", nil, "Import these sessions whole (repeatable)")
	cmd.Flags().BoolVar(&opts.force, "force", false, "Import named sessions without asking")
	cmd.Flags().BoolVar(&opts.cloud, "cloud", false, "List sessions in Devin's cloud, or import those named with --session")
	return cmd
}

type externalImportOptions struct {
	sessions             []string
	dryRun, force, cloud bool
	cloudEnv             []string // the key to the agent's cloud
}

// takeDevinCloudEnv returns what the agent needs to read Devin's cloud, and
// removes the key from this process, so that no other program it starts, such as
// git and its hooks, gets it.
func takeDevinCloudEnv() ([]string, error) {
	const key = "DEVIN_API_KEY"
	value := os.Getenv(key)
	if err := os.Unsetenv(key); err != nil {
		return nil, fmt.Errorf("remove %s from the environment: %w", key, err)
	}
	return []string{key + "=" + value}, nil
}

func runImportExternal(c *cobra.Command, name types.AgentName, opts externalImportOptions) error {
	ctx := c.Context()
	c.SilenceUsage = true
	sessions := opts.sessions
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
	if opts.cloud && !agent.ImportsCloudSessions(ag) {
		return fmt.Errorf("the installed entire-agent-%s cannot import cloud sessions; update it", name)
	}

	// If the reader of our output goes away, as in `| head`, the next write would
	// end the process and leave the transcripts behind. Notify, not Ignore, which
	// git and the agent would inherit.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)

	// Raw transcripts, readable by this user only, for as long as the import runs.
	dir, err := os.MkdirTemp("", "entire-import-")
	if err != nil {
		return fmt.Errorf("create a folder for the transcripts: %w", err)
	}
	defer os.RemoveAll(dir)
	now := time.Now()
	req := agent.ImportSessionsRequest{Since: now.AddDate(0, 0, -agentimport.LookbackDays), SessionIDs: sessions, OutputDir: dir}
	if opts.cloud {
		req.Cloud, req.Env = true, opts.cloudEnv
	}
	resp, err := source.ImportSessions(ctx, req)
	if err != nil {
		return fmt.Errorf("import %s: %w", name, err)
	}
	if opts.cloud && len(sessions) == 0 {
		printCloudSessions(c.OutOrStdout(), string(name), resp)
		return nil
	}

	if len(sessions) > 0 {
		if err := confirmNamedImport(c, opts, resp); err != nil {
			if errors.Is(err, errAttachDeclined) {
				return nil
			}
			return err
		}
	}
	if err := runImport(c, &externalImporter{ag: ag, sessions: resp.Sessions}, agentimport.Options{Now: now, DryRun: opts.dryRun}); err != nil {
		return err
	}
	if !opts.dryRun {
		if !importLoggedIn() { // the import has just said that it is not in the dashboard
			fmt.Fprintln(c.OutOrStdout(), "Git pushes are separate from the dashboard.")
		}
		fmt.Fprintln(c.OutOrStdout(), checkpointDestination(ctx))
	}
	if len(sessions) == 0 {
		printLeftOut(c.OutOrStdout(), string(name), resp)
	} else if len(resp.LeftOut) > 0 {
		return NewSilentError(errors.New("not every named session was imported"))
	}
	return nil
}

const cloudSavedTwice = "If Entire already recorded a session in the cloud, importing it saves it a second time."

func cloudRepository(resp *agent.ImportSessionsResponse) string {
	return tuiutil.SanitizeTerminalLabel(cmp.Or(resp.Repository, "this repository"))
}

// cloudImportWarning says what is about to be saved, and where it goes.
func cloudImportWarning(ctx context.Context, resp *agent.ImportSessionsResponse) []string {
	return []string{
		fmt.Sprintf("This imports %s from the cloud, with messages from at least %s.", pluralSessions(len(resp.Sessions)), pluralCount(max(resp.People, 1), "person", "different people")),
		"The whole conversation is saved, with any names in it. Entire can't see whether a session also worked in other repositories.",
		fmt.Sprintf("Entire asked for sessions of %s. The answer does not say on which Git host that is.", cloudRepository(resp)),
		cloudSavedTwice,
		checkpointDestination(ctx),
	}
}

// confirmNamedImport says which of the named sessions are not imported, and asks
// before the others are saved whole.
func confirmNamedImport(c *cobra.Command, opts externalImportOptions, resp *agent.ImportSessionsResponse) error {
	for _, s := range resp.LeftOut {
		fmt.Fprintf(c.ErrOrStderr(), "Session %s is not imported: the session %s.\n", tuiutil.SanitizeTerminalLabel(s.SessionID), tuiutil.SanitizeTerminalLabel(s.Reason))
	}
	if len(resp.Sessions) == 0 {
		return errors.New("no session was imported")
	}
	if opts.dryRun {
		return nil
	}
	ctx := c.Context()
	warning := []string{fmt.Sprintf("This imports %s.", pluralSessions(len(resp.Sessions))), unreportedSessionWarning, checkpointDestination(ctx)}
	if opts.cloud {
		warning = cloudImportWarning(ctx, resp)
	}
	return confirmAttach(c.OutOrStdout(), c.ErrOrStderr(), warning, opts.force)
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

// printCloudSessions lists what can be imported by name.
func printCloudSessions(w io.Writer, name string, resp *agent.ImportSessionsResponse) {
	line := func(s string) string { return tuiutil.SanitizeTerminalLabel(strings.Join(strings.Fields(s), " ")) }
	fmt.Fprintf(w, "%s of %s in the cloud can be imported by name.\n", pluralSessions(len(resp.Available)), cloudRepository(resp))
	for _, s := range resp.Available {
		day, _, _ := strings.Cut(s.UpdatedAt, "T")
		fmt.Fprintf(w, "  %s  %s  %s\n", line(s.SessionID), line(day), line(s.Title))
	}
	printLeftOutReasons(w, resp)
	fmt.Fprintln(w, cloudSavedTwice)
	fmt.Fprintf(w, "Nothing was imported. To import one: entire import %s --cloud --session <id>\n", name)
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
	printLeftOutReasons(w, resp)
	if turns > 0 || len(resp.LeftOut) > 0 {
		fmt.Fprintf(w, "To import a session whole, name it: entire import %s --session <id>\n", name)
	}
}

func printLeftOutReasons(w io.Writer, resp *agent.ImportSessionsResponse) {
	counts := map[string]int{}
	for _, s := range resp.LeftOut {
		counts[s.Reason]++
	}
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(w, "Left out %s: the session %s.\n", pluralSessions(counts[reason]), tuiutil.SanitizeTerminalLabel(reason))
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
