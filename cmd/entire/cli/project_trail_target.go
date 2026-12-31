package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/internal/coreapi"
)

type projectTrailCoreClient interface {
	projectGetter
	ResolveProject(ctx context.Context, params coreapi.ResolveProjectParams) (*coreapi.ResolveProjectOutputBody, error)
	ListClusters(ctx context.Context) (*coreapi.ListClustersOutputBody, error)
}

var newProjectTrailCoreClient = func() (projectTrailCoreClient, error) { return coreapi.New() }
var newProjectTrailCellClient = auth.NewEntireAPICellClient

type projectTrailTarget struct {
	Client    *api.Client
	ProjectID string
	Host      string
	Project   string
	BasePath  string
	TrailID   string
	RepoRef   string // Canonical destination when resolved through repository access.
	// Number is the project-local trail number when the resolution path
	// learned it (a numeric selector or a parent reference); 0 otherwise.
	Number int
	// Jurisdiction is the project's region when resolved through Core.
	Jurisdiction string
	// Change is the change the trail was reached through (a branch or a
	// <repo>/<number> selector); nil for a project trail selector.
	Change *projectTrailCurrentChange
}

// projectTrailCurrentChange identifies the change a trail was reached through.
// Repo is the repository name the CLI resolved it in, which stands in when
// the trail's change summary has none (display metadata not yet synced).
// Access is the repository client it was found through, so reads of the
// change (show's merge gates) reuse it instead of resolving the repository
// again.
type projectTrailCurrentChange struct {
	ID, Repo string
	Access   trailRepoAccess
}

func projectTrailBasePath(host, project string) string {
	return "/api/v1/" + url.PathEscape(host) + "/" + url.PathEscape(strings.ToLower(project)) + "/trails"
}

// parseTrailProjectFlag reads a --project value: et/<name> or gh/<owner>, or
// a project ID. An ID is looked up once for its reference, which routes the
// request, and is pinned on the command's context: every later resolution of
// that reference must answer with the same project (checkTrailProjectPin), so
// a reference reassigned in between cannot redirect the command.
func parseTrailProjectFlag(cmd *cobra.Command, ref string) (string, string, error) {
	if !looksLikeULID(ref) {
		return parseTrailProjectRef(ref)
	}
	core, err := newProjectTrailCoreClient()
	if err != nil {
		return "", "", fmt.Errorf("project control plane: %w", err)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), requiredCellResolveTimeout)
	defer cancel()
	p, err := resolveProjectByID(ctx, core, strings.ToUpper(ref), "project "+ref)
	if err != nil {
		return "", "", err
	}
	host, project, err := parseTrailProjectRef(projectRef(p))
	if err != nil || !looksLikeULID(p.ID) {
		return "", "", fmt.Errorf("project %s has no et/ or gh/ reference to route by", ref)
	}
	cmd.SetContext(context.WithValue(cmd.Context(), trailProjectPinKey{}, p.ID))
	return host, project, nil
}

// trailProjectPinKey holds the project ID a --project ID pinned.
type trailProjectPinKey struct{}

// checkTrailProjectPin fails when --project was an ID and got names another
// project.
func checkTrailProjectPin(ctx context.Context, got string) error {
	pin, _ := ctx.Value(trailProjectPinKey{}).(string) //nolint:errcheck // absent means no pin
	if pin != "" && !strings.EqualFold(pin, got) {
		return fmt.Errorf("--project %s no longer resolves to that project; nothing was done", pin)
	}
	return nil
}

// checkTrailProjectPinForRepo checks a repository's owning project against
// a --project ID pin, for paths that reach a project through a repository.
// Without a pin it makes no request.
func checkTrailProjectPinForRepo(ctx context.Context, repoID string) error {
	if pin, _ := ctx.Value(trailProjectPinKey{}).(string); pin == "" { //nolint:errcheck // absent means no pin
		return nil
	}
	core, err := newCellCoreClient()
	if err != nil {
		return fmt.Errorf("project control plane: %w", err)
	}
	// The coreapi client bounds only connection setup, so a Core that accepts
	// and stalls would hang the command before its spinner starts; bound it
	// like the other routing lookups.
	lookupCtx, cancel := context.WithTimeout(ctx, requiredCellResolveTimeout)
	defer cancel()
	repo, err := core.GetRepo(lookupCtx, coreapi.GetRepoParams{RepoId: repoID})
	if err != nil {
		return fmt.Errorf("resolve repository ownership: %w", err)
	}
	return checkTrailProjectPin(ctx, repo.Response.OwningProjectId)
}

