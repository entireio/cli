package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// The personal repository: the private Entire repository the personal
// checkpoint store uploads to. Sessions started outside any repository write
// their checkpoints to a local bare repository (strategy.WritePersonalCheckpoint);
// `entire personal-repo set` names where they go, and a detached
// `entire personal-repo push` sends them.

// personalRepoPushArgs runs the hidden drain.
var personalRepoPushArgs = []string{personalRepoCmdName, cmdPush, "--background"}

// personalRepoCmdName names the command group.
const personalRepoCmdName = "personal-repo"

// personalStoreBackfillWindowDays is how far back the server hydrates a
// checkpoint ref the first time it sees it (BACKFILL_WINDOW); older ones are
// stored but not indexed.
const personalStoreBackfillWindowDays = 180

// parsePersonalRepoRef reads et/<project>/<repo>, or <project>/<repo>: only an
// Entire repository can hold the personal store, so the shorthand names no
// other forge.
func parsePersonalRepoRef(ref string) (project, repo string, err error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if !strings.HasPrefix(trimmed, nativeCloneForge+"/") {
		trimmed = nativeCloneForge + "/" + trimmed
	}
	project, repo, err = parseNativeCloneRef(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("%q: want et/<project>/<repo>: %w", ref, err)
	}
	return project, repo, nil
}

// personalRepoCheck is what `personal-repo set` learned about a repository.
type personalRepoCheck struct {
	Repo *coreapi.Repo
	// URL is the repository's entire:// URL.
	URL string
	// Shared lists why others can read it: not private, a project the caller's
	// account does not own, or other members. Refused without --allow-shared.
	Shared []string
}

// checkPersonalRepo resolves project/repo and checks it can hold the personal
// store: it exists, the caller can push to it, it has a usable entire:// URL,
// and whether anyone else can read it.
func checkPersonalRepo(ctx context.Context, c *coreapi.Client, project, repoName string) (*personalRepoCheck, error) {
	repo, err := resolveNativeRepo(ctx, c, project, repoName)
	if err != nil {
		return nil, err
	}
	if caps, ok := repo.Capabilities.Get(); !ok || !caps.CanPush {
		return nil, fmt.Errorf("you cannot push to %s/%s", project, repoName)
	}
	url, err := personalRepoURLFor(repo)
	if err != nil {
		return nil, err
	}
	check := &personalRepoCheck{Repo: repo, URL: url}
	if v := repo.Visibility.Or(""); v != "private" {
		check.Shared = append(check.Shared, fmt.Sprintf("the repository is %s, not private", orDash(v)))
	}
	shared, err := personalProjectSharing(ctx, c, repo.OwningProjectId)
	if err != nil {
		return nil, err
	}
	check.Shared = append(check.Shared, shared...)
	return check, nil
}

// personalProjectSharing lists why people other than the caller can read the
// project's repositories: an owner other than the caller's account (an org's
// admins can), or member grants to anyone else.
func personalProjectSharing(ctx context.Context, c *coreapi.Client, projectID string) ([]string, error) {
	me, err := c.GetMe(ctx)
	if err != nil {
		return nil, fmt.Errorf("read your account: %w", err)
	}
	account := me.Global.AccountId
	project, err := c.GetProject(ctx, coreapi.GetProjectParams{ProjectId: projectID})
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	var shared []string
	if project.OwnerType != coreapi.ProjectOwnerTypeAccount || project.OwnerId != account {
		shared = append(shared, fmt.Sprintf("project %s is owned by %s, not your account", project.Name, orDash(project.OwnerName.Or(project.OwnerId))))
	}
	others := 0
	var pageToken coreapi.OptString
	for {
		out, err := c.ListProjectMembers(ctx, coreapi.ListProjectMembersParams{ProjectId: projectID, PageToken: pageToken})
		if err != nil {
			return nil, fmt.Errorf("list project members: %w", err)
		}
		for _, m := range out.Members {
			if m.GranteeId != account {
				others++
			}
		}
		next := strings.TrimSpace(out.NextPageToken.Or(""))
		if next == "" {
			break
		}
		pageToken = coreapi.NewOptString(next)
	}
	if others > 0 {
		shared = append(shared, fmt.Sprintf("project %s has %d other %s", project.Name, others, pluralize("member", others)))
	}
	return shared, nil
}

// personalRepoURLFor is repo's entire:// URL, refusing a missing or
// spoofable cluster host (validateClusterHost) rather than building a URL that
// would send the repository token elsewhere.
func personalRepoURLFor(repo *coreapi.Repo) (string, error) {
	if host := strings.TrimSpace(repo.ClusterHost.Or("")); host != "" {
		if err := validateClusterHost(host); err != nil {
			return "", fmt.Errorf("repository has an invalid cluster host: %w", err)
		}
	}
	url := repoRemoteURL(*repo)
	if url == "" {
		return "", errors.New("repository has no remote URL yet (still provisioning?)")
	}
	return url, nil
}

// personalRepoURL resolves the configured repository, by ID, to its URL. Any
// failure leaves the checkpoints queued: nothing is pushed to a guessed URL.
func personalRepoURL(ctx context.Context, c *coreapi.Client, ps *settings.PersonalStore) (string, error) {
	out, err := c.GetRepo(ctx, coreapi.GetRepoParams{RepoId: ps.RepoID})
	if err != nil {
		return "", fmt.Errorf("get personal repository %s: %w", ps.Repo, err)
	}
	return personalRepoURLFor(&out.Response)
}

// personalRepoDrainSpawner starts the detached upload; a seam for tests.
var personalRepoDrainSpawner = spawnPersonalRepoDrain

// spawnPersonalRepoDrain starts `entire personal-repo push --background`,
// detached, in the per-user data directory and without repository selectors,
// so neither the working directory nor the environment names a repository.
func spawnPersonalRepoDrain() {
	dir, err := userdirs.DataDirChecked()
	if err != nil {
		return
	}
	execx.SpawnDetachedEnv(dir, gitrepo.EnvWithoutRepoOverrides(), personalRepoPushArgs...)
}

// startPersonalRepoDrainIfSet starts the upload when a personal repository is
// set. Best effort: an unreadable setting starts nothing.
func startPersonalRepoDrainIfSet(ctx context.Context) {
	if ps, err := settings.LoadPersonalStore(ctx); err == nil && ps != nil {
		personalRepoDrainSpawner()
	}
}
