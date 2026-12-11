package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/trail"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/entireio/cli/internal/coreapi"
)

// publishesLocalBranch reports whether create pushes a branch from this clone,
// the only case where there is a local branch to check out afterwards.
func publishesLocalBranch(cmd *cobra.Command, change api.ChangeCreateRequest) bool {
	return change.BranchName != "" && change.BranchAction == trailBranchActionLink && trailRepoFlag(cmd) == ""
}

func createRepositoryScopedProjectTrail(cmd *cobra.Command, request api.ProjectTrailCreateRequest, change api.ChangeCreateRequest, key string) (api.ProjectTrail, []string, error) {
	target, repoID, err := resolveRepositoryProjectTrailTarget(cmd)
	if err != nil {
		return api.ProjectTrail{}, nil, err
	}
	request.RepositoryIDs = []string{repoID}
	change.RepositoryID = repoID
	// Before publishing a branch for it: the server refuses a trail for a
	// repository with Trails off, and the branch would be left behind.
	// The enablement cache has one slot, for the current checkout, so only a
	// create in it records the answer.
	if err := requireTrailsEnabledForCreate(cmd.Context(), target.Client, repoID, target.RepoRef, trailRepoFlag(cmd) == ""); err != nil {
		return api.ProjectTrail{}, nil, err
	}
	out, etag, err := projectTrailForBase(cmd.Context(), *target, change)
	if err != nil {
		return api.ProjectTrail{}, nil, err
	}
	published := ""
	if publishesLocalBranch(cmd, change) {
		if err := publishProjectTrailBranch(cmd, change.BranchName); err != nil {
			return api.ProjectTrail{}, nil, err
		}
		published = change.BranchName
	}
	inherited := out.ID != ""
	if !inherited {
		out, etag, err = postRepositoryTrail(cmd, target, request, change.BranchName == "", key, published)
		if err != nil {
			return api.ProjectTrail{}, nil, err
		}
		if change.BranchName == "" {
			return out, nil, nil
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "Created trail #%d (%s); linking branch\n", out.Number, out.ID)
	}
	target.TrailID, target.Number = out.ID, out.Number
	key = projectTrailIdempotencyKey(cmd.ErrOrStderr(), key)
	if _, err := linkProjectTrailChange(cmd.Context(), target, change, etag, key); err != nil {
		retry := projectTrailLinkRetry(cmd, target, change, key)
		if inherited {
			return api.ProjectTrail{}, nil, fmt.Errorf("link stacked Change to trail %s: %w\n%s", out.ID, err, retry)
		}
		return api.ProjectTrail{}, nil, fmt.Errorf("trail %s was created but branch linking did not complete: %w; do not rerun trail create\n%s", out.ID, err, retry)
	}
	var ignored []string
	if inherited {
		for _, name := range []string{"title", projectTrailIntentFlag, projectTrailBodyFlag, "priority", "type", "assignee", "add-assignee"} {
			if cmd.Flags().Changed(name) {
				ignored = append(ignored, "--"+name)
			}
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "Linked branch to base Change's trail #%d (%s).\nWarning: %s did not update the existing Trail. Use entire trail update to edit it.\n", out.Number, out.ID, strings.Join(ignored, ", "))
	}
	out, _, err = target.read(cmd.Context())
	if err != nil {
		linked := "branch linked to trail " + target.TrailID
		if !inherited {
			linked = "trail " + target.TrailID + " was created and branch linked"
		}
		return api.ProjectTrail{}, nil, fmt.Errorf("%s, but reading the result failed: %w; do not rerun trail create", linked, err)
	}
	return out, ignored, nil
}

func postRepositoryTrail(cmd *cobra.Command, target *projectTrailTarget, request api.ProjectTrailCreateRequest, noBranch bool, key, published string) (api.ProjectTrail, string, error) {
	path := target.BasePath + "?" + url.Values{"project_id": {target.ProjectID}}.Encode()
	var headers http.Header
	if noBranch && key != "" {
		headers = http.Header{"Idempotency-Key": {projectTrailIdempotencyKey(cmd.ErrOrStderr(), key)}}
	}
	var out api.ProjectTrail
	etag, err := target.Client.ProjectTrailRequest(cmd.Context(), http.MethodPost, path, request, headers, &out)
	if err != nil {
		if headers != nil {
			return api.ProjectTrail{}, "", fmt.Errorf("create repository-scoped trail (retry with --idempotency-key %s and the same fields): %w", key, err)
		}
		if trailCreateRefused(err) {
			if published != "" {
				return api.ProjectTrail{}, "", fmt.Errorf("create repository-scoped trail: %w; no trail was created, but branch %s was already published and is kept", err, published)
			}
			return api.ProjectTrail{}, "", fmt.Errorf("create repository-scoped trail: %w; no trail was created", err)
		}
		return api.ProjectTrail{}, "", fmt.Errorf("create repository-scoped trail (inspect trails before retrying; creation may have succeeded): %w", err)
	}
	if err := target.validateResponse(out); err != nil {
		return api.ProjectTrail{}, "", err
	}
	return out, etag, nil
}

