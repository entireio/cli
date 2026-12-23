package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// The personal repository: the private Entire repository the personal store
// uploads to. Sessions started outside any repository are kept as session
// refs in a local bare repository (strategy.WriteSessionRefFor); `entire
// personal-repo set` names where they go, and a detached `entire
// personal-repo push` sends them. Nobody but its owner may be able to read
// it: set refuses such a repository and every upload re-checks
// (personalRepoSharing), holding the sessions back when that fails.

// personalRepoPushArgs runs the hidden drain.
var personalRepoPushArgs = []string{personalRepoCmdName, cmdPush, "--background"}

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
	// Shared lists why others can read it; set refuses it.
	Shared []string
	// SharingErr is why who can read it could not be checked; set refuses
	// it, as if shared.
	SharingErr error
}

// checkPersonalRepo resolves project/repo and checks it can hold the personal
// store: it exists, the caller can push to it, it has a usable entire:// URL,
// and who else can read it. A sharing lookup that fails is reported in
// SharingErr: nothing is assumed private that was not checked.
func checkPersonalRepo(ctx context.Context, c *coreapi.Client, project, repoName string) (*personalRepoCheck, error) {
	repo, err := resolveNativeRepo(ctx, c, project, repoName)
	if err != nil {
		// Not wrapped: runCore would print only the server's bare
		// "permission denied".
		var status *coreapi.ErrorModelStatusCode
		if errors.As(err, &status) && status.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("you can't push to et/%s/%s: your account has no access to it", project, repoName)
		}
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
// repository grants and collaborators. It covers what entire-api requires
// before it serves personal sessions (requirePersonalSessionsAccess: the
// caller's own account project, not public, no other repository
// collaborator) and the grants and members that could open reading later. It
// fails closed: a lookup error, or a grant whose grantee it cannot classify,
// is an error, never "private".
func personalRepoSharing(ctx context.Context, c *coreapi.Client, repo *coreapi.Repo) ([]string, error) {
	me, err := c.GetMe(ctx)
	if err != nil {
		return nil, personalRepoLookupError("read your account", err)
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
		return shared, personalRepoLookupError("read project", err)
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
			return shared, err
		}
		if n > 0 {
			shared = append(shared, fmt.Sprintf("%s %d %s", src.what, n, pluralize(src.noun, n)))
		}
	}
	return shared, nil
}

// personalRepoLookupError describes a failed sharing lookup. An API error
// is flattened to its message, not wrapped: runCore would otherwise print
// only the server's bare text (such as "permission denied") and drop which
// lookup failed. A 403 says the account may not see who has access, which
// is what an org project's members and grants answer a non-admin.
func personalRepoLookupError(what string, err error) error {
	msg := coreapi.APIError(err)
	if msg == "" {
		return fmt.Errorf("%s: %w", what, err)
	}
	var status *coreapi.ErrorModelStatusCode
	if errors.As(err, &status) && status.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%s: your account is not allowed to see them (%s)", what, msg)
	}
	return fmt.Errorf("%s: %s", what, msg)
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
			return 0, personalRepoLookupError("list "+what, err)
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
		out, err := c.ListProjectCollaborators(ctx, coreapi.ListProjectCollaboratorsParams{ProjectId: projectID, Cursor: token})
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
		return n, out.Response.NextCursor.Or(""), nil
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
	if !repo.Capabilities.CanPush {
		name := strings.TrimPrefix(strings.TrimSpace(repo.Path.Or("")), "/")
		if name == "" {
			name = repo.Name
		}
		return "", fmt.Errorf("you can't push to %s: your account has read access at most", name)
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

// checkPersonalRepoObjectFormat refuses repo, named name, when its object
// format is not the personal store's: git cannot push between formats. With
// create, a missing store is created first (set: the store is about to be
// used); without it, a missing store has nothing to upload and passes. A
// repository whose format the server does not report passes: its push says
// why it fails.
func checkPersonalRepoObjectFormat(ctx context.Context, repo *coreapi.Repo, name string, create bool) error {
	local, err := strategy.PersonalStoreObjectFormat(ctx, create)
	if err != nil {
		return err //nolint:wrapcheck // strategy names the store
	}
	remote := strings.ToLower(strings.TrimSpace(repo.ObjectFormat.Or("")))
	if local == "" || remote == "" || remote == local {
		return nil
	}
	return fmt.Errorf("et/%s stores %s objects but the personal store uses %s, and git cannot push between them; choose a %s repository",
		name, remote, local, local)
}

// errPersonalRepoShared marks an upload held back because someone other than
// its owner can now read the personal repository.
var errPersonalRepoShared = errors.New("personal repository is shared")

// personalRepoTarget resolves the configured repository, by ID, to the URL to
// upload to, re-checking on every upload that the caller can push to it and
// that nobody else can read it. Any failure leaves the sessions queued:
// nothing is pushed to a guessed URL or to a repository that became shared.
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
	if err := checkPersonalRepoObjectFormat(ctx, repo, ps.Repo, false); err != nil {
		return "", err
	}
	shared, err := personalRepoSharing(ctx, c, repo)
	if err != nil {
		return "", fmt.Errorf("could not check who can read et/%s: %w", ps.Repo, err)
	}
	if len(shared) > 0 {
		return "", fmt.Errorf("%w: et/%s can now be read by others (%s); make it readable by you alone again, or set another repository",
			errPersonalRepoShared, ps.Repo, strings.Join(shared, "; "))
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
// returns the error; the sessions stay queued for the next upload.
func spawnPersonalRepoDrain(ctx context.Context) error {
	dir, env, args, err := personalRepoDrainCommand()
	if err != nil {
		logging.Warn(ctx, "personal store upload not started; sessions stay queued", slog.String("error", err.Error()))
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
		_ = start(ctx) //nolint:errcheck // start logs; the session ref is written and stays queued
	}
}
