package cli

import (
	"context"
	"encoding/json"
	"fmt"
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
		if err := printJSON(w, &coreapi.ListProjectsOutputBody{Project: coreapi.NewOptProject(coreapi.Project{ID: ulidProjectWidgets, Name: *gotName, OwnerId: ulidOrgAcme, OwnerType: coreapi.ProjectOwnerTypeOrg})}); err != nil {
			t.Errorf("encode: %v", err)
		}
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
	r, err := resolveProjectRefNamed(context.Background(), c, "et/"+ulidShapedName)
	require.NoError(t, err)
	assert.Equal(t, resolvedRef{ID: ulidProjectWidgets, Name: ulidShapedName, Ref: "et/" + strings.ToLower(ulidShapedName)}, r)
	assert.Equal(t, ulidShapedName, got)
}

// mirrorProject is a GitHub owner's mirror project as Core reports it.
var mirrorProject = coreapi.Project{
	ID: ulidProjectWidgets, Name: mirrorProjectNamePrefix + ulidOrgAcme,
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
		if err := printJSON(w, &coreapi.ResolveProjectOutputBody{Project: mirrorProject, Reference: ref}); err != nil {
			t.Errorf("encode: %v", err)
		}
	}
}

// gh/<owner> resolves through Core's project resolver, as trail commands do.
func TestResolveProjectRef_Mirror(t *testing.T) {
	t.Parallel()
	c, calls := resolveTestClient(t, mirrorResolverHandler(t, coreapi.ProjectReference{Host: "gh", Project: "acme"}))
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
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprintf(w, `{"status":%d}`, tt.status)
			})
			_, err := resolveProjectRef(context.Background(), c, "gh/acme")
			require.EqualError(t, err, tt.wantErr)
		})
	}
	t.Run("a different reference", func(t *testing.T) {
		t.Parallel()
		c, _ := resolveTestClient(t, mirrorResolverHandler(t, coreapi.ProjectReference{Host: "gh", Project: "other"}))
		_, err := resolveProjectRef(context.Background(), c, "gh/acme")
		require.EqualError(t, err, "core returned a different project reference")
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
		require.EqualError(t, err, `supplied --project "et/gadgets" does not match the project "widgets" named in "/et/widgets/web"`)
		assert.Zero(t, calls.Load())
	})
	// gh/<owner> must not be read as the Entire project <owner>: a bare
	// name would resolve /et/acme/web, and a path would pass the agreement
	// check against it.
	for _, ref := range []string{"web", "/et/acme/web"} {
		t.Run("mirror project refused for "+ref, func(t *testing.T) {
			t.Parallel()
			var full string
			c, calls := resolveTestClient(t, nativePathHandler(t, &full))
			_, err := resolveRepoRef(context.Background(), c, ref, "gh/acme")
			require.ErrorContains(t, err, "--project gh/acme is a GitHub owner's project")
			assert.Zero(t, calls.Load())
		})
	}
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
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch {
		case strings.HasSuffix(r.URL.Path, "/project-resolver/gh/acme"):
			body = &coreapi.ResolveProjectOutputBody{Project: mirrorProject, Reference: coreapi.ProjectReference{Host: "gh", Project: "acme"}}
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
		if err := printJSON(w, body); err != nil {
			t.Errorf("encode: %v", err)
		}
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
func TestProjectDelete_MirrorRefused(t *testing.T) {
	srv := mirrorProjectServer(t)
	_, _, err := runCoreCmd(t, newProjectCmd, srv.URL, "delete", "gh/acme", "--force")
	require.EqualError(t, err, "gh/acme is a GitHub owner's project, which Entire manages; it cannot be deleted")
}

// Not parallel: runCoreCmd swaps the package-level core client.
// `repo list --project gh/<owner>` lists the mirror project's repositories by
// their /gh/ paths, and its --json names the project by reference.
func TestRepoList_MirrorProject(t *testing.T) {
	srv := mirrorProjectServer(t)
	out, _, err := runCoreCmd(t, newRepoCmd, srv.URL, "list", "--project", "gh/acme")
	require.NoError(t, err)
	assert.Contains(t, out, "/gh/acme/web")
	assertNoInternalIDs(t, out)

	for _, args := range [][]string{
		{"list", "--project", "gh/acme", "--json"},
		{"list", "--project", "gh/acme", "--json", "--page-size", "1"},
	} {
		out, _, err = runCoreCmd(t, newRepoCmd, srv.URL, args...)
		require.NoError(t, err, args)
		assert.Contains(t, out, `"projectRef": "gh/acme"`, args)
		assert.Contains(t, out, `"owningProjectId"`, "--json keeps the server's record whole")
	}
}

// assertNoInternalIDs fails when output carries the fixtures' project or
// owner IDs.
func assertNoInternalIDs(t *testing.T, out string) {
	t.Helper()
	assert.NotContains(t, out, ulidProjectWidgets)
	assert.NotContains(t, out, ulidOrgAcme)
}

// Trail and agent --project take only et/ and gh/: a bare value is refused
// with what to type instead, and a pasted project ID is not echoed as a
// reference to try.
func TestParseTrailProjectRef_BareValue(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ ref, want string }{
		{"acme", `invalid project "acme": use et/acme for the Entire project named acme, or gh/acme for the GitHub owner acme (the REF column of 'entire project list')`},
		{ulidProjectWidgets, "project IDs are not accepted here; use the project's et/<name> or gh/<owner> reference"},
		{mirrorProjectNamePrefix + ulidOrgAcme, "a GitHub owner's project's internal name; use gh/<owner>"},
		{"my_proj", `invalid project "my_proj": use gh/<owner> or et/<project>`},
	} {
		_, _, err := parseTrailProjectRef(tt.ref)
		require.ErrorContains(t, err, tt.want, tt.ref)
		if looksLikeULID(tt.ref) {
			assert.NotContains(t, err.Error(), "et/"+tt.ref)
		}
	}
}

// Not parallel: runCoreCmd swaps the package-level core client.
// A GitHub owner's project holds its mirrors only; repo create refuses it
// before creating anything.
func TestRepoCreate_MirrorProjectRefused(t *testing.T) {
	srv := mirrorProjectServer(t)
	_, _, err := runCoreCmd(t, newRepoCmd, srv.URL, "create", "web", "--project", "gh/acme", "--no-wait")
	require.EqualError(t, err, "gh/acme is a GitHub owner's project; create the repository in an Entire project (--project et/<name>)")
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