// finishLocalTrailBranch runs after the created trail is printed. It switches to
// the published branch with --checkout, or names how to reach it otherwise.
// previous is the branch checked out before publishing ("" when detached).
// Git itself refuses a switch that would overwrite local changes; the trail
// already exists then, so the error says so instead of suggesting a rerun.
func finishLocalTrailBranch(cmd *cobra.Command, created api.ProjectTrail, branch, previous string, checkout bool) error {
	if branch == "" || branch == previous {
		return nil
	}
	ctx := cmd.Context()
	if !checkout {
		fmt.Fprintf(cmd.ErrOrStderr(), "Next: %s\n", trailBranchNextStep(ctx, branch))
		return nil
	}
	shown := tuiutil.SanitizeTerminalText(branch)
	if err := CheckoutBranch(ctx, branch); err != nil {
		// A failing post-checkout hook makes git exit non-zero after HEAD moved;
		// telling the user to switch again would be wrong.
		if now, headErr := GetCurrentBranch(ctx); headErr == nil && now == branch {
			return fmt.Errorf("trail #%d was created and switched to %s, but git reported an error: %w; do not rerun trail create", created.Number, shown, err)
		}
		return fmt.Errorf("trail #%d was created; %w; %s; do not rerun trail create", created.Number, err, gitSwitchInstruction(branch))
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Switched to branch %s\n", shown)
	return nil
}

// refuseCheckoutHeldElsewhere stops --checkout before anything is created:
// git refuses to check out a branch another worktree holds.
func refuseCheckoutHeldElsewhere(ctx context.Context, branch string) error {
	path, ok := branchCheckedOutElsewhere(ctx, branch)
	if !ok {
		return nil
	}
	return fmt.Errorf("cannot --checkout %s: it is checked out in worktree %s; nothing was created. Rerun without --checkout and continue in that worktree",
		tuiutil.SanitizeTerminalText(branch), tuiutil.SanitizeTerminalText(path))
}

// trailBranchNextStep names how to reach branch: the worktree that already has
// it checked out (git switch would refuse), or the switch command.
func trailBranchNextStep(ctx context.Context, branch string) string {
	if path, ok := branchCheckedOutElsewhere(ctx, branch); ok {
		return fmt.Sprintf("continue in worktree %s, where %s is checked out", tuiutil.SanitizeTerminalText(path), tuiutil.SanitizeTerminalText(branch))
	}
	if command, ok := gitSwitchCommand(branch); ok {
		return command
	}
	return hiddenBranchSwitchHint
}

// hiddenBranchSwitchHint replaces a switch command whose branch name would not
// survive display sanitizing: a command built from the sanitized name would
// target a different branch, or one that does not exist.
const hiddenBranchSwitchHint = "switch to the new branch with git switch; its name contains characters that are not shown"

// gitSwitchInstruction is the sentence an error ends with to send the user to branch.
func gitSwitchInstruction(branch string) string {
	if command, ok := gitSwitchCommand(branch); ok {
		return "run `" + command + "`"
	}
	return hiddenBranchSwitchHint
}

// gitSwitchCommand is the copy-paste command that switches to branch. Git
// allows shell metacharacters in branch names, so anything beyond a plain name
// is quoted for the user's shell, as the link retry hint does. It reports false
// when display sanitizing would change the name, so no command is runnable.
func gitSwitchCommand(branch string) (string, bool) {
	if tuiutil.SanitizeTerminalText(branch) != branch {
		return "", false
	}
	// A plain name stays unquoted so the common hint reads naturally.
	if strings.Trim(branch, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-") != "" {
		branch = quoteForUserShell(branch)
	}
	return "git switch " + branch, true
}

// Repository access supplies placement and ownership without project inspection.
func resolveRepositoryProjectTrailTarget(cmd *cobra.Command) (*projectTrailTarget, string, error) {
	ctx, cancel := context.WithTimeout(cmd.Context(), requiredCellResolveTimeout)
	defer cancel()
	forge, owner, repo, err := resolveTrailRepoOrRemote(ctx, trailRepoFlag(cmd))
	if err != nil {
		return nil, "", err
	}
	host, project, err := trailProjectReferenceOr(cmd, forge, owner)
	if err != nil {
		return nil, "", err
	}
	if host != forge || !strings.EqualFold(project, owner) {
		return nil, "", errors.New("--project must match the scoped repository's namespace")
	}
	client, repoID, err := newTrailAPIClient(ctx, trailInsecureHTTP(cmd), forge, owner, repo)
	if err != nil {
		return nil, "", renderDataAPIAuthError(ctx, cmd.ErrOrStderr(), owner+"/"+repo, err)
	}
	core, err := newCellCoreClient()
	if err != nil {
		return nil, "", renderDataAPIAuthError(ctx, cmd.ErrOrStderr(), owner+"/"+repo, err)
	}
	repository, err := core.GetRepo(ctx, coreapi.GetRepoParams{RepoId: repoID})
	if err != nil {
		return nil, "", renderDataAPIAuthError(ctx, cmd.ErrOrStderr(), owner+"/"+repo, fmt.Errorf("resolve repository ownership: %w", err))
	}
	if repository == nil || repository.Response.ID != repoID || !looksLikeULID(repoID) {
		return nil, "", errors.New("repository response identity does not match the request")
	}
	if err := checkTrailProjectPin(cmd.Context(), repository.Response.OwningProjectId); err != nil {
		return nil, "", err
	}
	target, err := projectTrailTargetForReference(api.TrailParentReference{
		ProjectID: repository.Response.OwningProjectId, Host: host, Project: project,
	})
	if err != nil {
		return nil, "", err
	}
	target.Client = client
	target.RepoRef = forge + "/" + owner + "/" + repo
	return target, repoID, nil
}

// trailCreateSettingsTimeout bounds the Trails-setting read before create.
// The read is advisory, so a slow cell falls through to the create itself.
const trailCreateSettingsTimeout = 5 * time.Second

// requireTrailsEnabledForCreate refuses a create for a repository whose Trails
// setting is off, naming the setting, and records the answer in the
// current checkout's enablement cache when it is that repository's. The read is best effort: when it fails or reports no
// setting, the create goes ahead and the server gives its own answer.
// repoRef is the repository as <forge>/<owner>/<repo>; cacheLocal says it is
// the current checkout's repository, whose cache slot may take the answer.
func requireTrailsEnabledForCreate(ctx context.Context, client *api.Client, repoID, repoRef string, cacheLocal bool) error {
	readCtx, cancel := context.WithTimeout(ctx, trailCreateSettingsTimeout)
	defer cancel()
	enabled, known, err := client.RepoTrailsEnabled(readCtx, repoID)
	if err != nil {
		logging.Debug(ctx, "trail create: repository settings read failed", "error", err.Error())
		return nil
	}
	if !known || enabled {
		return nil
	}
	if cacheLocal {
		saveTrailsEnabledForRepoBestEffort(ctx, false)
	}
	return fmt.Errorf("trails are not enabled for %s; an admin can turn them on in the repository's Settings > Trails on entire.com. Nothing was created or pushed", repoRef)
}

// trailCreateRefused reports a create the server rejected outright, so
// nothing was created. Excluded are a timeout or rate limit, which may still
// have been applied or be worth retrying, and a conflict, which an
// idempotency-key replay can return while the first request created a trail.
func trailCreateRefused(err error) bool {
	var httpErr *api.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch code := httpErr.StatusCode; code {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return false
	default:
		return code >= 400 && code < 500
	}
}

func projectTrailForBase(ctx context.Context, target projectTrailTarget, change api.ChangeCreateRequest) (api.ProjectTrail, string, error) {
	base := strings.TrimPrefix(change.Base, "refs/heads/")
	if change.BranchName == "" || base == "" || base == strings.TrimPrefix(change.BranchName, "refs/heads/") {
		return api.ProjectTrail{}, "", nil
	}
	path, err := api.RepoChangesPath(change.RepositoryID)
	if err != nil {
		return api.ProjectTrail{}, "", fmt.Errorf("resolve repository Changes: %w", err)
	}
	options := trailLookupOptions{Statuses: []trail.Status{trail.StatusOpen, trail.StatusDraft}, RequireComplete: true}
	below, err := findTrailWithOptionsAtPath(ctx, target.Client, path, options, func(candidate api.TrailResource) bool {
		return candidate.Branch == base && (candidate.Status == string(trail.StatusOpen) || candidate.Status == string(trail.StatusDraft))
	})
	if err != nil {
		return api.ProjectTrail{}, "", fmt.Errorf("find base Change: %w", err)
	}
	if below == nil {
		return api.ProjectTrail{}, "", nil
	}
	if below.Parent == nil || !looksLikeULID(below.Parent.ID) {
		return api.ProjectTrail{}, "", errors.New("base Change has no discoverable Trail in this project")
	}
	if below.Parent.ProjectID != target.ProjectID {
		return api.ProjectTrail{}, "", nil
	}
	target.TrailID = below.Parent.ID
	parent, etag, err := target.read(ctx)
	if err != nil {
		return api.ProjectTrail{}, "", fmt.Errorf("read base Change's Trail: %w", err)
	}
	if parent.Status == string(trail.StatusClosed) {
		return api.ProjectTrail{}, "", nil
	}
	return parent, etag, nil
}
