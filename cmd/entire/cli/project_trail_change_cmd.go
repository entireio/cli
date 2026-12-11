package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

// Branch membership is expressed in repository/branch terms. The backing Change
// IDs stay inside the API adapter and are never accepted as user selectors.
func newTrailLinkCmd() *cobra.Command {
	var status, branch, base, action, key string
	var autoMerge, noAutoMerge bool
	cmd := &cobra.Command{
		Use: "link <trail>", Short: "Link a repository branch to a trail",
		Long: "Link an existing remote branch to a project trail. --branch defaults to the current branch. --base sets the branch the change merges into, for linked and created branches alike; trail show lists each change's base, and trail retarget changes it later. Use --branch-action create to create remote branch work from --base. Existing work and reviews are preserved; a branch belonging to another trail is rejected.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateProjectTrailStatusFlag(cmd, status); err != nil {
				return err
			}
			if err := ensureTrailRepoHasTarget(cmd, strings.TrimSpace(branch) != "", "pass --branch"); err != nil {
				return err
			}
			var err error
			branch, err = resolveTrailBranch(cmd.Context(), branch)
			if err != nil {
				return err
			}
			if err := validateProjectTrailBranch(cmd, branch, action); err != nil {
				return err
			}
			if err := validateProjectTrailSelector(args[0]); err != nil {
				return err
			}
			target, repoID, err := resolveRepositoryProjectTrailTarget(cmd)
			if err != nil {
				return err
			}
			target, err = target.resolveSelector(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			parent, etag, err := target.read(cmd.Context())
			if err != nil {
				return err
			}
			request := projectTrailChangeRequest(status, repoID, branch, base, action)
			request.AutoMerge = declineAutoMerge(noAutoMerge)
			key = projectTrailIdempotencyKey(cmd.ErrOrStderr(), key)
			out, err := linkProjectTrailChange(cmd.Context(), target, request, etag, key)
			if err != nil {
				return fmt.Errorf("link branch (retry with --idempotency-key %s and the same fields): %w", key, err)
			}
			if !jsonRequested(cmd) {
				fmt.Fprintf(cmd.OutOrStdout(), "Linked branch %s to trail #%d\n", tuiutil.SanitizeTerminalLabel(branch), parent.Number)
			}
			autoMergeState := linkAutoMerge(cmd, target, repoID, out)
			if jsonRequested(cmd) {
				result := map[string]any{"trailId": out.TrailID, "repositoryId": out.RepositoryID, "branch": branch}
				if autoMergeState != nil {
					result["autoMerge"] = autoMergeState
				}
				return printJSON(cmd.OutOrStdout(), result)
			}
			return nil
		},
	}
	// Title, description, type, priority, and assignees belong to the trail.
	cmd.Flags().StringVar(&status, cmdStatus, "", "Lifecycle status (open, closed)")
	addProjectTrailCreationFlags(cmd, &branch, &base, &action, &key)
	addAutoMergeCreationFlags(cmd, &autoMerge, &noAutoMerge)
	addJSONFlag(cmd)
	return cmd
}

// declineAutoMerge is the create request's autoMerge for --no-auto-merge:
// false declines the repository default, nil leaves it to the repository.
func declineAutoMerge(decline bool) *bool {
	if !decline {
		return nil
	}
	off := false
	return &off
}

func linkProjectTrailChange(ctx context.Context, target *projectTrailTarget, request api.ChangeCreateRequest, etag, key string) (api.ChangeCreateResponse, error) {
	var out api.ChangeCreateResponse
	if etag == "" {
		return out, errors.New("trail response returned no ETag; refusing an unprotected link")
	}
	if _, err := target.Client.ProjectTrailRequest(ctx, http.MethodPost, target.path()+"/changes", request,
		http.Header{"If-Match": {etag}, "Idempotency-Key": {key}}, &out); err != nil {
		return out, fmt.Errorf("create Change: %w", err)
	}
	if !looksLikeULID(out.ID) || out.TrailID != target.TrailID || out.RepositoryID != request.RepositoryID {
		return out, errors.New("branch link response identity does not match the request")
	}
	return out, nil
}

func newTrailUnlinkCmd() *cobra.Command {
	var branch string
	cmd := &cobra.Command{
		Use: "unlink [<trail>]", Short: "Unlink a repository branch without deleting its work",
		Long: "Remove the selected repository/branch from a trail. The branch, code, reviews, and sessions are preserved. A trail with one open change unlinks it; with several, they are listed for you to pass one as <repo>/<number> or select with --branch.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			selected, err := resolveProjectTrailWorkingContext(cmd, projectTrailSelector(args), branch, false)
			if err != nil {
				return err
			}
			if selected.ETag == "" {
				return errors.New("trail read returned no ETag; refusing an unprotected unlink")
			}
			if _, err := selected.Target.Client.ProjectTrailRequest(cmd.Context(), http.MethodDelete,
				selected.Target.path()+"/changes/"+url.PathEscape(selected.Work.ID), nil,
				http.Header{"If-Match": {selected.ETag}}, nil); err != nil {
				return fmt.Errorf("unlink branch: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Unlinked %s; branch and work preserved\n", selected.description())
			return nil
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", "Select the repository branch to unlink")
	return cmd
}