func projectTrailProjectFlag(cmd *cobra.Command) string {
	v, _ := cmd.Flags().GetString("project") //nolint:errcheck // registered on trail root
	return strings.TrimSpace(v)
}

// trimForgeSlash drops the leading / of /et/... or /gh/..., the form repo
// references used to print, so a project or service account typed that way
// parses.
func trimForgeSlash(ref string) string {
	if strings.HasPrefix(ref, "/"+nativeCloneForge+"/") || strings.HasPrefix(ref, "/"+mirrorCloneForge+"/") {
		return ref[1:]
	}
	return ref
}

// Project references always declare their namespace. In particular gh/acme
// and et/acme must not resolve through the same by-name project lookup.
// A leading / is optional, as for repo references.
func parseTrailProjectRef(ref string) (string, string, error) {
	ref = trimForgeSlash(ref)
	host, project, ok := strings.Cut(ref, "/")
	if !ok {
		return "", "", bareProjectRefError(ref)
	}
	if (host != mirrorCloneForge && host != nativeCloneForge) || project == "" || strings.ContainsAny(project, "/\\?#%") || project == "." || project == ".." {
		return "", "", invalidProjectRefError(ref)
	}
	for _, c := range project {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
			return "", "", fmt.Errorf("invalid project %q: project names contain only letters, digits, and hyphens", ref)
		}
	}
	return host, strings.ToLower(project), nil
}

// bareProjectRefError explains a project given without its et/ or gh/
// prefix. A GitHub mirror project's internal name points at the REF column
// (a project ID never gets here: parseTrailProjectFlag takes it); a plain name gets
// both references it could mean, because et/<x> and gh/<x> are different
// projects and guessing could put a trail in someone else's.
func bareProjectRefError(ref string) error {
	if isMirrorProjectName(ref) {
		return fmt.Errorf("invalid project %q: that is a GitHub owner's project's internal name; use gh/<owner> (%s)", ref, projectRefsWhere)
	}
	if !validBareProjectName(ref) {
		return invalidProjectRefError(ref)
	}
	return fmt.Errorf("invalid project %q: use %s/%s for the Entire project named %s, or %s/%s for the GitHub owner %s (%s)",
		ref, nativeCloneForge, ref, ref, mirrorCloneForge, ref, ref, projectRefsWhere)
}

// projectTrailCellTarget never falls back to a repo or jurisdiction-default
// cell. A project may be assigned somewhere else, or not assigned at all.
func projectTrailCellTarget(clusters []coreapi.Cluster, cell, jurisdiction string) (*auth.CellTarget, error) {
	cell, jurisdiction = strings.TrimSpace(cell), strings.TrimSpace(jurisdiction)
	if cell == "" || jurisdiction == "" {
		return nil, errors.New("project has no processing cell or jurisdiction assignment")
	}
	cluster, ok := matchClusterBySlug(clusters, cell)
	if !ok {
		cluster, ok = matchClusterByCellInURL(clusters, cell)
	}
	if !ok {
		return nil, fmt.Errorf("project processing cell %q is absent from Core's cluster catalog", cell)
	}
	if !strings.EqualFold(cluster.Jurisdiction, jurisdiction) {
		return nil, fmt.Errorf("project processing cell %q has jurisdiction %q, expected %q", cell, cluster.Jurisdiction, jurisdiction)
	}
	return cellTargetFromCluster(cluster)
}

func projectTrailTargetForReference(ref api.TrailParentReference) (*projectTrailTarget, error) {
	host, project, err := parseTrailProjectRef(ref.Host + "/" + ref.Project)
	if err != nil {
		return nil, err
	}
	base := projectTrailBasePath(host, project)
	if !looksLikeULID(ref.ProjectID) {
		return nil, errors.New("project reference has no valid project ID")
	}
	if ref.ID != "" && (!looksLikeULID(ref.ID) || ref.Path != base+"/"+ref.ID) {
		return nil, errors.New("parent reference has an invalid trail ID or canonical path")
	}
	return &projectTrailTarget{ProjectID: ref.ProjectID, Host: host, Project: project, BasePath: base, TrailID: ref.ID, Number: ref.Number}, nil
}

