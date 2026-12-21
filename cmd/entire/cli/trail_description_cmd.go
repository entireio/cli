package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/entireio/cli/internal/coreapi"
)

const (
	trailDescriptionBodyFlag      = "body"
	trailDescriptionBodyFileFlag  = "body-file"
	trailDescriptionIfMatchFlag   = "if-match"
	trailDescriptionOverwriteFlag = "overwrite"
)

// newTrailDescriptionCmd groups reading and replacing one Change's own
// description: the Markdown on its page, not the parent Trail's intent,
// which `trail update --intent` edits for every repository at once.
func newTrailDescriptionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "description",
		Short: "Show or set a change's description (not the trail's intent)",
		Long: "A change's description is the Markdown on one repository branch's page within a trail. " +
			"It is separate from the trail's intent, which `entire trail update --intent` edits for the whole trail.\n\n" +
			trailDescriptionSelectorHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newTrailDescriptionShowCmd(), newTrailDescriptionSetCmd())
	return cmd
}

const trailDescriptionSelectorHelp = `<trail> is a project trail number, ID, or <repo>/<number>. Without one, the current
branch's change is used. --repo and --branch select a working context. A trail with
several open changes lists them; pass one as <repo>/<number>.`

func newTrailDescriptionShowCmd() *cobra.Command {
	var branch string
	cmd := &cobra.Command{
		Use:   trailShowUse,
		Short: "Show a change's description",
		Long: "Show the selected change's description as plain text. --json adds the editor document and the etag " +
			"to pass to `trail description set --if-match`.\n\n" + trailDescriptionSelectorHelp,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			selected, err := resolveProjectTrailWorkingContext(cmd, projectTrailSelector(args), branch, false)
			if err != nil {
				return err
			}
			doc, err := selected.Client.ChangeBody(cmd.Context(), selected.RepoID, selected.Work.Number)
			if err != nil {
				return fmt.Errorf("%s: %w", selected.description(), err)
			}
			if jsonRequested(cmd) {
				return printJSON(cmd.OutOrStdout(), newChangeDescriptionJSON(selected, doc, true))
			}
			w := cmd.OutOrStdout()
			text := strings.TrimSpace(doc.TextSnapshot)
			if text == "" {
				fmt.Fprintf(w, "%s has no description\n", selected.description())
				return nil
			}
			fmt.Fprintf(w, "Description of %s:\n%s\n", selected.description(), tuiutil.SanitizeTerminalText(text))
			return nil
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", "Select the repository branch whose change to show")
	addJSONFlag(cmd)
	return cmd
}

func newTrailDescriptionSetCmd() *cobra.Command {
	var branch, body, bodyFile, ifMatch string
	var overwrite bool
	cmd := &cobra.Command{
		Use:   "set [<trail>] (--body <markdown> | --body-file <path|->)",
		Short: "Replace a change's description",
		Long: "Replace the selected change's description with Markdown, from --body or --body-file (- reads stdin). " +
			"--body= clears it. The trail's intent is not changed.\n\n" +
			"A change without a description is set directly. To replace an existing one, pass the etag from " +
			"`trail description show --json` with --if-match, which refuses the write if the description changed " +
			"since, or pass --overwrite to replace it regardless.\n\n" + trailDescriptionSelectorHelp,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			markdown, err := trailDescriptionMarkdown(cmd, body, bodyFile)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed(trailDescriptionIfMatchFlag) && strings.TrimSpace(ifMatch) == "" {
				return errors.New("--if-match must not be empty; pass the etag from `entire trail description show --json`")
			}
			selected, err := resolveProjectTrailWorkingContext(cmd, projectTrailSelector(args), branch, false)
			if err != nil {
				return err
			}
			publicID, err := descriptionRepoID(cmd.Context(), selected.RepoID)
			if err != nil {
				return err
			}
			doc, err := selected.Client.PutChangeBody(cmd.Context(), publicID, selected.Work.Number,
				api.ChangeBodyPutRequest{Markdown: markdown, Overwrite: overwrite}, ifMatch)
			if err != nil {
				return explainChangeDescriptionWriteError(selected, err)
			}
			if jsonRequested(cmd) {
				return printJSON(cmd.OutOrStdout(), newChangeDescriptionJSON(selected, doc, false))
			}
			verb := "Set"
			if strings.TrimSpace(markdown) == "" {
				verb = "Cleared"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s the description of %s\n", verb, selected.description())
			return nil
		},
	}
	cmd.Flags().StringVarP(&body, trailDescriptionBodyFlag, "m", "", "New description in Markdown (--body= clears it)")
	cmd.Flags().StringVar(&bodyFile, trailDescriptionBodyFileFlag, "", "Read the new description from a Markdown file, or - for stdin")
	cmd.Flags().StringVar(&ifMatch, trailDescriptionIfMatchFlag, "", "Only replace the description if its `etag` still matches (from trail description show --json)")
	cmd.Flags().BoolVar(&overwrite, trailDescriptionOverwriteFlag, false, "Replace an existing description without checking its etag")
	cmd.Flags().StringVar(&branch, "branch", "", "Select the repository branch whose change to update")
	cmd.MarkFlagsOneRequired(trailDescriptionBodyFlag, trailDescriptionBodyFileFlag)
	cmd.MarkFlagsMutuallyExclusive(trailDescriptionBodyFlag, trailDescriptionBodyFileFlag)
	cmd.MarkFlagsMutuallyExclusive(trailDescriptionIfMatchFlag, trailDescriptionOverwriteFlag)
	addJSONFlag(cmd)
	return cmd
}

// trailDescriptionMarkdown reads the new description from --body or
// --body-file, refusing one over the server's limit before anything is sent.
func trailDescriptionMarkdown(cmd *cobra.Command, body, bodyFile string) (string, error) {
	if !cmd.Flags().Changed(trailDescriptionBodyFileFlag) {
		if len(body) > api.ChangeDescriptionMaxBytes {
			return "", fmt.Errorf("--body is %d bytes; a change description is limited to %d bytes", len(body), api.ChangeDescriptionMaxBytes)
		}
		return body, nil
	}
	if strings.TrimSpace(bodyFile) == "" {
		return "", errors.New("--body-file must name a file, or - for stdin")
	}
	var raw []byte
	var err error
	if bodyFile == "-" {
		raw, err = readWithinLimit(cmd.InOrStdin(), api.ChangeDescriptionMaxBytes)
	} else {
		raw, err = readTrailDescriptionFile(bodyFile)
	}
	if err != nil {
		return "", fmt.Errorf("--body-file %s: %w", bodyFile, err)
	}
	return string(raw), nil
}

// readTrailDescriptionFile reads an explicit user-named Markdown file.
func readTrailDescriptionFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path) //nolint:gosec // an explicit path the user named
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	defer f.Close()
	return readWithinLimit(f, api.ChangeDescriptionMaxBytes)
}

