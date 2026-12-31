package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/internal/coreapi"
)

// ulidShapedName is a valid project NAME that also looks like a ULID.
const ulidShapedName = "0123456789ABCDEFGHJKMNPQR7"

func TestParseControlPlaneProject(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		ref     string
		want    controlPlaneProject
		wantErr string
	}{
		{"widgets", controlPlaneProject{raw: "widgets", value: "widgets"}, ""},
		{ulidProjectWidgets, controlPlaneProject{raw: ulidProjectWidgets, value: ulidProjectWidgets}, ""},
		{"et/widgets", controlPlaneProject{raw: "et/widgets", value: "widgets", forge: "et"}, ""},
		{"et/" + ulidShapedName, controlPlaneProject{raw: "et/" + ulidShapedName, value: ulidShapedName, forge: "et"}, ""},
		{"gh/acme", controlPlaneProject{raw: "gh/acme", value: "acme", forge: "gh"}, ""},
		// A leading / is optional, as repo references print it.
		{"/et/widgets", controlPlaneProject{raw: "/et/widgets", value: "widgets", forge: "et"}, ""},
		{"/gh/acme", controlPlaneProject{raw: "/gh/acme", value: "acme", forge: "gh"}, ""},
		{"/widgets", controlPlaneProject{}, "use et/<name> or gh/<owner>"},
		{"et/", controlPlaneProject{}, "use et/<name> or gh/<owner>"},
		{"et/a/b", controlPlaneProject{}, "use et/<name> or gh/<owner>"},
		{"gl/acme", controlPlaneProject{}, "use et/<name> or gh/<owner>"},
		{"et/my_proj", controlPlaneProject{}, "project names contain only letters, digits, and hyphens"},
		{"gh/my_org", controlPlaneProject{}, "project names contain only letters, digits, and hyphens"},
	} {
		t.Run(tt.ref, func(t *testing.T) {
			t.Parallel()
			got, err := parseControlPlaneProject(tt.ref)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// projectByNameHandler answers the by-name project lookup, recording the name.
func projectByNameHandler(t *testing.T, gotName *string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/projects") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		*gotName = r.URL.Query().Get("name")
		writeJSONResponse(t, w, http.StatusOK, &coreapi.ListProjectsOutputBody{Project: coreapi.NewOptProject(coreapi.Project{Provider: coreapi.ProjectProviderEntire, ID: ulidProjectWidgets, Name: *gotName, OwnerId: ulidOrgAcme, OwnerType: coreapi.ProjectOwnerTypeOrg})})
	}
}

// et/<name> resolves by name, even a name shaped like a ULID, which a bare
// value would pass through as an ID.
func TestResolveProjectRef_EtReference(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"widgets", ulidShapedName} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var got string
			c, calls := resolveTestClient(t, projectByNameHandler(t, &got))
			id, err := resolveProjectRef(context.Background(), c, "et/"+name)
			require.NoError(t, err)
			assert.Equal(t, ulidProjectWidgets, id)
			assert.Equal(t, name, got)
			assert.Equal(t, int64(1), calls.Load())
		})
	}
}

// repo list's resolver reads a ULID-shaped et/ name as a name too.
func TestResolveProjectRefNamed_EtULIDShapedName(t *testing.T) {
	t.Parallel()
	var got string
	c, _ := resolveTestClient(t, projectByNameHandler(t, &got))
	r, err := resolveProjectRefResolved(context.Background(), c, "et/"+ulidShapedName)
	require.NoError(t, err)
	assert.Equal(t, resolvedRef{ID: ulidProjectWidgets, Name: ulidShapedName, Ref: "et/" + strings.ToLower(ulidShapedName)}, r)
	assert.Equal(t, ulidShapedName, got)
}

// mirrorProject is a GitHub owner's mirror project as Core reports it.
var mirrorProject = coreapi.Project{
	Provider: coreapi.ProjectProviderGithub,
	ID:       ulidProjectWidgets, Name: mirrorProjectNamePrefix + ulidOrgAcme,
	OwnerId: ulidOrgAcme, OwnerName: coreapi.NewOptString("acme"), OwnerType: coreapi.ProjectOwnerTypeOrg, Region: "us",
}