// Branch parent navigation currently supplies a cell ID but no apiUrl. Keep
// its addressed catalog route so repo-only readers need not resolve a project.
func openProjectTrailTarget(ctx context.Context, core projectTrailCoreClient, ref api.TrailParentReference, insecure bool) (*projectTrailTarget, error) {
	target, err := projectTrailTargetForReference(ref)
	if err != nil {
		return nil, err
	}
	clusters, err := core.ListClusters(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve project cell catalog: %w", err)
	}
	cell, err := projectTrailCellTarget(clusters.Clusters, ref.PrimaryProcessingCell, ref.Jurisdiction)
	if err != nil {
		return nil, err
	}
	client, err := newProjectTrailCellClient(ctx, insecure, cell)
	if err != nil {
		return nil, fmt.Errorf("open project trail cell: %w", err)
	}
	target.Client = client
	return target, nil
}

func resolveProjectTrailCollection(cmd *cobra.Command) (*projectTrailTarget, error) {
	host, project, err := resolveTrailProjectReference(cmd)
	if err != nil {
		return nil, err
	}
	target, err := resolveProjectTrailCollectionFor(cmd.Context(), host, project, trailInsecureHTTP(cmd))
	if err != nil {
		return nil, renderDataAPIAuthError(cmd.Context(), cmd.ErrOrStderr(), "", err)
	}
	return target, nil
}

func resolveProjectTrailCollectionFor(ctx context.Context, host, project string, insecure bool) (*projectTrailTarget, error) {
	ctx, cancel := context.WithTimeout(ctx, requiredCellResolveTimeout)
	defer cancel()
	core, err := newProjectTrailCoreClient()
	if err != nil {
		return nil, fmt.Errorf("project control plane: %w", err)
	}
	target, cell, err := resolveProjectTrailRoute(ctx, core, host, project)
	if err != nil {
		return nil, err
	}
	target.Client, err = newProjectTrailCellClient(ctx, insecure, cell)
	if err != nil {
		return nil, fmt.Errorf("open project trail cell: %w", err)
	}
	target.Jurisdiction = cell.Jurisdiction
	return target, nil
}

// Core answers 404 both for a missing project and for a GitHub namespace the
// caller cannot see, so errProjectTrailProjectNotFound covers both; 403 is a
// project the login may not inspect.
var (
	errProjectTrailProjectNotFound  = errors.New("project not found")
	errProjectTrailProjectForbidden = errors.New("project access denied")
)

// projectResolveError is Core refusing a project reference, rendered as one
// line rather than the generated client's error dump. It matches its sentinel
// (if any) and unwraps to the client error for callers that inspect it.
type projectResolveError struct {
	msg      string
	sentinel error
	cause    error
}

func (e *projectResolveError) Error() string { return e.msg }

func (e *projectResolveError) Unwrap() []error {
	if e.sentinel == nil {
		return []error{e.cause}
	}
	return []error{e.sentinel, e.cause}
}

// describeProjectResolveError turns a Core API error for a project reference
// into one actionable line. 401 and non-API failures (network, timeouts) keep
// their existing handling.
func describeProjectResolveError(ctx context.Context, host, project string, err error) error {
	ref := host + "/" + project
	status := coreapi.APIErrorStatus(err)
	if status == 0 || status == http.StatusUnauthorized {
		return fmt.Errorf("resolve project %s: %w", ref, err)
	}
	detail := coreapi.APIError(err)
	logging.Debug(logging.WithComponent(ctx, "trail"), "core refused project resolution",
		slog.String("project", ref), slog.Int("status", status), slog.String("detail", detail))
	switch status {
	case http.StatusNotFound:
		hint := "check that 'entire auth status' shows the account that can open this project's trails on the web"
		if host == mirrorCloneForge {
			hint += ", and that the GitHub owner is connected to Entire"
		}
		return &projectResolveError{
			msg:      fmt.Sprintf("project %s does not exist or is not visible to your login; %s", ref, hint),
			sentinel: errProjectTrailProjectNotFound, cause: err,
		}
	case http.StatusForbidden:
		return &projectResolveError{
			msg:      "your login does not have access to project " + ref,
			sentinel: errProjectTrailProjectForbidden, cause: err,
		}
	default:
		return &projectResolveError{msg: fmt.Sprintf("resolve project %s: %s (HTTP %d)", ref, detail, status), cause: err}
	}
}

