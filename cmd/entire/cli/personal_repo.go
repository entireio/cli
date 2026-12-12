package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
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
	// Shared lists why others can read it. Refused without --allow-shared.
	Shared []string
	// SharingErr is why who can read it could not be checked; refused
	// without --allow-shared, as if shared.
	SharingErr error
}

// checkPersonalRepo resolves project/repo and checks it can hold the personal
// store: it exists, the caller can push to it, it has a usable entire:// URL,
// and who else can read it. A sharing lookup that fails is reported in
// SharingErr: nothing is assumed private that was not checked.
func checkPersonalRepo(ctx context.Context, c *coreapi.Client, project, repoName string) (*personalRepoCheck, error) {
	repo, err := resolveNativeRepo(ctx, c, project, repoName)
	if err != nil {
		return nil, err
	}
	url, err := personalRepoUploadURL(repo)
	if err != nil {
		return nil, err
	}
	shared, err := personalRepoSharing(ctx, c, repo)
	return &personalRepoCheck{Repo: repo, URL: url, Shared: shared, SharingErr: err}, nil
}

// personalRepoSharing lists why people other than the caller can read repo,
// from every source of access: the repository's visibility, the project's
// owner (an org's admins can read it), project members and collaborators, and
// repository grants and collaborators. It fails closed: a lookup error, or a
// grant whose grantee it cannot classify, is an error, never "private".
func personalRepoSharing(ctx context.Context, c *coreapi.Client, repo *coreapi.Repo) ([]string, error) {
	me, err := c.GetMe(ctx)
	if err != nil {
		return nil, fmt.Errorf("read your account: %w", err)
	}
	account := strings.TrimSpace(me.Global.AccountId)
	if account == "" {
		return nil, errors.New("read your account: no account ID")
	}
	var shared []string
	if v := repo.Visibility.Or(""); v != "private" {
		shared = append(shared, fmt.Sprintf("the repository is %s, not private", orDash(v)))
	}
	project, err := c.GetProject(ctx, coreapi.GetProjectParams{ProjectId: repo.OwningProjectId})
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	if project.OwnerType != coreapi.ProjectOwnerTypeAccount || project.OwnerId != account {
		shared = append(shared, fmt.Sprintf("project %s is owned by %s, not your account", project.Name, orDash(project.OwnerName.Or(project.OwnerId))))
	}
	const grantees, collaborators = "other account or team grant", "other collaborator"
	sources := []struct {
		what, noun string
		count      func() (int, error)
	}{
		{"project " + project.Name + " has", grantees, func() (int, error) {
			return countOtherProjectMembers(ctx, c, project.ID, account)
		}},
		{"project " + project.Name + " has", collaborators, func() (int, error) {
			return countOtherProjectCollaborators(ctx, c, project.ID, account)
		}},
		{"the repository has", grantees, func() (int, error) {
			return countOtherRepoGrants(ctx, c, repo.ID, account)
		}},
		{"the repository has", collaborators, func() (int, error) {
			return countOtherRepoCollaborators(ctx, c, repo.ID, account)
		}},
	}
	for _, src := range sources {
		n, err := src.count()
		if err != nil {
			return nil, err
		}
		if n > 0 {
			shared = append(shared, fmt.Sprintf("%s %d %s", src.what, n, pluralize(src.noun, n)))
		}
	}
	return shared, nil
}

// classifyPersonalRepoGrantee reports whether a grant gives someone other than
// account access. Only account and team grantees are understood; a team
// counts as others. Anything else fails closed.
func classifyPersonalRepoGrantee(granteeType, granteeID, account string) (bool, error) {
	switch granteeType {
	case "account":
		if strings.TrimSpace(granteeID) == "" {
			return false, errors.New("an account grant has no account ID")
		}
		return granteeID != account, nil
	case "team":
		return true, nil
	default:
		return false, fmt.Errorf("cannot tell who a %q grant gives access to", granteeType)
	}
}

// classifyPersonalRepoCollaborator reports whether a collaborator is someone
// other than account; one without an account ID fails closed.
func classifyPersonalRepoCollaborator(accountID, account string) (bool, error) {
	if strings.TrimSpace(accountID) == "" {
		return false, errors.New("a collaborator has no account ID")
	}
	return accountID != account, nil
}

// countPages runs page until it returns no next page token, summing counts.
func countPages(what string, page func(token coreapi.OptString) (count int, next string, err error)) (int, error) {
	total := 0
	var token coreapi.OptString
	for {
		n, next, err := page(token)
		if err != nil {
			return 0, fmt.Errorf("list %s: %w", what, err)
		}
		total += n
		if next = strings.TrimSpace(next); next == "" {
			return total, nil
		}
		token = coreapi.NewOptString(next)
	}
}

func countOtherProjectMembers(ctx context.Context, c *coreapi.Client, projectID, account string) (int, error) {
	return countPages("project members", func(token coreapi.OptString) (int, string, error) {
		out, err := c.ListProjectMembers(ctx, coreapi.ListProjectMembersParams{ProjectId: projectID, PageToken: token})
		if err != nil {
			return 0, "", err
		}
		n := 0
		for _, g := range out.Members {
			other, err := classifyPersonalRepoGrantee(g.GranteeType, g.GranteeId, account)
			if err != nil {
				return 0, "", err
			}
			if other {
				n++
			}
		}
		return n, out.NextPageToken.Or(""), nil
	})
}