func mirrorResolverHandler(t *testing.T, ref coreapi.ProjectReference) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/project-resolver/gh/acme") {
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJSONResponse(t, w, http.StatusOK, &coreapi.ResolveProjectOutputBody{Project: mirrorProject, Reference: ref})
	}
}

// gh/<owner> resolves through Core's project resolver, as trail commands do.
func TestResolveProjectRef_Mirror(t *testing.T) {
	t.Parallel()
	c, calls := resolveTestClient(t, mirrorResolverHandler(t, coreapi.ProjectReference{ForgePrefix: "gh", Project: "acme"}))
	r, err := resolveProjectRefResolved(context.Background(), c, "gh/acme")
	require.NoError(t, err)
	assert.Equal(t, resolvedRef{ID: ulidProjectWidgets, Name: mirrorProject.Name, Ref: "gh/acme", Mirror: true}, r)
	assert.Equal(t, int64(1), calls.Load())
	// Output names it by its reference alone, never its ID.
	assert.Equal(t, "gh/acme", resolvedRefLabel("gh/acme", r))
}

func TestResolveProjectRef_MirrorErrors(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		status  int
		wantErr string
	}{
		{"not found", http.StatusNotFound, "project gh/acme does not exist or is not visible to your login; check that the GitHub owner is connected to Entire"},
		{"forbidden", http.StatusForbidden, "your login does not have access to project gh/acme"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, _ := resolveTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				writeCoreProblem(t, w, tt.status, "refused")
			})
			_, err := resolveProjectRef(context.Background(), c, "gh/acme")
			require.EqualError(t, err, tt.wantErr)
		})
	}
	t.Run("a different reference", func(t *testing.T) {
		t.Parallel()
		c, _ := resolveTestClient(t, mirrorResolverHandler(t, coreapi.ProjectReference{ForgePrefix: "gh", Project: "other"}))
		_, err := resolveProjectRef(context.Background(), c, "gh/acme")
		require.EqualError(t, err, "core resolved gh/acme to a project that is not that GitHub owner's")
	})
}

// repo commands' --project takes et/<name>: a bare repo name resolves at
// <name>/<repo>, a path must agree with it (quoting what was typed), and a
// repo ULID still ignores --project, even an unusable one.
func TestResolveRepoRef_ProjectEtReference(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"widgets", ulidShapedName} {
		t.Run("bare repo name in et/"+name, func(t *testing.T) {
			t.Parallel()
			var full string
			c, _ := resolveTestClient(t, nativePathHandler(t, &full))
			id, err := resolveRepoRef(context.Background(), c, "web", "et/"+name)
			require.NoError(t, err)
			assert.Equal(t, ulidRepoWeb, id)
			assert.Equal(t, name+"/web", full)
		})
	}
	// A ULID-shaped et/ name compares as a name: no GetRepo agreement check.
	t.Run("path with a ULID-shaped et/ name", func(t *testing.T) {
		t.Parallel()
		var full string
		c, calls := resolveTestClient(t, nativePathHandler(t, &full))
		_, err := resolveRepoRef(context.Background(), c, "/et/"+ulidShapedName+"/web", "et/"+ulidShapedName)
		require.NoError(t, err)
		assert.Equal(t, int64(1), calls.Load())
		assert.Equal(t, ulidShapedName+"/web", full, "resolved by its path, as a name")
	})
	t.Run("path agrees", func(t *testing.T) {
		t.Parallel()
		var full string
		c, _ := resolveTestClient(t, nativePathHandler(t, &full))
		_, err := resolveRepoRef(context.Background(), c, "/et/widgets/web", "et/widgets")
		require.NoError(t, err)
	})
	t.Run("path disagrees", func(t *testing.T) {
		t.Parallel()
		var full string
		c, calls := resolveTestClient(t, nativePathHandler(t, &full))
		_, err := resolveRepoRef(context.Background(), c, "/et/widgets/web", "et/gadgets")
		require.EqualError(t, err, `supplied --project "et/gadgets" does not match the project "et/widgets" named in "/et/widgets/web"`)
		assert.Zero(t, calls.Load())
	})
	// gh/<owner> is never read as the Entire project <owner>: a bare name
	// with it is looked up as the GitHub repo, and an /et/ path disagrees
	// with it before any request.
	t.Run("a name with --project gh/ is the GitHub repo", func(t *testing.T) {
		t.Parallel()
		var provider, full string
		c, _ := resolveTestClient(t, forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusReady))
		r, err := resolveRepoRefResolved(context.Background(), c, "web", "gh/acme")
		require.NoError(t, err)
		assert.Equal(t, repoProviderGitHub, provider, "never the entire provider")
		assert.Equal(t, "acme/web", full)
		assert.Equal(t, "gh/acme/web", r.Name)
	})
	t.Run("an /et/ path disagrees with --project gh/", func(t *testing.T) {
		t.Parallel()
		var provider, full string
		c, calls := resolveTestClient(t, forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusReady))
		_, err := resolveRepoRef(context.Background(), c, "/et/acme/web", "gh/acme")
		require.EqualError(t, err, `supplied --project "gh/acme" does not match the project "et/acme" named in "/et/acme/web"`)
		assert.Zero(t, calls.Load())
	})
	t.Run("repo ULID ignores --project", func(t *testing.T) {
		t.Parallel()
		var full string
		c, calls := resolveTestClient(t, nativePathHandler(t, &full))
		id, err := resolveRepoRef(context.Background(), c, ulidRepoWeb, "gh/acme")
		require.NoError(t, err)
		assert.Equal(t, ulidRepoWeb, id)
		assert.Zero(t, calls.Load())
	})
}