func resolveProjectTrailRoute(ctx context.Context, core projectTrailCoreClient, host, project string) (*projectTrailTarget, *auth.CellTarget, error) {
	resolved, err := core.ResolveProject(ctx, coreapi.ResolveProjectParams{ForgePrefix: coreapi.ResolveProjectForgePrefix(host), Project: project})
	if err != nil {
		return nil, nil, describeProjectResolveError(ctx, host, project, err)
	}
	if string(resolved.Reference.ForgePrefix) != host || !strings.EqualFold(resolved.Reference.Project, project) {
		return nil, nil, errors.New("core returned a different project reference")
	}
	if err := checkTrailProjectPin(ctx, resolved.Project.ID); err != nil {
		return nil, nil, err
	}
	target, err := projectTrailTargetForReference(api.TrailParentReference{
		ProjectID: resolved.Project.ID, Host: string(resolved.Reference.ForgePrefix), Project: resolved.Reference.Project,
	})
	if err != nil {
		return nil, nil, err
	}
	cell, err := projectTrailResolvedCellTarget(resolved.Project.ApiUrl.Or(""), resolved.Project.PrimaryProcessingCell.Or(""), resolved.Project.Region)
	if err != nil {
		return nil, nil, fmt.Errorf("route project %s/%s: %w", host, project, err)
	}
	return target, cell, nil
}

// Core resolves the stored cell, including hidden clusters and API overrides.
// An absent URL is authoritative unavailability, not a catalog/default fallback.
func projectTrailResolvedCellTarget(apiURL, cell, jurisdiction string) (*auth.CellTarget, error) {
	if strings.TrimSpace(cell) == "" {
		return nil, errors.New("core did not return primaryProcessingCell; project assignment is unavailable")
	}
	if strings.TrimSpace(jurisdiction) == "" {
		return nil, errors.New("core did not return the project's jurisdiction (region)")
	}
	if strings.TrimSpace(apiURL) == "" {
		return nil, errors.New("core did not return apiUrl for the assigned processing cell; project routing is unavailable")
	}
	u, err := url.Parse(apiURL)
	if err != nil || (u.Scheme != schemeHTTPS && u.Scheme != schemeHTTP) || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(apiURL, "#") {
		return nil, errors.New("core returned an invalid project apiUrl; expected an HTTP(S) origin")
	}
	region, err := auth.NormalizeJurisdiction(jurisdiction)
	if err != nil {
		return nil, fmt.Errorf("invalid project jurisdiction: %w", err)
	}
	// The cell client enforces HTTPS (or the explicit local-development policy)
	// before sending credentials; this helper only validates the response shape.
	return &auth.CellTarget{BaseURL: strings.TrimSuffix(apiURL, "/"), Jurisdiction: region}, nil
}

func resolveTrailProjectReference(cmd *cobra.Command) (string, string, error) {
	if ref := projectTrailProjectFlag(cmd); ref != "" {
		return parseTrailProjectFlag(cmd, ref)
	}
	host, owner, _, err := resolveTrailRepoOrRemote(cmd.Context(), trailRepoFlag(cmd))
	return host, owner, err
}

// trailProjectReferenceOr returns --project when given, otherwise the supplied
// repository namespace: a repo's own project is the default collection.
func trailProjectReferenceOr(cmd *cobra.Command, host, project string) (string, string, error) {
	if ref := projectTrailProjectFlag(cmd); ref != "" {
		return parseTrailProjectFlag(cmd, ref)
	}
	return host, project, nil
}

