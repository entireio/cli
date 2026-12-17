package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/internal/coreapi"
)

// Control-plane commands reference orgs and projects by their parent ULID in
// many places (repo create --project, project create --owner, org/project grant
// <id>, …). ULIDs are unfriendly to type, so these refs also accept a human
// name: looksLikeULID decides which form was given, and the resolveXRef helpers
// turn a name into its ULID. A ULID is always passed straight through with no
// network call. A project or repo name is resolved by the control plane's O(1),
// case-insensitive by-name lookup (the server matches on lower(name) and returns
// the single match under the response's singular `project`/`repo` field, or
// 404). An org name is different: org names are labels, not identifiers, so
// the CLI matches the name against the caller's own org listing instead of a
// global lookup.

// providerGitHub is the identity-provider slug for GitHub-backed accounts, the
// provider half of a qualified grantee handle like "github:alice". GitHub is the
// only provider with backing accounts today; other slugs resolve once they exist
// server-side.
//
// Three unrelated concerns spell GitHub the same way, and each keeps its own
// constant so a rename upstream moves one of them rather than all three: this
// one (which account provider backs a grantee), repoProviderGitHub below (which
// forge backs a repository), and setup.go's checkpointProviderGitHub (which
// service hosts a repo's checkpoints).
const providerGitHub = "github"

// repoProviderGitHub and repoProviderEntire are the values of a repository's
// `provider` field; the wire enum is "github" | "entire". They answer "which
// forge backs this repo", which is a different question from providerGitHub's
// "which provider backs this account" — see the note there.
//
// The field is optional and open on the client (normalize.go drops it from
// `required` and strips its enum), so a caller must test for the value it
// wants and treat everything else as unknown rather than as the other one.
const (
	repoProviderGitHub = "github"
	repoProviderEntire = "entire"
)

// projectRefClient and repoRefClient are the narrow control-plane surfaces the
// name resolvers need. Keeping the helpers on interfaces lets repo-scoped
// callers resolve a native /et/<project>/<repo> identity with the same client
// they use to locate its home cell.
type projectRefClient interface {
	projectGetter
	ListProjects(ctx context.Context, params coreapi.ListProjectsParams) (*coreapi.ListProjectsOutputBody, error)
	ResolveProject(ctx context.Context, params coreapi.ResolveProjectParams) (*coreapi.ResolveProjectOutputBody, error)
}

type repoRefClient interface {
	projectRefClient
	ListProjectRepos(ctx context.Context, params coreapi.ListProjectReposParams) (*coreapi.ListProjectReposOutputBody, error)
	ResolveRepos(ctx context.Context, request *coreapi.ResolveReposInputBody) (*coreapi.ResolveReposResponse, error)
	GetRepo(ctx context.Context, params coreapi.GetRepoParams) (*coreapi.RepoHeaders, error)
}

// looksLikeULID reports whether s has the shape of a ULID: 26 characters drawn
// from Crockford base32 (digits plus uppercase letters, excluding I, L, O, U).
// The check is shape-only and case-insensitive on the alphabet; it never hits
// the network. A name that happened to be 26 valid base32 characters would be
// misread as an id, but real org/project names don't take that form, and the
// user can always fall back to the explicit ULID. The first character is at
// most 7: 26 base32 characters carry 130 bits, and a ULID is 128.
func looksLikeULID(s string) bool {
	if len(s) != 26 || s[0] < '0' || s[0] > '7' {
		return false
	}
	for _, r := range strings.ToUpper(s) {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'A' && r <= 'Z' && r != 'I' && r != 'L' && r != 'O' && r != 'U':
		default:
			return false
		}
	}
	return true
}

// isCoreNotFound reports whether err is a control-plane 404. The by-name lookups
// (ListProjects/ListProjectRepos with ?name=) return 404 when nothing matches;
// callers turn that into a friendly "no X named" message.
func isCoreNotFound(err error) bool {
	var se *coreapi.ErrorModelStatusCode
	return errors.As(err, &se) && se.StatusCode == http.StatusNotFound
}