func countOtherProjectCollaborators(ctx context.Context, c *coreapi.Client, projectID, account string) (int, error) {
	return countPages("project collaborators", func(token coreapi.OptString) (int, string, error) {
		out, err := c.ListProjectCollaborators(ctx, coreapi.ListProjectCollaboratorsParams{ProjectId: projectID, PageToken: token})
		if err != nil {
			return 0, "", err
		}
		n := 0
		for _, col := range out.Response.Collaborators {
			other, err := classifyPersonalRepoCollaborator(col.AccountId, account)
			if err != nil {
				return 0, "", err
			}
			if other {
				n++
			}
		}
		return n, out.Response.NextPageToken.Or(""), nil
	})
}

func countOtherRepoGrants(ctx context.Context, c *coreapi.Client, repoID, account string) (int, error) {
	return countPages("repository grants", func(token coreapi.OptString) (int, string, error) {
		out, err := c.ListRepoGrants(ctx, coreapi.ListRepoGrantsParams{RepoId: repoID, PageToken: token})
		if err != nil {
			return 0, "", err
		}
		n := 0
		for _, g := range out.Grants {
			other, err := classifyPersonalRepoGrantee(g.GranteeType, g.GranteeId, account)
			if err != nil {
				return 0, "", err
			}
			if other {
				n++
			}
		}
		return n, out.NextPageToken.Or(""), nil
	})
}

func countOtherRepoCollaborators(ctx context.Context, c *coreapi.Client, repoID, account string) (int, error) {
	return countPages("repository collaborators", func(token coreapi.OptString) (int, string, error) {
		out, err := c.ListRepoCollaborators(ctx, coreapi.ListRepoCollaboratorsParams{RepoId: repoID, PageToken: token})
		if err != nil {
			return 0, "", err
		}
		n := 0
		for _, col := range out.Collaborators {
			other, err := classifyPersonalRepoCollaborator(col.AccountId, account)
			if err != nil {
				return 0, "", err
			}
			if other {
				n++
			}
		}
		return n, out.NextPageToken.Or(""), nil
	})
}

// personalRepoUploadURL checks the caller can push to repo and returns its
// entire:// URL.
func personalRepoUploadURL(repo *coreapi.Repo) (string, error) {
	if caps, ok := repo.Capabilities.Get(); !ok || !caps.CanPush {
		return "", fmt.Errorf("you cannot push to repository %s", repo.Name)
	}
	return personalRepoURLFor(repo)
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

// errPersonalRepoShared marks an upload held back because the personal
// repository can now be read by others and the user never allowed that.
var errPersonalRepoShared = errors.New("personal repository is shared")

// personalRepoTarget resolves the configured repository, by ID, to the URL to
// upload to, re-checking on every upload that the caller can push to it and,
// unless the user allowed a shared one, that nobody else can read it. Any
// failure leaves the checkpoints queued: nothing is pushed to a guessed URL
// or to a repository that became shared.
func personalRepoTarget(ctx context.Context, c *coreapi.Client, ps *settings.PersonalStore) (string, error) {
	out, err := c.GetRepo(ctx, coreapi.GetRepoParams{RepoId: ps.RepoID})
	if err != nil {
		return "", fmt.Errorf("get personal repository et/%s: %w", ps.Repo, err)
	}
	repo := &out.Response
	url, err := personalRepoUploadURL(repo)
	if err != nil {
		return "", err
	}
	if ps.AllowShared {
		return url, nil
	}
	shared, err := personalRepoSharing(ctx, c, repo)
	if err != nil {
		return "", fmt.Errorf("could not check who can read et/%s: %w", ps.Repo, err)
	}
	if len(shared) > 0 {
		return "", fmt.Errorf("%w: et/%s can now be read by others (%s); make it private again, or run `entire personal-repo set et/%s --allow-shared`",
			errPersonalRepoShared, ps.Repo, strings.Join(shared, "; "), ps.Repo)
	}
	return url, nil
}

// personalRepoDrainCommand is how the detached upload is started: in the
// per-user data directory and without repository selectors, so neither the
// working directory nor the environment names a repository.
func personalRepoDrainCommand() (dir string, env, args []string, err error) {
	dir, err = userdirs.DataDirChecked()
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve the Entire data directory: %w", err)
	}
	return dir, gitrepo.EnvWithoutRepoOverrides(), personalRepoPushArgs, nil
}

// spawnPersonalRepoDrain starts `entire personal-repo push --background`
// detached (personalRepoDrainCommand). When it cannot, it logs why and
// returns the error; the checkpoints stay queued for the next upload.
func spawnPersonalRepoDrain(ctx context.Context) error {
	dir, env, args, err := personalRepoDrainCommand()
	if err != nil {
		logging.Warn(ctx, "personal checkpoint upload not started; checkpoints stay queued", slog.String("error", err.Error()))
		return err
	}
	execx.SpawnDetachedEnv(dir, env, args...)
	return nil
}

// startPersonalRepoDrainIfSet calls start when a personal repository is set.
// Best effort: an unreadable setting starts nothing, and start logs its own
// failures.
func startPersonalRepoDrainIfSet(ctx context.Context, start func(context.Context) error) {
	if ps, err := settings.LoadPersonalStore(ctx); err == nil && ps != nil {
		_ = start(ctx) //nolint:errcheck // start logs; the checkpoint is written and stays queued
	}
}