// validateProjectTrailSelector rejects anything but a project trail ID or
// number before any I/O. Branch work is selected with --branch, never by a
// repo-local selector.
func validateProjectTrailSelector(selector string) error {
	if looksLikeULID(selector) {
		return nil
	}
	if _, ok := parseTrailNumberSelector(selector); !ok {
		return errors.New("use a project trail ID or number; select a branch with --branch")
	}
	return nil
}

// With no selector, discover the project parent through the branch's Change.
// This does NOT call ResolveProject: repo-only readers must retain access to an
// addressed parent even when they cannot enumerate the project's collection.
// A selector plus --branch goes through the working context so the branch is
// verified to belong to that trail.
func resolveProjectTrail(cmd *cobra.Command, selector string) (*projectTrailTarget, error) {
	branch := trailBranchFlag(cmd)
	if change, ok := parseProjectTrailChangeSelector(selector); ok {
		if branch != "" {
			return nil, errChangeSelectorWithBranch
		}
		return resolveProjectTrailChangeParent(cmd, change)
	}
	switch {
	case selector == "":
		return resolveBranchProjectTrail(cmd, branch)
	case branch == "":
		return resolveProjectTrailBySelector(cmd, selector)
	default:
		selected, err := resolveProjectTrailWorkingContext(cmd, selector, branch, false)
		if err != nil {
			return nil, err
		}
		// A trail selector resolves the target directly, so the branch's change
		// is known only from the working context.
		selected.Target.Change = &projectTrailCurrentChange{ID: selected.Work.ID, Repo: selected.Repo,
			Access: trailRepoAccess{Client: selected.Client, BasePath: selected.BasePath, RepoID: selected.RepoID}}
		return selected.Target, nil
	}
}

// resolveProjectTrailChangeParent is the project trail a <repo>/<number>
// change belongs to, for intent-level commands (show, update, comment).
func resolveProjectTrailChangeParent(cmd *cobra.Command, sel projectTrailChangeSelector) (*projectTrailTarget, error) {
	change, err := resolveProjectTrailChange(cmd, sel, false)
	if err != nil {
		return nil, err
	}
	return openTrailParentTarget(cmd, change.Work, change.Repo, change.access(), "change "+sel.String())
}

func resolveProjectTrailBySelector(cmd *cobra.Command, selector string) (*projectTrailTarget, error) {
	if err := validateProjectTrailSelector(selector); err != nil {
		return nil, err
	}
	target, err := resolveProjectTrailCollection(cmd)
	if err != nil {
		return nil, err
	}
	return target.resolveSelector(cmd.Context(), selector)
}

// resolveSelector sets TrailID from a ULID, or from a project-local number
// with one GET: the detail route accepts a number (projectTrailDetail), unlike
// PATCH and subresources, which take only the ULID used from here on.
func (t *projectTrailTarget) resolveSelector(ctx context.Context, selector string) (*projectTrailTarget, error) {
	if err := validateProjectTrailSelector(selector); err != nil {
		return nil, err
	}
	if looksLikeULID(selector) {
		t.TrailID = selector
		return t, nil
	}
	number, _ := parseTrailNumberSelector(selector)
	ctx, cancel := context.WithTimeout(ctx, projectTrailListTimeout)
	defer cancel()
	var out api.ProjectTrail
	if _, err := t.Client.ProjectTrailRequest(ctx, http.MethodGet, t.BasePath+"/"+strconv.Itoa(number), nil, nil, &out); err != nil {
		if api.IsHTTPErrorStatus(err, http.StatusNotFound) {
			return nil, fmt.Errorf("project trail #%d not found in %s/%s", number, t.Host, t.Project)
		}
		return nil, fmt.Errorf("read project trail #%d: %w", number, err)
	}
	if err := t.validateResponse(out); err != nil {
		return nil, err
	}
	if out.Number != number {
		return nil, errors.New("project trail response identity does not match the request")
	}
	t.TrailID, t.Number = out.ID, out.Number
	return t, nil
}