// resolveOrgRefResolved is resolveOrgRef plus the server's name for the org:
// a ULID ref costs no lookup and reports no name, a name ref reports the
// server's own record of it.
func resolveOrgRefResolved(ctx context.Context, c *coreapi.Client, ref string) (resolvedRef, error) {
	if looksLikeULID(ref) {
		return resolvedRef{ID: ref}, nil
	}
	orgs, err := listAllOrgs(ctx, c)
	if err != nil {
		return resolvedRef{}, fmt.Errorf("list orgs: %w", err)
	}
	var exact, folded []coreapi.Org
	for _, org := range orgs {
		switch {
		case org.Name == ref:
			exact = append(exact, org)
		case strings.EqualFold(org.Name, ref):
			folded = append(folded, org)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = folded
	}
	switch len(matches) {
	case 0:
		return resolvedRef{}, noOrgNamedErr(ref)
	case 1:
		return resolvedRef{ID: matches[0].ID, Name: matches[0].Name}, nil
	default:
		return resolvedRef{}, &ambiguousOrgError{name: ref, matches: matches}
	}
}

// resolveOrgRef turns an org reference (ULID or name) into its ULID. A ULID is
// returned unchanged. A name is matched case-insensitively against the
// caller's own org listing (`GET /api/v1/orgs`, every page): org names are
// not unique across accounts, so the server's global ?name= lookup is not
// used. An exact-case match takes precedence over case-folded ones, so "acme"
// still resolves when the caller also sees "ACME". One match resolves; several
// are an ambiguousOrgError, since only the ULID can tell same-named orgs apart.
func resolveOrgRef(ctx context.Context, c *coreapi.Client, ref string) (string, error) {
	r, err := resolveOrgRefResolved(ctx, c, ref)
	return r.ID, err
}

// resolveAccountRef turns an account reference into its ULID. A ULID passes
// through unchanged; otherwise the ref is a provider-qualified handle (e.g.
// "github:alice") resolved via the control plane. We support github-backed
// user accounts today; other providers will resolve once they exist server-side.
func resolveAccountRef(ctx context.Context, c *coreapi.Client, ref string) (string, error) {
	if looksLikeULID(ref) {
		return ref, nil
	}
	provider, handle, err := parseGranteeHandle(ref)
	if err != nil {
		return "", err
	}
	id, err := c.ResolveHandle(ctx, coreapi.ResolveHandleParams{Provider: provider, Handle: handle})
	if err != nil {
		return "", err
	}
	// ResolvedIdentity.AccountId is a plain string, so a handle that resolves to
	// an identity with no backing account would silently forward "" as the owner
	// ULID and fail later with an opaque server-side create error. Catch it here.
	if id.AccountId == "" {
		return "", fmt.Errorf("handle %q resolved to no account", ref)
	}
	return id.AccountId, nil
}

// resolveGranteeProvider turns a grantee reference into the (provider,
// providerUserId) pair the grant/membership "by provider" routes key on. The
// reference is a provider-qualified handle (e.g. "github:alice"); it is
// resolved through the control plane to the provider's stable numeric user id.
// The friendly handle alone is not what the grant routes accept — passing it as
// --provider-user-id was the COR-699 footgun ("provider identity not found") —
// so the CLI always resolves it first. A bare account ULID is rejected here:
// the by-provider routes can't be addressed by ULID, and there is no reverse
// account→provider-id lookup. No caller takes one either — the grant commands
// refuse a typed ULID outright, and the one path that revokes by ULID reads it
// off a listing row and goes straight to the typed-id route.
func resolveGranteeProvider(ctx context.Context, c *coreapi.Client, ref string, takesTeams bool) (provider, providerUserID string, err error) {
	// A ULID is a tempting paste from `grant … list` (which prints the grantee
	// ID), but the by-provider routes can't be addressed by ULID. Reject it with
	// a message that points at the form this command actually wants, rather than
	// letting parseQualifiedHandle dangle a "(or a ULID)" hint that doesn't apply.
	if err := ensureGranteeIsHandle(ref); err != nil {
		return "", "", &granteeUnresolvedError{err}
	}
	p, handle, err := parseGranteeHandle(ref)
	if err != nil {
		return "", "", &granteeUnresolvedError{err}
	}
	id, err := c.ResolveHandle(ctx, coreapi.ResolveHandleParams{Provider: p, Handle: handle})
	if err != nil {
		if isCoreNotFound(err) {
			return "", "", &granteeUnresolvedError{fmt.Errorf("no %s identity for handle %q; %s", p, identityFor(p).displayHandle(handle), granteeFormsHint("grantee", takesTeams))}
		}
		return "", "", err
	}
	if id.ProviderUserId == "" {
		return "", "", &granteeUnresolvedError{fmt.Errorf("handle %q resolved to no provider user id", ref)}
	}
	// Prefer the server-normalized provider over the raw prefix, falling back to
	// the input when the response omits it.
	if id.Provider != "" {
		p = id.Provider
	}
	return p, id.ProviderUserId, nil
}

// granteeFormsHint lists the forms a grantee takes, for a lookup that found no
// identity. The list is examples only and never gates a request: a provider
// Core adds later resolves without it.
func granteeFormsHint(subject string, takesTeams bool) string {
	const handles = "a handle like github:alice, google:<id>, workos:<id>"
	if takesTeams {
		return fmt.Sprintf("a %s is team:<name> or %s", subject, handles)
	}
	return fmt.Sprintf("a %s is %s", subject, handles)
}

// granteeUnresolvedError is a grantee handle that names no usable provider
// identity. It is a fact about that grantee, not about the request, which is
// what lets a batch of grants move on to the next one (grantFailureIsFatal).
type granteeUnresolvedError struct{ err error }

func (e *granteeUnresolvedError) Error() string { return e.err.Error() }
func (e *granteeUnresolvedError) Unwrap() error { return e.err }

// ensureGranteeIsHandle rejects an account ULID as a grantee. A grantee is a
// provider-qualified handle and nothing else: the by-provider routes cannot be
// addressed by ULID, there is no reverse account→provider-id lookup, and a
// listing's grantee id is an internal identifier the interface does not ask
// anyone to copy. Commands call it before resolving their target, so a grantee
// that cannot work costs no lookup.
func ensureGranteeIsHandle(ref string) error {
	if looksLikeULID(ref) {
		return fmt.Errorf("grantee %q is an account ULID; this command needs a provider-qualified handle like \"github:alice\"", ref)
	}
	// Reuse the split rule, not its message: parseQualifiedHandle also serves
	// `project create --owner`, where a ULID IS accepted and its "(or a ULID)"
	// is true. On a grantee that would offer a form this command refuses.
	if _, _, err := parseQualifiedHandle(ref); err != nil {
		return fmt.Errorf("grantee %q must be a provider-qualified handle like \"github:alice\"", ref)
	}
	return nil
}

// parseQualifiedHandle splits a provider-qualified handle like "github:alice"
// into its provider ("github") and handle ("alice"). Accounts are addressed by
// this friendly form; a value with no "provider:" prefix is rejected so the
// user gets a clear hint rather than a confusing lookup miss.
func parseQualifiedHandle(ref string) (provider, handle string, err error) {
	provider, handle, ok := strings.Cut(ref, ":")
	if !ok || provider == "" || handle == "" {
		return "", "", fmt.Errorf("account %q must be a qualified handle like \"github:alice\" (or a ULID)", ref)
	}
	return provider, handle, nil
}

// formatQualifiedHandle renders a provider and handle in the form every grant
// command accepts as a grantee ("github:alice"). Inverse of
// parseQualifiedHandle, and deliberately adjacent to it so the two spellings
// cannot drift.
//
// An empty provider yields the bare handle rather than ":alice", which parses
// as nothing and would be a grantee string no command accepts.
func formatQualifiedHandle(provider, handle string) string {
	if provider == "" {
		return handle
	}
	return provider + ":" + handle
}

// controlPlaneProject is a project reference as typed (raw) and as looked up
// (value). forge is et for et/<name>, gh for gh/<owner>, and empty for the
// older forms, a bare name or a project ULID, which still resolve but are no
// longer shown anywhere. An et/<name> reference is always a name, even one
// shaped like a ULID: project names may be 26 base32 characters, and reading
// such a name as an ID is what the prefix rules out.
type controlPlaneProject struct {
	raw, value, forge string
}

// isID reports whether the reference is a project ULID rather than a name.
func (p controlPlaneProject) isID() bool { return p.forge == "" && looksLikeULID(p.value) }

// isMirror reports whether the reference is gh/<owner>, a GitHub owner's
// mirror project.
func (p controlPlaneProject) isMirror() bool { return p.forge == mirrorCloneForge }

// parseControlPlaneProject reads a project reference: et/<name> or
// gh/<owner> (parseTrailProjectRef's grammar), or a bare name or ULID as
// older scripts pass. The value keeps the case typed: the server matches
// names as it was given them.
func parseControlPlaneProject(ref string) (controlPlaneProject, error) {
	forge, value, ok := strings.Cut(trimForgeSlash(ref), "/")
	if !ok {
		return controlPlaneProject{raw: ref, value: ref}, nil
	}
	if _, _, err := parseTrailProjectRef(ref); err != nil {
		return controlPlaneProject{}, err
	}
	return controlPlaneProject{raw: ref, value: value, forge: forge}, nil
}

// projectRefsWhere is where a user finds every project's reference.
const projectRefsWhere = "the REF column of 'entire project list'"

func invalidProjectRefError(ref string) error {
	return fmt.Errorf("invalid project %q: use %s/<name> or %s/<owner> (%s)", ref, nativeCloneForge, mirrorCloneForge, projectRefsWhere)
}

// validBareProjectName reports whether name is a valid et/ or gh/ value.
func validBareProjectName(name string) bool {
	_, _, err := parseTrailProjectRef(nativeCloneForge + "/" + name)
	return err == nil
}

// resolveProjectRefResolved resolves a project reference to its ULID, with
// the server's name, the project's et/ or gh/ reference (Ref, which output
// names it by), and whether it is a GitHub owner's project. A ULID passes
// through with none of them: the caller typed the ID, and the command's own
// request answers for it.
func resolveProjectRefResolved(ctx context.Context, c projectRefClient, ref string) (resolvedRef, error) {
	return resolveProjectRefAs(ctx, c, ref, false)
}

// resolveProjectRefNamed is resolveProjectRefResolved for callers that need
// to know what the project is whatever form it came in: commands that refuse
// a GitHub owner's project, and output that names it. A ULID costs one
// GetProject.
func resolveProjectRefNamed(ctx context.Context, c projectRefClient, ref string) (resolvedRef, error) {
	return resolveProjectRefAs(ctx, c, ref, true)
}

func resolveProjectRefAs(ctx context.Context, c projectRefClient, ref string, lookUpID bool) (resolvedRef, error) {
	p, err := parseControlPlaneProject(ref)
	if err != nil {
		return resolvedRef{}, err
	}
	if p.isID() && !lookUpID {
		return resolvedRef{ID: p.value}, nil
	}
	project, err := resolveParsedProject(ctx, c, p)
	if err != nil {
		return resolvedRef{}, err
	}
	r := projectResolved(project)
	if r.Ref == "" && p.forge != "" {
		// Core named no owner for a GitHub project: the reference typed is
		// the one it matched.
		r.Ref = strings.ToLower(p.forge + "/" + p.value)
	}
	return r, nil
}

// resolveProjectRef turns a project reference into its ULID; see
// resolveProjectRefResolved.
func resolveProjectRef(ctx context.Context, c projectRefClient, ref string) (string, error) {
	r, err := resolveProjectRefResolved(ctx, c, ref)
	return r.ID, err
}

// resolveProject looks a project reference up, a ULID included, and returns
// the server's record.
func resolveProject(ctx context.Context, c projectRefClient, ref string) (coreapi.Project, error) {
	p, err := parseControlPlaneProject(ref)
	if err != nil {
		return coreapi.Project{}, err
	}
	return resolveParsedProject(ctx, c, p)
}

func resolveParsedProject(ctx context.Context, c projectRefClient, p controlPlaneProject) (coreapi.Project, error) {
	switch {
	case p.isMirror():
		return resolveMirrorProject(ctx, c, p)
	case p.isID():
		// The ID is not echoed: some callers resolve IDs the user never typed.
		return resolveProjectByID(ctx, c, p.value, "that project")
	}
	project, err := resolveProjectByName(ctx, c, p.value)
	if p.forge == "" && errors.Is(err, errNamedRefNotFound) {
		return coreapi.Project{}, bareProjectMissError(p.value)
	}
	return project, err
}

// bareProjectMissError is a bare name that names no Entire project: it may be
// a GitHub owner, which is gh/<owner>, so both references are offered.
func bareProjectMissError(name string) error {
	if !validBareProjectName(name) {
		return noProjectNamedErr(name)
	}
	return &namedRefNotFoundError{message: fmt.Sprintf(
		"no Entire project named %q; for the GitHub owner %s use %s/%s (%s shows every reference)",
		name, name, mirrorCloneForge, name, projectRefsWhere)}
}

// projectResolved names a project the server returned.
func projectResolved(p coreapi.Project) resolvedRef {
	return resolvedRef{ID: p.ID, Name: p.Name, Ref: projectRef(p), Mirror: isMirrorProjectName(p.Name)}
}

// projectGetter is the one lookup resolveProjectByID needs, which the
// control-plane and trail core clients both have.
type projectGetter interface {
	GetProject(ctx context.Context, params coreapi.GetProjectParams) (*coreapi.Project, error)
}

// resolveProjectByID reads a project by ID; label names it in errors.
func resolveProjectByID(ctx context.Context, c projectGetter, id, label string) (coreapi.Project, error) {
	project, err := c.GetProject(ctx, coreapi.GetProjectParams{ProjectId: id})
	switch {
	case err == nil:
		return *project, nil
	case isCoreNotFound(err):
		return coreapi.Project{}, &namedRefNotFoundError{message: label + " does not exist or is not visible to your login"}
	case coreapi.APIErrorStatus(err) == http.StatusForbidden:
		return coreapi.Project{}, errors.New("your login does not have access to " + label)
	}
	return coreapi.Project{}, fmt.Errorf("get project: %w", err)
}

// resolveMirrorProject resolves gh/<owner> through Core's project resolver,
// the lookup trail commands use for the same reference. It fails closed
// unless Core answers with that owner's GitHub project.
func resolveMirrorProject(ctx context.Context, c projectRefClient, p controlPlaneProject) (coreapi.Project, error) {
	out, err := c.ResolveProject(ctx, coreapi.ResolveProjectParams{ForgePrefix: coreapi.ResolveProjectForgePrefix(p.forge), Project: p.value})
	// Plain errors for 404 and 403: control-plane commands render a wrapped
	// Core error as Core's own detail, which would drop the reference.
	switch coreapi.APIErrorStatus(err) {
	case http.StatusNotFound:
		return coreapi.Project{}, &namedRefNotFoundError{message: fmt.Sprintf("project %s does not exist or is not visible to your login; check that the GitHub owner is connected to Entire", p.raw)}
	case http.StatusForbidden:
		return coreapi.Project{}, fmt.Errorf("your login does not have access to project %s", p.raw)
	}
	if err != nil {
		return coreapi.Project{}, fmt.Errorf("resolve project %s: %w", p.raw, err)
	}
	if string(out.Reference.ForgePrefix) != p.forge || !strings.EqualFold(out.Reference.Project, p.value) ||
		!looksLikeULID(out.Project.ID) || !isMirrorProjectName(out.Project.Name) {
		return coreapi.Project{}, fmt.Errorf("core resolved %s to a project that is not that GitHub owner's", p.raw)
	}
	return out.Project, nil
}

// resolveProjectByName is the by-name half of resolveProjectRef, for callers
// that already know the value is a name: a path segment is one by construction,
// and a project can legitimately be NAMED like a ULID (the server's rules admit
// 26 base32 characters), so sending it through the ULID passthrough would
// silently read a name as an id.
func resolveProjectByName(ctx context.Context, c projectRefClient, name string) (coreapi.Project, error) {
	out, err := c.ListProjects(ctx, coreapi.ListProjectsParams{Name: coreapi.NewOptString(name)})
	if err != nil {
		if isCoreNotFound(err) {
			return coreapi.Project{}, noProjectNamedErr(name)
		}
		return coreapi.Project{}, fmt.Errorf("list projects: %w", err)
	}
	project, ok := out.Project.Get()
	if !ok {
		return coreapi.Project{}, noProjectNamedErr(name)
	}
	return project, nil
}

// resolveRepoRefResolved turns a repo reference into its ULID, plus the
// server's name for whatever it resolved to. A ULID passes through. A native
// path ref (`/et/<project>/<repo>` or `/gh/<owner>/<repo>`, the forms the
// API returns and `repo clone` accepts) carries its own project scope. A bare name requires a
// project scope (projectRef, et/<name>, or an older bare name or ULID) because repo names are
// unique only within a project. Either way the repo is resolved via the
// server's case-insensitive by-name lookup, scoped to that project.
//
// Repo names can never contain '/' (see nativeRepoRe), so any slash-bearing
// ref is dispatched to the path grammar and never sent to the by-name lookup —
// and per #2252 a ref must name its forge: a bare `<a>/<b>` is refused with a
// suggestion rather than read as native. A gh/ project or path is looked up
// as a GitHub repo, never as an Entire one: `--project gh/acme web` is the
// mirror acme/web, not /et/acme/web.
func resolveRepoRefResolved(ctx context.Context, c repoRefClient, ref, projectRef string) (resolvedRef, error) {
	if looksLikeULID(ref) {
		return resolvedRef{ID: ref}, nil
	}
	// After the ULID passthrough: a repo ULID ignores --project (with a warning,
	// see warnRedundantProjectFlag), so even an unusable one must not fail it.
	var project controlPlaneProject
	if projectRef != "" {
		var err error
		if project, err = parseControlPlaneProject(projectRef); err != nil {
			return resolvedRef{}, err
		}
	}
	// Dispatch on the ref as given, not on trimRefPrefix's output: trimming
	// first would let `/web` (leading slash, one segment) slip through to the
	// by-name lookup with the slash still in it — a guaranteed server 404,
	// since names can never contain '/'.
	if strings.Contains(strings.TrimSpace(ref), "/") {
		return resolveRepoPathRef(ctx, c, ref, project)
	}
	if projectRef == "" {
		return resolvedRef{}, fmt.Errorf("repo %q is a name; pass --project %s/<name> or %s/<owner> to resolve it, use its %s/<project>/<repo> or %s/<owner>/<repo> path, or a repo ULID", ref, nativeCloneForge, mirrorCloneForge, nativeCloneForge, mirrorCloneForge)
	}
	// The path lookup takes names only. A project ULID has no name route, so
	// it stays on the project-scoped listing.
	if project.isMirror() {
		return resolveRepoByForgePath(ctx, c, mirrorCloneForge, project.value, ref)
	}
	if !project.isID() {
		return resolveNativeRepoByPath(ctx, c, project.value, ref)
	}
	return resolveRepoInProject(ctx, c, ref, project.value)
}

// resolveNativeRepoByPath resolves <project>/<repo> through POST /repos/resolve,
// which needs repo#pull only. The project-scoped lookups need project#inspect,
// which a direct repo grant does not confer.
//
// The resolution carries the server's own full name for the repo it matched,
// which is what a success line echoes: printing the path the user typed beside
// whatever ULID was resolved reads as success even when the two disagree.
//
// That echo is the server's alone. FullName is optional, and the loop matches
// on RequestedFullName, so a resolution naming a different FullName is still
// accepted; substituting the composed ref when the field is absent would render
// the user's own spelling as a canonical path the server never confirmed. With
// no name to echo, Name stays empty and resolvedRefLabel falls back to
// `ref (id)`.
//
// The server answers unknown and unauthorized alike, so the miss is one error.
// It wraps errNamedRefNotFound so routing callers classify it as definitive.
func resolveNativeRepoByPath(ctx context.Context, c repoRefClient, project, repoName string) (resolvedRef, error) {
	return resolveRepoByForgePath(ctx, c, nativeCloneForge, project, repoName)
}

// resolveRepoByForgePath is resolveNativeRepoByPath for either forge: an et/
// <project>/<repo> asks for the Entire repo, a gh/<owner>/<repo> for the
// GitHub one, so one forge's path never resolves the other's repo. A GitHub
// address that was detached into an Entire project is refused with its new
// path rather than acted on.
func resolveRepoByForgePath(ctx context.Context, c repoRefClient, forge, owner, repoName string) (resolvedRef, error) {
	provider := repoProviderEntire
	if forge == mirrorCloneForge {
		provider = repoProviderGitHub
	}
	fullName := owner + "/" + repoName
	out, err := c.ResolveRepos(ctx, &coreapi.ResolveReposInputBody{
		Repositories: []coreapi.RepoReference{{Provider: provider, FullName: fullName}},
	})
	if err != nil {
		return resolvedRef{}, fmt.Errorf("resolve repo: %w", err)
	}
	for _, r := range out.Resolutions {
		if r.Provider != provider || !strings.EqualFold(r.RequestedFullName, fullName) {
			continue
		}
		if r.Status == coreapi.RepoResolutionStatusMoved {
			return resolvedRef{}, movedRepoErr(forge, fullName, r.MovedTo)
		}
		if r.Status == coreapi.RepoResolutionStatusUnavailable || r.Status == coreapi.RepoResolutionStatusNoMirror {
			break
		}
		if id := strings.TrimSpace(r.RepoId.Or("")); id != "" {
			return resolvedRef{ID: id, Name: forgeRepoPath(forge, r.FullName.Or(""))}, nil
		}
	}
	return resolvedRef{}, noRepoAtPathErr(forge, owner, repoName)
}

// movedRepoErr refuses an address Core reports as moved, naming where to.
func movedRepoErr(forge, fullName string, to coreapi.OptRepoReference) error {
	from := qualifyRepoRef(forge, fullName)
	if ref, ok := to.Get(); ok && ref.Provider == repoProviderEntire && strings.TrimSpace(ref.FullName) != "" {
		return fmt.Errorf("repo %s was detached and moved to %s; use that path", from, nativeRepoPath(ref.FullName))
	}
	return fmt.Errorf("repo %s was moved; run `entire repo view %s` for its new address", from, from)
}

// forgeRepoPath is nativeRepoPath for either forge.
func forgeRepoPath(forge, fullName string) string {
	trimmed := strings.Trim(strings.TrimSpace(fullName), "/")
	if trimmed == "" {
		return ""
	}
	return qualifyRepoRef(forge, trimmed)
}

// nativeRepoPath spells a <project>/<repo> full name the way the user addresses
// it, so the echoed identifier is a ref they could paste back.
func nativeRepoPath(fullName string) string {
	return forgeRepoPath(nativeCloneForge, fullName)
}

// resolveRepoRef turns a repo reference into its ULID; see
// resolveRepoRefResolved for the full grammar this dispatches through.
func resolveRepoRef(ctx context.Context, c repoRefClient, ref, projectRef string) (string, error) {
	r, err := resolveRepoRefResolved(ctx, c, ref, projectRef)
	return r.ID, err
}

// resolveRepoPathRef resolves a slash-bearing repo ref: `/et/<project>/<repo>`
// or `/gh/<owner>/<repo>` (leading slash optional, `.git` suffix dropped —
// parseNativeCloneRef and parseMirrorCloneRef own those grammars). The ref
// names its own project, so a --project given alongside it is checked for
// agreement rather than trusted or ignored: a reference or name compares
// case-insensitively (the server matches lower(name) and project names are
// globally unique) before any request; a ULID compares against the resolved
// repo's owning project, which costs one GetRepo. A gh/ path takes only its
// own gh/<owner> project.
func resolveRepoPathRef(ctx context.Context, c repoRefClient, ref string, projectFlag controlPlaneProject) (resolvedRef, error) {
	if declaresForge(ref, mirrorCloneForge) {
		_, owner, repoName, err := parseMirrorCloneRef(ref)
		if err != nil {
			return resolvedRef{}, fmt.Errorf("invalid repo ref %q: %w", ref, err)
		}
		named := mirrorCloneForge + "/" + owner
		if projectFlag.raw != "" && !projectFlag.isID() && (!projectFlag.isMirror() || !strings.EqualFold(projectFlag.value, owner)) {
			return resolvedRef{}, projectMismatchErr(projectFlag.raw, named, ref)
		}
		resolved, err := resolveRepoByForgePath(ctx, c, mirrorCloneForge, owner, repoName)
		if err != nil {
			return resolvedRef{}, err
		}
		return resolved, checkRepoOwningProject(ctx, c, resolved.ID, projectFlag, named, ref)
	}
	project, repoName, parseErr := parseNativeCloneRef(ref)
	if parseErr != nil {
		if declaresForge(ref, nativeCloneForge) {
			return resolvedRef{}, fmt.Errorf("invalid repo ref %q: %w", ref, parseErr)
		}
		// A bare <a>/<b> names no forge (#2252): suggest each reading that
		// would parse, instead of guessing one or 404ing a by-name lookup that
		// can never match a slash-bearing name.
		if suggestions := bareRefSuggestions(ref); len(suggestions) > 0 {
			// The suggested path names its own project, so a --project already
			// on the command line would fail the agreement check below on the
			// very next run. Say so here rather than making them find out.
			drop := ""
			if projectFlag.raw != "" {
				drop = fmt.Sprintf(" (and drop --project %q, which the path supplies)", projectFlag.raw)
			}
			return resolvedRef{}, fmt.Errorf("repo ref %q must name its forge — did you mean %s?%s", ref, strings.Join(suggestions, " or "), drop)
		}
		return resolvedRef{}, fmt.Errorf("invalid repo ref %q: expected %s/<project>/<repo>, %s/<owner>/<repo>, a repo name with --project, or a repo ULID", ref, nativeCloneForge, mirrorCloneForge)
	}
	if projectFlag.raw != "" && !projectFlag.isID() && (projectFlag.isMirror() || !strings.EqualFold(projectFlag.value, project)) {
		return resolvedRef{}, projectMismatchErr(projectFlag.raw, nativeCloneForge+"/"+project, ref)
	}
	resolved, err := resolveNativeRepoByPath(ctx, c, project, repoName)
	if err != nil {
		return resolvedRef{}, err
	}
	return resolved, checkRepoOwningProject(ctx, c, resolved.ID, projectFlag, nativeCloneForge+"/"+project, ref)
}

// checkRepoOwningProject compares a --project ULID with the resolved repo's
// owning project (a mirror's is its owner's gh/ project); any other flag was
// already compared by name.
func checkRepoOwningProject(ctx context.Context, c repoRefClient, repoID string, projectFlag controlPlaneProject, named, ref string) error {
	if !projectFlag.isID() {
		return nil
	}
	repo, err := c.GetRepo(ctx, coreapi.GetRepoParams{RepoId: repoID})
	if err != nil {
		return fmt.Errorf("get repo: %w", err)
	}
	if !strings.EqualFold(projectFlag.value, repo.Response.OwningProjectId) {
		return projectMismatchErr(projectFlag.raw, named, ref)
	}
	return nil
}

// resolveRepoPathResolved resolves the one repo spelling `repo grant` accepts,
// the native /et/<project>/<repo> path. A ULID or a bare name is refused: the
// path names the repo the way the API and `repo clone` do, and access
// management should not need a lookup to know which project it is touching.
// The grammar is parseNativeCloneRef, shared with clone. Both parsed segments
// are names by construction, so they take the path lookup directly rather than
// resolveRepoRef, whose ULID passthrough would read a ULID-shaped NAME as an
// id.
//
// A ref that never named the et/ token is answered with the accepted shape and
// nothing else, before the parser runs: its "not a native ref" reason is the
// cue to try another grammar, not a message for the user. A ref that named the
// token and got the rest wrong keeps the parser's reason, which already carries
// the shape or the offending name; only the ref is put in front of it, as
// resolveRepoPathRef does.
func resolveRepoPathResolved(ctx context.Context, c repoRefClient, ref string) (resolvedRef, error) {
	if !declaresForge(ref, nativeCloneForge) {
		return resolvedRef{}, fmt.Errorf("repo %q must be an %s/<project>/<repo> path", ref, nativeCloneForge)
	}
	project, repoName, err := parseNativeCloneRef(ref)
	if err != nil {
		return resolvedRef{}, fmt.Errorf("invalid repo ref %q: %w", ref, err)
	}
	return resolveNativeRepoByPath(ctx, c, project, repoName)
}

// resolveRepoPath is resolveRepoPathResolved's ID-returning form, for the
// existing `repo grant` call sites.
func resolveRepoPath(ctx context.Context, c repoRefClient, ref string) (string, error) {
	r, err := resolveRepoPathResolved(ctx, c, ref)
	return r.ID, err
}

func projectMismatchErr(projectRef, project, ref string) error {
	return fmt.Errorf("supplied --project %q does not match the project %q named in %q", projectRef, project, ref)
}

// resolveRepoInProject resolves a repo name inside an already-resolved project
// ULID. Like the org/project endpoints, a name-filtered list returns the single
// match under the response's singular `repo` field (the plural `repos` is only
// populated for an unfiltered page) — reading `repos` here was the COR-699 bug.
func resolveRepoInProject(ctx context.Context, c repoRefClient, name, projID string) (resolvedRef, error) {
	out, err := c.ListProjectRepos(ctx, coreapi.ListProjectReposParams{ProjectId: projID, Name: coreapi.NewOptString(name)})
	if err != nil {
		if isCoreNotFound(err) {
			return resolvedRef{}, noRepoNamedErr(name)
		}
		return resolvedRef{}, fmt.Errorf("list project repos: %w", err)
	}
	repo, ok := out.Repo.Get()
	if !ok {
		return resolvedRef{}, noRepoNamedErr(name)
	}
	return resolvedRef{ID: repo.ID, Name: repoDisplayName(repo)}, nil
}

func noOrgNamedErr(name string) error {
	return &orgNotFoundError{name: name}
}

// orgNotFoundError is a by-name org lookup miss. It is typed so a command that
// addresses orgs by name only can word the hint without the ULID alternative.
type orgNotFoundError struct{ name string }

func (e *orgNotFoundError) Error() string {
	return fmt.Sprintf("no org named %q (run `entire org list` to see names, or pass a ULID)", e.name)
}

// ambiguousOrgError is a by-name org lookup with more than one match in the
// caller's own orgs. The message lists each match so the user can pick a ULID.
type ambiguousOrgError struct {
	name    string
	matches []coreapi.Org
}

func (e *ambiguousOrgError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d orgs are named %q; pass the ULID instead:", len(e.matches), e.name)
	for _, org := range e.matches {
		fmt.Fprintf(&b, "\n  %s  %s", org.Name, org.ID)
	}
	return b.String()
}

var errNamedRefNotFound = errors.New("named reference not found")

// namedRefNotFoundError preserves the actionable user-facing message while
// allowing repository-routing callers to classify a definitive lookup miss.
type namedRefNotFoundError struct{ message string }

func (e *namedRefNotFoundError) Error() string { return e.message }
func (e *namedRefNotFoundError) Unwrap() error { return errNamedRefNotFound }

func noProjectNamedErr(name string) error {
	return &namedRefNotFoundError{message: fmt.Sprintf("no project named %q (run `entire project list` to see references)", name)}
}

func noRepoNamedErr(name string) error {
	msg := fmt.Sprintf("no repo named %q in that project (run `entire repo list --project et/<project>` to see names)", name)
	return &namedRefNotFoundError{message: msg + gitSuffixMissHint(name)}
}

// noRepoAtPathErr carries the same suffix hint as noRepoNamedErr. A bare name
// with a project given by NAME lands here, not there (see
// resolveRepoRefResolved), and the server's resolve endpoint matches the name
// as sent, so `widgets.git --project acme` misses exactly as it does with a
// project ULID and needs the same explanation.
func noRepoAtPathErr(forge, owner, repoName string) error {
	msg := fmt.Sprintf("repo %s/%s/%s not found or not shared with you", forge, owner, repoName)
	return &namedRefNotFoundError{message: msg + gitSuffixMissHint(repoName)}
}

// gitSuffixMissHint explains a lookup miss on a name ending in `.git`, or
// returns "" when the name does not. The hint is built into the message rather
// than wrapped around the error: repository routing classifies a definitive
// miss through errNamedRefNotFound, and wrapping would either hide that or
// duplicate it.
func gitSuffixMissHint(name string) string {
	trimmed, had := gitremote.CutGitDirSuffix(name)
	if !had || trimmed == "" {
		return ""
	}
	return fmt.Sprintf("; %q is never part of a repo name, so if you meant %q, drop the suffix", gitDirSuffix, trimmed)
}

// resolvedRef is what a delete resolver reports: the ULID to act on, and the
// server's own identifier for whatever that ULID turned out to be.
//
// Name is the most specific spelling the server supplied — a repo's
// /et/<project>/<repo> path when it has one, otherwise its bare name. It is
// empty for a ULID ref, where no lookup happened and fetching a name would cost
// a round trip for a question the user did not ask.
type resolvedRef struct {
	ID   string
	Name string
	// Ref is a project's et/<name> or gh/<owner> reference. When set, output
	// names the project by it alone: project IDs are not shown.
	Ref string
	// Mirror is set for a GitHub owner's mirror project.
	Mirror bool
}

// repoDisplayName picks the most specific identifier a repo response carries.
// The path names the project too, which is what makes a mis-resolution obvious
// rather than merely visible.
func repoDisplayName(r coreapi.Repo) string {
	if path, ok := r.Path.Get(); ok && strings.TrimSpace(path) != "" {
		return path
	}
	return r.Name
}

// resolvedRefLabel formats a reference for a success message so it always names
// the resolved ULID, and names the server's identifier for the resource whenever
// a lookup produced one. Echoing only the ref the user typed prints a path
// beside a different repository's ULID and reads as success; see COR-1892. A
// ULID ref returns the id alone: nothing was looked up.
func resolvedRefLabel(ref string, r resolvedRef) string {
	if r.Ref != "" {
		return r.Ref
	}
	if r.Name != "" {
		return fmt.Sprintf("%s (%s)", r.Name, r.ID)
	}
	if ref == r.ID {
		return r.ID
	}
	return fmt.Sprintf("%s (%s)", ref, r.ID)
}

// toProjectList adapts a name-filtered project response — which returns the
// single match under the response's singular `project` field — into a slice for
// list output (empty when the field is unset).
func toProjectList(p coreapi.OptProject) []coreapi.Project {
	if v, ok := p.Get(); ok {
		return []coreapi.Project{v}
	}
	return nil
}