func TestParseSAPath_ProjectReference(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ ref, project, name string }{
		{"widgets/ci", "widgets", "ci"},
		{"et/widgets/ci", "et/widgets", "ci"},
		{"gh/acme/ci", "gh/acme", "ci"},
		{"/et/widgets/ci", "et/widgets", "ci"},
		{"/gh/acme/ci", "gh/acme", "ci"},
	} {
		project, name, err := parseSAPath(tt.ref)
		require.NoError(t, err, tt.ref)
		assert.Equal(t, tt.project, project, tt.ref)
		assert.Equal(t, tt.name, name, tt.ref)
	}
	_, _, err := parseSAPath("et/widgets")
	require.Error(t, err)
}

// mirrorProjectServer answers the mirror project's resolver and detail
// routes, plus one page of its repositories.
func mirrorProjectServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			// Only lookups: a refusal must stop before any write.
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var body any
		switch {
		case strings.HasSuffix(r.URL.Path, "/projects") && r.URL.Query().Get("name") == mirrorProject.Name:
			body = &coreapi.ListProjectsOutputBody{Project: coreapi.NewOptProject(mirrorProject)}
		case strings.HasSuffix(r.URL.Path, "/project-resolver/gh/acme"):
			body = &coreapi.ResolveProjectOutputBody{Project: mirrorProject, Reference: coreapi.ProjectReference{ForgePrefix: "gh", Project: "acme"}}
		case strings.HasSuffix(r.URL.Path, "/projects/"+ulidProjectWidgets):
			body = &mirrorProject
		case strings.HasSuffix(r.URL.Path, "/projects/"+ulidProjectWidgets+"/repos"):
			body = &coreapi.ListProjectReposOutputBody{Repos: []coreapi.Repo{{
				ID: ulidRepoWeb, Name: "web", FullName: coreapi.NewOptString("acme/web"),
				OwningProjectId: ulidProjectWidgets, Visibility: coreapi.NewOptString("private"),
			}}}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJSONResponse(t, w, http.StatusOK, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Not parallel: runCoreCmd swaps the package-level core client.
// `entire project get gh/<owner>` resolves the mirror project, then shows it
// by its reference, with no project ID or internal name anywhere.
func TestProjectGet_MirrorReference(t *testing.T) {
	srv := mirrorProjectServer(t)
	out, _, err := runCoreCmd(t, newProjectCmd, srv.URL, "get", "gh/acme")
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^REF +gh/acme$`, out)
	assert.Regexp(t, `(?m)^NAME +-$`, out)
	assert.Regexp(t, `(?m)^OWNER +acme$`, out)
	assertNoInternalIDs(t, out)

	out, _, err = runCoreCmd(t, newProjectCmd, srv.URL, "get", "gh/acme", "--json")
	require.NoError(t, err)
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &obj))
	assert.Equal(t, "gh/acme", obj["ref"])
	// --json keeps the server's record whole, as everywhere.
	assert.Equal(t, ulidProjectWidgets, obj["id"])
}

// Not parallel: runCoreCmd swaps the package-level core client.
// A GitHub owner's mirror project is Entire's to manage; delete refuses it
// before asking or sending anything.
// It is refused however it is typed: by reference, by its project ID, or by
// its internal name.
func TestProjectDelete_MirrorRefused(t *testing.T) {
	srv := mirrorProjectServer(t)
	for _, ref := range []string{"gh/acme", ulidProjectWidgets, mirrorProject.Name} {
		_, _, err := runCoreCmd(t, newProjectCmd, srv.URL, "delete", ref, "--force")
		require.EqualError(t, err, "gh/acme is a GitHub owner's project, which Entire manages; it cannot be deleted", ref)
	}
}

// Not parallel: runCoreCmd swaps the package-level core client.
// project list --name takes the reference REF prints, and a reference that
// matches nothing is an empty list, as a name that matches nothing is.
func TestProjectList_NameTakesReference(t *testing.T) {
	srv := mirrorProjectServer(t)
	out, _, err := runCoreCmd(t, newProjectCmd, srv.URL, "list", "--name", "gh/acme")
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^gh/acme +- +org +acme +us$`, out)

	// With --org, the project is kept only when that org owns it.
	for _, org := range []string{ulidOrgAcme, strings.ToLower(ulidOrgAcme)} {
		out, _, err = runCoreCmd(t, newProjectCmd, srv.URL, "list", "--name", "gh/acme", "--org", org)
		require.NoError(t, err)
		assert.Regexp(t, `(?m)^gh/acme +- +org +acme +us$`, out, org)
	}
	out, _, err = runCoreCmd(t, newProjectCmd, srv.URL, "list", "--name", "gh/acme", "--org", ulidOrgGlobex)
	require.NoError(t, err)
	assert.Contains(t, out, "No projects found")

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeNotFoundProblem(t, w)
	}))
	t.Cleanup(srv.Close)
	out, _, err = runCoreCmd(t, newProjectCmd, srv.URL, "list", "--name", "et/nope")
	require.NoError(t, err)
	assert.Contains(t, out, "No projects found")
}