func resolveBranchProjectTrail(cmd *cobra.Command, branch string) (_ *projectTrailTarget, err error) {
	if err := ensureTrailRepoHasTarget(cmd, branch != "", "pass --branch or a project trail ID"); err != nil {
		return nil, err
	}
	ctx := cmd.Context()
	forge, owner, repo, err := resolveTrailRepoOrRemote(ctx, trailRepoFlag(cmd))
	if err != nil {
		return nil, err
	}
	branch, err = resolveTrailBranch(ctx, branch)
	if err != nil {
		return nil, err
	}
	client, repoID, err := newTrailAPIClient(ctx, trailInsecureHTTP(cmd), forge, owner, repo)
	if err != nil {
		return nil, renderDataAPIAuthError(ctx, cmd.ErrOrStderr(), owner+"/"+repo, err)
	}
	if trailRepoFlag(cmd) == "" {
		defer func() { noteTrailCommandEnablement(ctx, client, repoID, err) }()
	}
	base, err := trailRepoBasePath(repoID)
	if err != nil {
		return nil, err
	}
	change, err := findTrailByBranchAtPath(ctx, client, base, branch)
	if err != nil {
		return nil, err
	}
	return openTrailParentTarget(cmd, change, repo, trailRepoAccess{Client: client, BasePath: base, RepoID: repoID}, fmt.Sprintf("branch %q", branch))
}

// openTrailParentTarget routes to the project parent a branch's Change points
// at. An absent parent may be inaccessible or unresolved, so this never falls
// back to a repo-scoped read; --project, when given, must name that parent.
// subject names the work in errors, e.g. `branch "feature/x"` or `change cli/7`;
// repo is the repository the work was found in, and access its client.
func openTrailParentTarget(cmd *cobra.Command, change *api.TrailResource, repo string, access trailRepoAccess, subject string) (*projectTrailTarget, error) {
	if change == nil || change.Parent == nil || !looksLikeULID(change.Parent.ID) {
		return nil, fmt.Errorf("%s has no discoverable project trail; pass the project trail's ID or number as the trail argument, with --project naming its project (a missing parent may be inaccessible or unresolved)", subject)
	}
	parent := *change.Parent
	if ref := projectTrailProjectFlag(cmd); ref != "" {
		host, project, err := parseTrailProjectFlag(cmd, ref)
		if err != nil {
			return nil, err
		}
		if parent.Host != host || !strings.EqualFold(parent.Project, project) {
			return nil, errors.New("branch's parent does not belong to --project")
		}
		if err := checkTrailProjectPin(cmd.Context(), parent.ProjectID); err != nil {
			return nil, err
		}
	}
	core, err := newProjectTrailCoreClient()
	if err != nil {
		return nil, renderDataAPIAuthError(cmd.Context(), cmd.ErrOrStderr(), "", fmt.Errorf("project control plane: %w", err))
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), requiredCellResolveTimeout)
	defer cancel()
	target, err := openProjectTrailTarget(ctx, core, parent, trailInsecureHTTP(cmd))
	if err != nil {
		return nil, renderDataAPIAuthError(cmd.Context(), cmd.ErrOrStderr(), "", err)
	}
	target.Change = &projectTrailCurrentChange{ID: change.ID, Repo: repo, Access: access}
	return target, nil
}

// label names the trail for people: its project number when the resolution
// path learned it, otherwise the ULID the caller gave.
func (t *projectTrailTarget) label() string {
	if t.Number > 0 {
		return "trail #" + strconv.Itoa(t.Number)
	}
	return "trail " + t.TrailID
}

func (t *projectTrailTarget) path() string { return t.BasePath + "/" + url.PathEscape(t.TrailID) }

func (t *projectTrailTarget) read(ctx context.Context) (api.ProjectTrail, string, error) {
	var out api.ProjectTrail
	etag, err := t.Client.ProjectTrailRequest(ctx, http.MethodGet, t.path(), nil, nil, &out)
	if err != nil {
		return out, "", fmt.Errorf("read project trail: %w", err)
	}
	if err := t.validateResponse(out); err != nil {
		return out, "", err
	}
	return out, etag, nil
}

func (t *projectTrailTarget) validateResponse(out api.ProjectTrail) error {
	if !looksLikeULID(out.ID) || out.ProjectID != t.ProjectID || (t.TrailID != "" && out.ID != t.TrailID) {
		return errors.New("project trail response identity does not match the request")
	}
	return nil
}