// explainChangeDescriptionWriteError turns the body route's precondition
// refusals into the next step: read the description, then set it with its
// etag, or overwrite it on purpose.
func explainChangeDescriptionWriteError(selected *trailWorkingContext, err error) error {
	var refusal *api.HTTPError
	if errors.As(err, &refusal) && refusal.Code == "wrong_cell" {
		return fmt.Errorf("retry the operation against the repository's processing primary: %w", err)
	}
	show := "entire trail description show " + trailDescriptionRetrySelector(selected) + " --json"
	switch {
	case api.IsHTTPErrorStatus(err, http.StatusConflict):
		return fmt.Errorf("%s already has a description; read it with `%s`, then rerun with --if-match <etag> to replace that version, or with --overwrite to replace it regardless: %w",
			selected.description(), show, err)
	case api.IsHTTPErrorStatus(err, http.StatusPreconditionFailed):
		return fmt.Errorf("the description of %s changed since that etag; read it again with `%s`: %w",
			selected.description(), show, err)
	}
	return err
}

// trailDescriptionRetrySelector names the selected change for a hint as
// <repo>/<number> --project <forge>/<project>, the form every retry hint uses.
func trailDescriptionRetrySelector(selected *trailWorkingContext) string {
	change, ok := trailChangeSelectorFor(api.ChangeSummary{Repository: selected.Repo, Number: selected.Work.Number})
	if !ok || selected.Target == nil {
		return "<repo>/<number>"
	}
	return change + " --project " + tuiutil.SanitizeTerminalLabel(selected.Target.Host+"/"+selected.Target.Project)
}

// changeDescriptionJSON is `trail description show|set --json`. Change,
// Project and Trail name the change as other project trail commands do;
// Number is its repository-local number. ETag is what --if-match takes.
type changeDescriptionJSON struct {
	Change      string          `json:"change,omitempty"`
	Project     string          `json:"project,omitempty"`
	Trail       int             `json:"trail,omitempty"`
	Number      int             `json:"number"`
	Branch      string          `json:"branch,omitempty"`
	Text        string          `json:"text"`
	ETag        string          `json:"etag,omitempty"`
	UpdatedAt   string          `json:"updatedAt,omitempty"`
	ContentJSON json.RawMessage `json:"contentJson,omitempty"`
}

func newChangeDescriptionJSON(selected *trailWorkingContext, doc *api.ChangeBodyDocument, withContent bool) changeDescriptionJSON {
	out := changeDescriptionJSON{
		Number: selected.Work.Number, Branch: changeBranchName(selected.Work),
		Text: doc.TextSnapshot, ETag: doc.ETag, UpdatedAt: doc.UpdatedAt,
	}
	out.Change, _ = trailChangeSelectorFor(api.ChangeSummary{Repository: selected.Repo, Number: selected.Work.Number})
	if selected.Target != nil {
		out.Project = selected.Target.Host + "/" + selected.Target.Project
		out.Trail = selected.Parent.Number
	}
	if withContent && !api.RawJSONAbsent(doc.ContentJSON) {
		out.ContentJSON = doc.ContentJSON
	}
	return out
}

// Use the placement to route the request, but the public repository group ID
// to address the write. Prefixing the placement ID would name a different repo.
func descriptionRepoID(ctx context.Context, placement string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, requiredCellResolveTimeout)
	defer cancel()
	client, err := newCellCoreClient()
	if err != nil {
		return "", fmt.Errorf("control plane unavailable: %w", err)
	}
	repo, err := client.GetRepo(ctx, coreapi.GetRepoParams{RepoId: placement})
	if err != nil {
		return "", fmt.Errorf("resolve repository group: %w", err)
	}
	if repo == nil || repo.Response.ID != placement || !looksLikeULID(repo.Response.RepoGroupId.Or("")) {
		return "", errors.New("cannot resolve the selected repository's public group ID")
	}
	return "repo_" + repo.Response.RepoGroupId.Value, nil
}