// Not parallel: runCoreCmd swaps the package-level core client.
// project list shows each project by its reference: lowercased et/<name> for
// an Entire project, gh/<owner> for a GitHub owner's, and "-" where Core named
// no owner, never the internal name or an ID. --json keeps the record whole
// and adds ref when there is one.
func TestProjectList_References(t *testing.T) {
	ownerless := mirrorProject
	ownerless.ID, ownerless.Name, ownerless.OwnerName = ulidResolvedAcct, mirrorProjectNamePrefix+"999", coreapi.OptString{}
	projects := []coreapi.Project{
		{ID: ulidResolvedAcct, Name: "Widgets", Provider: coreapi.ProjectProviderEntire, OwnerType: coreapi.ProjectOwnerTypeOrg, OwnerName: coreapi.NewOptString("acme"), Region: "us"},
		mirrorProject,
		ownerless,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(t, w, http.StatusOK, &coreapi.ListProjectsOutputBody{Projects: projects})
	}))
	t.Cleanup(srv.Close)

	out, _, err := runCoreCmd(t, newProjectCmd, srv.URL, "list")
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^REF +NAME +OWNER-TYPE +OWNER +REGION$`, out)
	assert.Regexp(t, `(?m)^et/widgets +Widgets +org +acme +us$`, out)
	assert.Regexp(t, `(?m)^gh/acme +- +org +acme +us$`, out)
	assert.Regexp(t, `(?m)^- +- +org +- +us$`, out)
	assert.NotContains(t, out, mirrorProjectNamePrefix)
	assertNoInternalIDs(t, out)
	assert.NotContains(t, out, ulidResolvedAcct)

	out, _, err = runCoreCmd(t, newProjectCmd, srv.URL, "list", "--json")
	require.NoError(t, err)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rows))
	require.Len(t, rows, 3)
	assert.Equal(t, "et/widgets", rows[0]["ref"])
	assert.Equal(t, "gh/acme", rows[1]["ref"])
	assert.NotContains(t, rows[2], "ref")
	for _, row := range rows {
		assert.NotEmpty(t, row["id"], "--json keeps the server's record whole")
	}
}

// Not parallel: runCoreCmd swaps the package-level core client.
// `repo list --project gh/<owner>` lists the mirror project's repositories by
// their /gh/ paths, and its --json names the project by reference.
func TestRepoList_MirrorProject(t *testing.T) {
	srv := mirrorProjectServer(t)
	out, _, err := runCoreCmd(t, newRepoCmd, srv.URL, "list", "--project", "gh/acme")
	require.NoError(t, err)
	assert.Contains(t, out, "gh/acme/web")
	assertNoInternalIDs(t, out)

	for _, args := range [][]string{
		{"list", "--project", "gh/acme", "--json"},
		{"list", "--project", "gh/acme", "--json", "--page-size", "1"},
	} {
		out, _, err = runCoreCmd(t, newRepoCmd, srv.URL, args...)
		require.NoError(t, err, args)
		var page struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal([]byte(out), &page.Items); err != nil {
			require.NoError(t, json.Unmarshal([]byte(out), &page), args)
		}
		require.Len(t, page.Items, 1, args)
		assert.Equal(t, "gh/acme", page.Items[0]["projectRef"], args)
		assert.Equal(t, ulidProjectWidgets, page.Items[0]["owningProjectId"], "--json keeps the server's record whole")
	}
}

// assertNoInternalIDs fails when output carries the fixtures' project or
// owner IDs.
func assertNoInternalIDs(t *testing.T, out string) {
	t.Helper()
	assert.NotContains(t, out, ulidProjectWidgets)
	assert.NotContains(t, out, ulidOrgAcme)
}

// Trail and agent --project take et/, gh/ or a project ID (looked up by
// parseTrailProjectFlag before this parser): any other bare value is refused
// with what to type instead.
func TestParseTrailProjectRef_BareValue(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ ref, want string }{
		{"acme", `invalid project "acme": use et/acme for the Entire project named acme, or gh/acme for the GitHub owner acme (the REF column of 'entire project list')`},
		{mirrorProjectNamePrefix + ulidOrgAcme, "a GitHub owner's project's internal name; use gh/<owner>"},
		{"my_proj", `invalid project "my_proj": use et/<name> or gh/<owner>`},
	} {
		_, _, err := parseTrailProjectRef(tt.ref)
		require.ErrorContains(t, err, tt.want, tt.ref)
	}
}

// Not parallel: runCoreCmd swaps the package-level core client.
// A GitHub owner's project holds its mirrors only; repo create refuses it
// before creating anything.
// By reference or by its internal name; nothing is created (the server
// fails any write).
func TestRepoCreate_MirrorProjectRefused(t *testing.T) {
	srv := mirrorProjectServer(t)
	for _, ref := range []string{"gh/acme", mirrorProject.Name} {
		_, _, err := runCoreCmd(t, newRepoCmd, srv.URL, "create", "web", "--project", ref, "--no-wait")
		require.EqualError(t, err, "gh/acme is a GitHub owner's project; create the repository in an Entire project (--project et/<name>)", ref)
	}
}

// repo create --json adds the project's et/ reference from the repo's path,
// lowercased, and nothing when there is no path to read it from.
func TestRepoCreateOutput_ProjectRef(t *testing.T) {
	t.Parallel()
	repo := &coreapi.Repo{ID: ulidRepoWeb, Name: "web", OwningProjectId: ulidProjectWidgets}
	obj, err := repoCreateOutput(repo, "/et/Widgets/web")
	require.NoError(t, err)
	b, err := json.Marshal(obj)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(b, &got))
	assert.Equal(t, "et/widgets", got["projectRef"])
	assert.Equal(t, ulidProjectWidgets, got["owningProjectId"])

	obj, err = repoCreateOutput(repo, "")
	require.NoError(t, err)
	b, err = json.Marshal(obj)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "projectRef")
}

// A bare name that names no Entire project may be a GitHub owner: the miss
// offers gh/<name>. An et/<name> miss does not.
func TestResolveProjectRef_BareMissSuggestsGitHubOwner(t *testing.T) {
	t.Parallel()
	notFound := func(w http.ResponseWriter, _ *http.Request) { writeNotFoundProblem(t, w) }
	c, _ := resolveTestClient(t, notFound)
	_, err := resolveProjectRef(context.Background(), c, "entireio")
	require.EqualError(t, err, `no Entire project named "entireio"; for the GitHub owner entireio use gh/entireio (the REF column of 'entire project list' shows every reference)`)
	require.ErrorIs(t, err, errNamedRefNotFound)

	_, err = resolveProjectRef(context.Background(), c, "et/entireio")
	require.EqualError(t, err, `no project named "entireio" (run `+"`entire project list`"+` to see references)`)
}

// A project with no reference gets no ref key, rather than an empty one.
func TestProjectWireJSON_NoRef(t *testing.T) {
	t.Parallel()
	p := mirrorProject
	p.OwnerName = coreapi.OptString{}
	obj, err := projectWireJSON(&p, p)
	require.NoError(t, err)
	assert.Contains(t, obj, "id")
	assert.NotContains(t, obj, "ref")
}

// Not parallel: runCoreCmd swaps the package-level core client.
// A positional project and --project both take the leading-/ form repo
// references print, and resolve it like the bare form.
func TestProjectReference_LeadingSlash(t *testing.T) {
	srv := mirrorProjectServer(t)
	out, _, err := runCoreCmd(t, newProjectCmd, srv.URL, "get", "/gh/acme")
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^REF +gh/acme$`, out)

	out, _, err = runCoreCmd(t, newRepoCmd, srv.URL, "list", "--project", "/gh/acme")
	require.NoError(t, err)
	assert.Contains(t, out, "gh/acme/web")

	host, project, err := parseTrailProjectRef("/gh/acme")
	require.NoError(t, err)
	assert.Equal(t, []string{"gh", "acme"}, []string{host, project})
}

