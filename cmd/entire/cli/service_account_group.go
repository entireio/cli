package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/internal/coreapi"
)

const (
	cmdServiceAccount = "service-account"
	saIDPrefix        = "svc_"
	saBindingIDPrefix = "eib_"

	// Core's published problem types; never renamed.
	saProblemNameInUse = "https://entire.com/errors/service-account/name-in-use"
	saProblemQuota     = "https://entire.com/errors/service-account/quota-reached"
)

// newServiceAccountCmd is the `entire service-account` group.
func newServiceAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     cmdServiceAccount,
		Aliases: []string{"sa"},
		Short:   "Manage project service accounts",
		Long: "A service account is a non-human account owned by a project. " +
			"Grant it access to the project or its repos, then bind a CI provider, " +
			"such as GitHub Actions or Buildkite, so its jobs act as the account " +
			"without a stored secret. Anywhere else, create a secret and set it as " +
			"ENTIRE_TOKEN.\n\n" +
			"Commands address a service account by its svc_ ID or as <project>/<name>, " +
			"where <project> is et/<name> or gh/<owner>.",
	}
	addControlPlaneFlags(cmd)
	cmd.AddCommand(
		newSACreateCmd(), newSAListCmd(), newSAGetCmd(), newSADeleteCmd(),
		newSAGrantCmd(), newSARevokeCmd(), newSAGrantsCmd(),
		newSAProvidersCmd(), newSABindCmd(), newSABindingsCmd(), newSAUnbindCmd(),
		newSASecretCmd(),
	)
	return requireSubcommand(cmd)
}

var (
	saColumns     = []string{"ID", colHeaderName, colHeaderProject, colHeaderStatus}
	saListColumns = []string{"ID", colHeaderName, colHeaderStatus}
)

// saRow renders a service account; project is its project's et/ or gh/
// reference (project IDs are internal and not shown).
func saRow(sa coreapi.ServiceAccount, project string) []string {
	return []string{sa.AccountId, sa.Name, orDash(project), sa.Status}
}

// saProjectRef is the reference of the service account's project. An account
// found by <project>/<name> carries it already; one found by svc_ ID costs a
// project lookup. When that fails the table dashes rather than print the ID,
// and the reason goes to errW; a cancelled command still fails.
func saProjectRef(ctx context.Context, c *coreapi.Client, errW io.Writer, r saRef, projectID string) (string, error) {
	if r.ProjectRef != "" {
		return r.ProjectRef, nil
	}
	if projectID == "" {
		return "", nil
	}
	p, err := resolveProjectRefNamed(ctx, c, projectID)
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		fmt.Fprintf(errW, "Warning: could not read the project of service account %s: %v\n", r.ID, renderCoreError(err))
		return "", nil
	}
	return p.Ref, nil
}

func saListRow(sa coreapi.ServiceAccountWithGrants) []string {
	return []string{sa.AccountId, sa.Name, sa.Status}
}

// saRef names a resolved service account.
type saRef struct {
	ID string
	// Name is <project>/<name>; empty for IDs.
	Name      string
	ProjectID string
	// ProjectRef is the project's et/ or gh/ reference when the lookup
	// produced one; empty for IDs and a project ULID passed through.
	ProjectRef string
	// record is set for a typed ID.
	record *coreapi.ServiceAccount
}

func (r saRef) label() string {
	return resolvedRefLabel(r.ID, resolvedRef{ID: r.ID, Name: r.Name})
}

// resolveSARef finds svc_<id> or <project>/<name>.
// Both forms confirm the account exists.
func resolveSARef(ctx context.Context, c *coreapi.Client, ref string) (saRef, error) {
	ref = strings.TrimSpace(ref)
	if canonical, ok := canonicalPrefixedULID(saIDPrefix, ref); ok {
		ref = canonical
		sa, err := c.GetServiceAccount(ctx, coreapi.GetServiceAccountParams{AccountId: ref})
		if err != nil {
			if isCoreNotFound(err) {
				return saRef{}, fmt.Errorf("no service account %s", ref)
			}
			return saRef{}, err
		}
		return saRef{ID: sa.AccountId, ProjectID: sa.ProjectID.Or(""), record: sa}, nil
	}
	project, name, err := parseSAPath(ref)
	if err != nil {
		return saRef{}, err
	}
	proj, err := resolveProjectRefResolved(ctx, c, project)
	if err != nil {
		return saRef{}, err
	}
	accounts, err := listProjectSAs(ctx, c, proj.ID)
	if err != nil {
		return saRef{}, err
	}
	project = resolvedRefLabel(project, proj)
	// Names are unique per project, case-sensitive.
	for _, sa := range accounts {
		if sa.Name == name {
			return saRef{ID: sa.AccountId, Name: project + "/" + sa.Name, ProjectID: proj.ID, ProjectRef: proj.Ref}, nil
		}
	}
	return saRef{}, fmt.Errorf("no service account %q in project %s", name, project)
}

// canonicalPrefixedULID upper-cases the ULID in <prefix><ulid>. Core parses
// IDs case-insensitively but matches them upper-case, so a lower-case ID
// would miss: a 404 for an account, and a silent 204 for an unbind.
func canonicalPrefixedULID(prefix, s string) (string, bool) {
	id, ok := strings.CutPrefix(s, prefix)
	if !ok || !looksLikeULID(id) {
		return s, false
	}
	return prefix + strings.ToUpper(id), true
}

// parseSAPath splits <project>/<name>, where the project may also be written
// et/<project> or gh/<owner>.
// "et" and "gh" cannot be project names (names are at least three characters).
func parseSAPath(ref string) (project, name string, err error) {
	prefix, rest := "", trimForgeSlash(ref)
	for _, forge := range []string{nativeCloneForge, mirrorCloneForge} {
		if r, ok := strings.CutPrefix(rest, forge+"/"); ok {
			prefix, rest = forge+"/", r
			break
		}
	}
	project, name, ok := strings.Cut(rest, "/")
	if !ok || project == "" || name == "" {
		return "", "", fmt.Errorf("service account %q: use svc_<id>, et/<project>/<name>, or gh/<owner>/<name>", ref)
	}
	return prefix + project, name, nil
}

func listProjectSAs(ctx context.Context, c *coreapi.Client, projectID string) ([]coreapi.ServiceAccountWithGrants, error) {
	return fetchAllPages(ctx, func(ctx context.Context, cursor string) ([]coreapi.ServiceAccountWithGrants, string, error) {
		params := coreapi.ListServiceAccountsParams{ProjectID: coreapi.NewOptString(projectID)}
		if cursor != "" {
			params.PageToken = coreapi.NewOptString(cursor)
		}
		out, err := c.ListServiceAccounts(ctx, params)
		if err != nil {
			return nil, "", err
		}
		return out.ServiceAccounts, out.NextPageToken.Or(""), nil
	})
}