// forgePathHandler answers POST /repos/resolve for either provider, echoing
// the request with the given status, and records what was asked.
func forgePathHandler(t *testing.T, gotProvider, gotFullName *string, status coreapi.RepoResolutionStatus) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/repos/"+ulidRepoWeb) {
			// The --project ULID agreement check: the repo's owning project.
			writeJSONResponse(t, w, http.StatusOK, &coreapi.Repo{ID: ulidRepoWeb, Name: "web", OwningProjectId: ulidProjectWidgets})
			return
		}
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/repos/resolve") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var in coreapi.ResolveReposInputBody
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Repositories) != 1 {
			t.Errorf("resolve body = %+v (%v), want one reference", in.Repositories, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ref := in.Repositories[0]
		*gotProvider, *gotFullName = ref.Provider, ref.FullName
		res := coreapi.RepoResolution{Provider: ref.Provider, RequestedFullName: ref.FullName, Status: status}
		if status == coreapi.RepoResolutionStatusReady {
			res.FullName, res.RepoId = coreapi.NewOptString(ref.FullName), coreapi.NewOptString(ulidRepoWeb)
		}
		if status == coreapi.RepoResolutionStatusMoved {
			res.MovedTo = coreapi.NewOptRepoReference(coreapi.RepoReference{Provider: repoProviderEntire, FullName: "widgets/web"})
		}
		writeJSONResponse(t, w, http.StatusOK, &coreapi.ResolveReposResponse{Resolutions: []coreapi.RepoResolution{res}})
	}
}

// /gh/<owner>/<repo> resolves as the GitHub repo, in every spelling repo
// refs take; --project must be that owner's gh/ project; a detached address
// names its new path, and a miss is the plain not-found.
func TestResolveRepoRef_GitHubPath(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"/gh/acme/web", "gh/acme/web", "/gh/Acme/web.git"} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			var provider, full string
			c, calls := resolveTestClient(t, forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusReady))
			r, err := resolveRepoRefResolved(context.Background(), c, ref, "")
			require.NoError(t, err)
			assert.Equal(t, ulidRepoWeb, r.ID)
			assert.Equal(t, "gh/acme/web", r.Name)
			assert.Equal(t, repoProviderGitHub, provider)
			assert.Equal(t, "acme/web", full)
			assert.Equal(t, int64(1), calls.Load())
		})
	}
	t.Run("--project gh/<same owner> agrees", func(t *testing.T) {
		t.Parallel()
		var provider, full string
		c, _ := resolveTestClient(t, forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusReady))
		_, err := resolveRepoRef(context.Background(), c, "/gh/acme/web", "gh/ACME")
		require.NoError(t, err)
	})
	t.Run("--project as its owner project's ULID agrees", func(t *testing.T) {
		t.Parallel()
		var provider, full string
		c, _ := resolveTestClient(t, forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusReady))
		_, err := resolveRepoRef(context.Background(), c, "/gh/acme/web", ulidProjectWidgets)
		require.NoError(t, err)
		_, err = resolveRepoRef(context.Background(), c, "/gh/acme/web", ulidOrgGlobex)
		require.EqualError(t, err, `supplied --project "`+ulidOrgGlobex+`" does not match the project "gh/acme" named in "/gh/acme/web"`)
	})
	for _, project := range []string{"gh/other", "et/acme", "acme"} {
		t.Run("--project "+project+" disagrees", func(t *testing.T) {
			t.Parallel()
			var provider, full string
			c, calls := resolveTestClient(t, forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusReady))
			_, err := resolveRepoRef(context.Background(), c, "/gh/acme/web", project)
			require.EqualError(t, err, `supplied --project "`+project+`" does not match the project "gh/acme" named in "/gh/acme/web"`)
			assert.Zero(t, calls.Load())
		})
	}
	t.Run("a detached address names its new path", func(t *testing.T) {
		t.Parallel()
		var provider, full string
		c, _ := resolveTestClient(t, forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusMoved))
		_, err := resolveRepoRef(context.Background(), c, "/gh/acme/web", "")
		require.EqualError(t, err, "repo gh/acme/web was detached and moved to et/widgets/web; use that path")
	})
	for _, status := range []coreapi.RepoResolutionStatus{coreapi.RepoResolutionStatusUnavailable, coreapi.RepoResolutionStatusNoMirror} {
		t.Run(string(status)+" is not found", func(t *testing.T) {
			t.Parallel()
			var provider, full string
			c, _ := resolveTestClient(t, forgePathHandler(t, &provider, &full, status))
			_, err := resolveRepoRef(context.Background(), c, "/gh/acme/web", "")
			require.EqualError(t, err, "repo gh/acme/web not found or not shared with you")
			require.ErrorIs(t, err, errNamedRefNotFound)
		})
	}
}

// Not parallel: runCoreCmd swaps the package-level core client.
// A write Core refuses on a mirror reaches the user as Core's own reason.
func TestRepoVisibilityEdit_MirrorShowsCoresRefusal(t *testing.T) {
	var provider, full string
	resolve := forgePathHandler(t, &provider, &full, coreapi.RepoResolutionStatusReady)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/repos/"+ulidRepoWeb+"/visibility") {
			writeCoreProblem(t, w, http.StatusConflict, "visibility is governed by the GitHub upstream")
			return
		}
		resolve(w, r)
	}))
	t.Cleanup(srv.Close)
	_, _, err := runCoreCmd(t, newRepoCmd, srv.URL, "edit", "/gh/acme/web", "--visibility", "public")
	require.ErrorContains(t, err, "visibility is governed by the GitHub upstream")
	assert.Equal(t, repoProviderGitHub, provider)
}
