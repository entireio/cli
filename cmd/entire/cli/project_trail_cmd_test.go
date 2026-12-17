package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/internal/coreapi"
)

const (
	projectTrailTestID      = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	projectTrailTestProject = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	projectTrailTestChange  = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	projectTrailTestPath    = "/api/v1/gh/acme/trails/" + projectTrailTestID
)

type fakeProjectTrailCore struct {
	resolveCalls   int
	catalogCalls   int
	apiURL         string
	resolutionJSON string
	clusters       []coreapi.Cluster
	resolveErr     error
	// project answers GetProject (a --project ID); getCalls counts them.
	project  *coreapi.Project
	getCalls int
}

func (f *fakeProjectTrailCore) ResolveProject(_ context.Context, params coreapi.ResolveProjectParams) (*coreapi.ResolveProjectOutputBody, error) {
	f.resolveCalls++
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	resolved := struct {
		Project *struct {
			ID                    string `json:"id"`
			Region                string `json:"region"`
			PrimaryProcessingCell string `json:"primaryProcessingCell"`
			APIURL                string `json:"apiUrl"`
		} `json:"project"`
		Reference struct {
			Host    string `json:"host"`
			Project string `json:"project"`
		} `json:"reference"`
	}{}
	body := f.resolutionJSON
	if body == "" {
		body = fmt.Sprintf(`{"project":{"id":%q,"region":"eu","primaryProcessingCell":"project-cell","apiUrl":%q},"reference":{"host":%q,"project":%q}}`, projectTrailTestProject, f.apiURL, params.ForgePrefix, params.Project)
	}
	if err := json.Unmarshal([]byte(body), &resolved); err != nil {
		return nil, err
	}
	out := &coreapi.ResolveProjectOutputBody{
		Reference: coreapi.ProjectReference{ForgePrefix: coreapi.ProjectReferenceForgePrefix(resolved.Reference.Host), Project: resolved.Reference.Project},
	}
	if resolved.Project != nil {
		out.Project = coreapi.Project{
			Provider: coreapi.ProjectProviderGithub,
			ID:       resolved.Project.ID, Region: resolved.Project.Region,
			PrimaryProcessingCell: coreapi.NewOptString(resolved.Project.PrimaryProcessingCell),
			ApiUrl:                coreapi.NewOptString(resolved.Project.APIURL),
		}
	}
	return out, nil
}

func (f *fakeProjectTrailCore) GetProject(_ context.Context, params coreapi.GetProjectParams) (*coreapi.Project, error) {
	f.getCalls++
	if f.project == nil || !strings.EqualFold(params.ProjectId, f.project.ID) {
		return nil, &coreapi.ErrorModelStatusCode{StatusCode: http.StatusNotFound}
	}
	return f.project, nil
}

func (f *fakeProjectTrailCore) ListClusters(context.Context) (*coreapi.ListClustersOutputBody, error) {
	f.catalogCalls++
	return &coreapi.ListClustersOutputBody{Clusters: f.clusters}, nil
}

// Tests using this fixture are not parallel: they replace client constructors.
// HTTP is confined to test servers, with no auth store or real API access.
func setupProjectTrailTest(t *testing.T, handler http.HandlerFunc) (*fakeProjectTrailCore, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	core := &fakeProjectTrailCore{apiURL: server.URL, clusters: []coreapi.Cluster{{Slug: "project-cell", Jurisdiction: "eu", ApiUrl: coreapi.NewOptString(server.URL)}}}
	oldCore, oldCell := newProjectTrailCoreClient, newProjectTrailCellClient
	newProjectTrailCoreClient = func() (projectTrailCoreClient, error) { return core, nil }
	newProjectTrailCellClient = func(_ context.Context, _ bool, target *auth.CellTarget) (*api.Client, error) {
		require.Equal(t, "eu", target.Jurisdiction)
		require.Equal(t, server.URL, target.BaseURL)
		return api.NewClientWithBaseURL("project-token", target.BaseURL), nil
	}
	// Repository reads (show's merge gates) fail unless a test stubs them, so
	// no test reaches the real control plane.
	oldTrail := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return nil, "", errors.New("repository client not stubbed")
	}
	// The shared-login opener routes through newTrailAPIClient, so a test
	// stubs one seam for both.
	oldOpener := newTrailRepoClientOpener
	newTrailRepoClientOpener = func(insecure bool) trailRepoClientOpener {
		return func(ctx context.Context, forge, owner, repo string) (*api.Client, string, error) {
			return newTrailAPIClient(ctx, insecure, forge, owner, repo)
		}
	}
	t.Cleanup(func() {
		newProjectTrailCoreClient, newProjectTrailCellClient, newTrailAPIClient = oldCore, oldCell, oldTrail
		newTrailRepoClientOpener = oldOpener
	})
	return core, server
}

func executeProjectTrailTest(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newTrailCmdForMode(true)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true // Match root.go: main prints only errors not already rendered.
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func projectTrailTestResource() api.ProjectTrail {
	return api.ProjectTrail{ID: projectTrailTestID, ProjectID: projectTrailTestProject, Number: 42,
		Title: "Project intent", Body: "Description", Status: "open", Assignees: []string{"alice"}, IsPossiblyPartial: true,
		Changes: []api.ChangeSummary{{ID: projectTrailTestChange, Number: 7, Branch: "feature/a", RepositoryID: "repo-a"}}}
}

func TestProjectTrailShowFollowsParentAcrossCells(t *testing.T) {
	core, _ := setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, projectTrailTestPath, r.URL.Path)
		assert.Equal(t, "Bearer project-token", r.Header.Get("Authorization"))
		item := projectTrailTestResource()
		item.URL = "https://entire.io/gh/acme/-/trails/42/"
		item.Changes[0].Repository = "widget"
		item.Changes[0].Base = "release/1.2"
		item.Changes = append(item.Changes,
			api.ChangeSummary{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAY", Repository: "api", Number: 3, Branch: "feature/a"},
			api.ChangeSummary{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAZ", RepositoryID: "repo-hidden", Number: 9},
			api.ChangeSummary{ID: "01ARZ3NDEKTSV4RRFFQ69G5FB0", Repository: "..", Number: 5, Branch: "feature/dots"})
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/repos/repo-id/changes", r.URL.Path)
		assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{{
			ID: projectTrailTestChange, Number: 7, Branch: "feature/a", Title: "Code work",
			Parent: &api.TrailParentReference{ID: projectTrailTestID, Number: 42, ProjectID: projectTrailTestProject,
				Host: "gh", Project: "acme", Path: projectTrailTestPath, Jurisdiction: "eu", PrimaryProcessingCell: "project-cell"},
		}}}))
	}))
	t.Cleanup(repoServer.Close)
	old := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-id", nil
	}
	t.Cleanup(func() { newTrailAPIClient = old })
	out, _, err := executeProjectTrailTest(t, "show", "--repo", "gh/acme/widget", "--branch", "feature/a", "--json")
	require.NoError(t, err)
	var item projectTrailJSON
	require.NoError(t, json.Unmarshal([]byte(out), &item))
	require.Equal(t, 42, item.Number)
	require.Equal(t, projectTrailTestID, item.ID)
	require.True(t, item.IsPossiblyPartial)
	require.Equal(t, "https://entire.io/gh/acme/-/trails/42/", item.URL, "the trail's own URL stays the server's")
	require.Len(t, item.Changes, 4)
	require.Equal(t, "https://entire.io/gh/acme/-/trails/42/changes/widget/7", item.Changes[0].URL)
	require.True(t, item.Changes[0].Current, "the branch's own change is current")
	require.Equal(t, "release/1.2", item.Changes[0].Base, "a change's base is the branch it merges into")
	require.Empty(t, item.Changes[1].Base)
	require.Equal(t, "https://entire.io/gh/acme/-/trails/42/changes/api/3", item.Changes[1].URL)
	require.False(t, item.Changes[1].Current, "a same-named branch in another repository is not current")
	require.Empty(t, item.Changes[2].URL, "a change without a repository name has no URL")
	require.False(t, item.Changes[2].Current)
	require.Empty(t, item.Changes[3].URL, "a repository name that is not a valid selector, like .., has no URL")
	require.Zero(t, core.resolveCalls, "repo-only parent reads must not resolve the project via project-view access")

	text, _, err := executeProjectTrailTest(t, "show", "--repo", "gh/acme/widget", "--branch", "feature/a")
	require.NoError(t, err)
	require.Regexp(t, `(?s)^Trail #42: Project intent\n  ID:        `+projectTrailTestID+`\n.*`+
		`  URL:       https://entire\.io/gh/acme/-/trails/42/\n  Assignees: alice\n  Changes:\n`+
		`    CHANGE +BRANCH +BASE +STATUS +URL\n`+
		`    widget/7 \(current\) +feature/a +release/1\.2 +https://entire\.io/gh/acme/-/trails/42/changes/widget/7\n`+
		`    api/3 +feature/a +https://entire\.io/gh/acme/-/trails/42/changes/api/3\n`+
		`    -\n`+
		`    - +feature/dots\n`+
		`\nIntent:\nDescription\n$`, text, "changes sit in the indented metadata block, before the intent")
	require.NotContains(t, text, "access filtering", "a possibly partial trail prints no access note")
}

// The trail's change summary leaves repository empty until the server has
// synced the repository's display name; the current change still links by the
// name the CLI resolved it in.
func TestProjectTrailShowCurrentChangeWithoutRepositoryName(t *testing.T) {
	setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		item := projectTrailTestResource()
		item.URL = "https://entire.io/gh/acme/-/trails/42"
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{{
			ID: projectTrailTestChange, Number: 7, Branch: "feature/a",
			Parent: &api.TrailParentReference{ID: projectTrailTestID, Number: 42, ProjectID: projectTrailTestProject,
				Host: "gh", Project: "acme", Path: projectTrailTestPath, Jurisdiction: "eu", PrimaryProcessingCell: "project-cell"},
		}}}))
	}))
	t.Cleanup(repoServer.Close)
	old := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-id", nil
	}
	t.Cleanup(func() { newTrailAPIClient = old })

	out, _, err := executeProjectTrailTest(t, "show", "--repo", "gh/acme/widget", "--branch", "feature/a", "--json")
	require.NoError(t, err)
	var item projectTrailJSON
	require.NoError(t, json.Unmarshal([]byte(out), &item))
	require.Len(t, item.Changes, 1)
	require.Empty(t, item.Changes[0].Repository, "the server's summary is passed through unchanged")
	require.True(t, item.Changes[0].Current)
	require.Equal(t, "https://entire.io/gh/acme/-/trails/42/changes/widget/7", item.Changes[0].URL)

	text, _, err := executeProjectTrailTest(t, "show", "--repo", "gh/acme/widget", "--branch", "feature/a")
	require.NoError(t, err)
	require.Contains(t, text, "widget/7 (current)")
	require.NotContains(t, text, "repo-a/7")
}

// A trail selector with --branch resolves the trail directly and finds the
// branch's change through the working context; that change is still current.
func TestProjectTrailShowSelectorWithBranchMarksCurrent(t *testing.T) {
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		if !serveWorkingProjectRead(t, w, r) {
			t.Errorf("unexpected project request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	setupWorkingRepoClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/repos/repo-id/changes", r.URL.Path)
		assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{{
			ID: projectTrailTestChange, Number: 7, Branch: "feature/work",
			Parent: &api.TrailParentReference{ID: projectTrailTestID, Number: 42, ProjectID: projectTrailTestProject,
				Host: "gh", Project: "acme", Path: projectTrailTestPath, Jurisdiction: "eu", PrimaryProcessingCell: "project-cell"},
		}}}))
	})
	out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--repo", "gh/acme/widget", "--branch", "feature/work", "--json")
	require.NoError(t, err)
	var item projectTrailJSON
	require.NoError(t, json.Unmarshal([]byte(out), &item))
	require.Len(t, item.Changes, 1)
	require.True(t, item.Changes[0].Current)
}

func TestProjectTrailMissingParentDoesNotFallBack(t *testing.T) {
	_, server := setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{{ID: projectTrailTestChange, Number: 7, Branch: "feature/a"}}}))
	})
	old := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return api.NewClientWithBaseURL("repo-token", server.URL), "repo-id", nil
	}
	t.Cleanup(func() { newTrailAPIClient = old })
	out, _, err := executeProjectTrailTest(t, "show", "--repo", "gh/acme/widget", "--branch", "feature/a")
	require.ErrorContains(t, err, "no discoverable project trail")
	require.Empty(t, out)
}

func TestProjectTrailShowPrintsServerURL(t *testing.T) {
	setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		item := projectTrailTestResource()
		item.URL = "https://entire.io/gh/acme/-/trails/42"
		item.Project = &api.TrailProject{ID: projectTrailTestProject}
		item.Project.Reference.Forge, item.Project.Reference.Project = "gh", "acme"
		item.Type, item.Priority = "task", "none"
		item.Assignees = nil
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
	require.NoError(t, err)
	require.Contains(t, out, "Trail #42: Project intent\n  ID:      "+projectTrailTestID+"\n  Project: gh/acme\n  Status:  open\n  URL:     https://entire.io/gh/acme/-/trails/42\n  Type:    task\n  Changes:\n")
	require.NotContains(t, out, "Priority:", "priority none is hidden")
	require.NotContains(t, out, "Assignees:", "an empty assignee list is hidden")

	// A trail selected directly was not reached through a change.
	js, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	var item projectTrailJSON
	require.NoError(t, json.Unmarshal([]byte(js), &item))
	require.Len(t, item.Changes, 1)
	require.False(t, item.Changes[0].Current)
	require.NotContains(t, out, "(current)")
}

func TestProjectTrailShowOmitsURLWithoutOne(t *testing.T) {
	for name, url := range map[string]string{"absent": "", "whitespace": "  "} {
		t.Run(name, func(t *testing.T) {
			setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
				item := projectTrailTestResource()
				item.URL = url
				assert.NoError(t, json.NewEncoder(w).Encode(item))
			})
			out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
			require.NoError(t, err)
			require.NotContains(t, out, "URL:")
		})
	}
}

// projectTrailWireJSON is a project trail as the server sends it: a derived
// phase next to the stored status, lastActivityAt, and no updatedAt key.
func projectTrailWireJSON(phase string) string {
	phaseField := ""
	if phase != "" {
		phaseField = fmt.Sprintf(`"phase":%q,`, phase)
	}
	return fmt.Sprintf(`{"id":%q,"projectId":%q,"number":42,"title":"Project intent","body":"","status":"open",%s`+
		`"createdAt":"2026-10-28T09:00:00Z","lastActivityAt":"2026-10-29T17:52:10Z","metadataUpdatedAt":"2026-10-29T15:04:06Z","closedAt":null,`+
		`"changes":[{"id":%q,"number":7,"branch":"feature/a","repositoryId":"repo-a","status":"merged",`+
		`"createdAt":"2026-10-28T09:05:00Z","updatedAt":"2026-10-29T17:53:20Z"}]}`,
		projectTrailTestID, projectTrailTestProject, phaseField, projectTrailTestChange)
}

func TestProjectTrailShowPhaseAndLastActivity(t *testing.T) {
	setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, projectTrailWireJSON("complete"))
	})
	out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
	require.NoError(t, err)
	require.Regexp(t, `(?m)^  Phase:\s+complete$`, out)
	require.NotContains(t, out, "Status:")
	require.Regexp(t, `(?m)^  Last activity:\s+2026-10-29T17:52:10Z$`, out)
	require.NotContains(t, out, "0001-01-01")
	require.NotContains(t, out, "Updated:")

	js, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &raw))
	require.Equal(t, "open", raw["status"])
	require.Equal(t, "complete", raw["phase"])
	require.Equal(t, "2026-10-29T17:52:10Z", raw["lastActivityAt"])
	require.NotContains(t, raw, "updatedAt")
	require.NotContains(t, js, "0001-01-01")
}

func TestProjectTrailShowWithoutPhaseOrActivity(t *testing.T) {
	setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		item := projectTrailTestResource()
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
	require.NoError(t, err)
	require.NotContains(t, out, "Phase:")
	require.NotContains(t, out, "Last activity:")

	js, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &raw))
	require.NotContains(t, raw, "phase")
	require.NotContains(t, raw, "lastActivityAt", "an unknown activity time is omitted, not printed as the zero time")
}

func TestProjectTrailUpdateAtomicConditionalPatch(t *testing.T) {
	setupProjectAssigneeCore(t, map[string]string{"alice": projectAssigneeAliceID, "bob": projectAssigneeBobID})
	var methods []string
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		assert.Equal(t, projectTrailTestPath, r.URL.Path)
		if r.Method == http.MethodPatch {
			assert.Equal(t, `W/"precise-parent-version"`, r.Header.Get("If-Match"))
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{"title": "New intent", "body": "", "assignees": []any{"ulid:" + projectAssigneeBobID}}, body)
		}
		w.Header().Set("ETag", `W/"precise-parent-version"`)
		assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
	})
	_, _, err := executeProjectTrailTest(t, "update", projectTrailTestID, "--project", "gh/acme", "--title", "New intent", "--intent=", "--remove-assignee", "alice", "--add-assignee", "bob")
	require.NoError(t, err)
	require.Equal(t, []string{http.MethodGet, http.MethodPatch}, methods)
}

func TestProjectTrailCloseAndReopen(t *testing.T) {
	item := projectTrailTestResource()
	item.Capabilities = &api.ProjectTrailCapabilities{CanEdit: true, CanChangeStatus: new(true)}
	item.Changes, item.Phase = nil, "planning"
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"plan"`)
		if r.Method == http.MethodPatch {
			var patch api.ProjectTrailUpdateRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&patch))
			if !assert.NotNil(t, patch.Status) {
				return
			}
			item.Status = *patch.Status
			if item.Status == "closed" {
				item.Phase = "closed"
			} else {
				item.Phase = "planning"
			}
		}
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	for _, step := range []struct{ status, phase string }{{"closed", "closed"}, {"open", "planning"}} {
		out, _, err := executeProjectTrailTest(t, "update", projectTrailTestID, "--project", "gh/acme", "--status", step.status)
		require.NoError(t, err)
		require.Regexp(t, `(?m)^  Phase:\s+`+step.phase+`$`, out)
	}
}

func TestProjectTrailUpdateRefusesMissingETagAndConflicts(t *testing.T) {
	for _, etag := range []string{"", `W/"version"`} {
		t.Run(etag, func(t *testing.T) {
			writes := 0
			setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					writes++
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				w.Header().Set("ETag", etag)
				assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
			})
			_, _, err := executeProjectTrailTest(t, "update", projectTrailTestID, "--project", "gh/acme", "--body", "new")
			if etag == "" {
				require.ErrorContains(t, err, "no ETag")
				require.Zero(t, writes)
			} else {
				require.ErrorContains(t, err, "changed since it was read")
				require.Equal(t, 1, writes, "must not retry without precondition")
			}
		})
	}
}

func TestProjectTrailCreateWithoutRepo(t *testing.T) {
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/gh/acme/trails", r.URL.Path)
		assert.Equal(t, "retry-me", r.Header.Get("Idempotency-Key"))
		assert.Empty(t, r.Header.Get("If-Match"))
		var body map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]any{"title": "Intent", "body": "Plan"}, body)
		w.WriteHeader(http.StatusCreated)
		assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
	})
	out, errOut, err := executeProjectTrailTest(t, "create", "--no-branch", "--project", "gh/acme", "--title", "Intent", "--intent", "Plan", "--idempotency-key", "retry-me", "--json")
	require.NoError(t, err)
	require.Contains(t, errOut, "retry-me")
	require.Contains(t, out, projectTrailTestID)
}

// A numeric selector is one GET on the project detail route, which accepts a
// project-local number (projectTrailDetail); later requests use the ULID.
func TestProjectTrailNumberSelector(t *testing.T) {
	for _, tt := range []struct {
		name    string
		number  int
		status  int
		failure string
	}{
		{"found", 42, http.StatusOK, ""},
		{"not found", 42, http.StatusNotFound, "project trail #42 not found"},
		{"different number", 43, http.StatusOK, "identity does not match"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var paths []string
			setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/api/v1/gh/acme/trails/42":
					if tt.status != http.StatusOK {
						http.Error(w, `{"title":"Trail not found"}`, tt.status)
						return
					}
					item := projectTrailTestResource()
					item.Number = tt.number
					assert.NoError(t, json.NewEncoder(w).Encode(item))
				case projectTrailTestPath:
					assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
					http.NotFound(w, r)
				}
			})
			out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
			if tt.failure != "" {
				require.ErrorContains(t, err, tt.failure)
				require.Equal(t, []string{"GET /api/v1/gh/acme/trails/42"}, paths)
				return
			}
			require.NoError(t, err)
			require.Contains(t, out, projectTrailTestID)
			require.Equal(t, []string{"GET /api/v1/gh/acme/trails/42", "GET " + projectTrailTestPath}, paths)
		})
	}
}

func TestProjectTrailCellRoutingFailsClosed(t *testing.T) {
	t.Parallel()
	clusters := []coreapi.Cluster{{Slug: "project-cell", Jurisdiction: "eu", ApiUrl: coreapi.NewOptString("https://project.example/api/v1")}}
	for _, tt := range []struct{ name, cell, jurisdiction string }{
		{"missing cell", "", "eu"}, {"missing jurisdiction", "project-cell", ""},
		{"wrong jurisdiction", "project-cell", "us"}, {"unknown cell", "other", "eu"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := projectTrailCellTarget(clusters, tt.cell, tt.jurisdiction)
			require.Error(t, err)
		})
	}
}

func TestProjectTrailValidationBeforeIO(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"create", "--title", ""}, {"create", "--title", "Intent", "--status", "merged"},
		{"create", "--title", "Intent", "--status", "closed"},
		{"update", "--status", "merged"}, {"update"}, {"show", "feature/a"},
		{"show", projectTrailTestID, "extra"},
		{"create", "--title", "Intent", "--no-branch", "--base", "main"},
		{"create", "--title", "Intent", "--no-branch", "--branch", "work"},
		{"create", "--title", "Intent", "--no-branch", "--branch-action", "create"},
		{"link"},
		{"unlink", projectTrailTestID, "7"},
	} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			t.Parallel()
			_, _, err := executeProjectTrailTest(t, args...)
			require.Error(t, err)
		})
	}
}

// Core answers 404 for a missing project and for a GitHub namespace the login
// cannot see, and 403 for a native project it may not inspect. Both must read
// as one line naming the project, never the generated client's error dump.
func TestProjectTrailProjectResolveErrorsAreReadable(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		args         []string
		sentinel     error
		want         []string
		noGitHubHint bool
	}{
		{
			name: "missing GitHub namespace on list", status: http.StatusNotFound,
			args: []string{"list", "--project", "gh/acme"}, sentinel: errProjectTrailProjectNotFound,
			want: []string{"project gh/acme does not exist or is not visible to your login", "entire auth status", "GitHub owner is connected to Entire"},
		},
		{
			name: "missing native project on show", status: http.StatusNotFound,
			args: []string{"show", "42", "--project", "et/widgets"}, sentinel: errProjectTrailProjectNotFound,
			want:         []string{"project et/widgets does not exist or is not visible to your login", "entire auth status"},
			noGitHubHint: true,
		},
		{
			name: "forbidden native project", status: http.StatusForbidden,
			args: []string{"show", "42", "--project", "et/widgets"}, sentinel: errProjectTrailProjectForbidden,
			want:         []string{"your login does not have access to project et/widgets"},
			noGitHubHint: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, _ := setupProjectTrailTest(t, func(http.ResponseWriter, *http.Request) {
				t.Error("no data-plane request expected after a refused project resolution")
			})
			cause := &coreapi.ErrorModelStatusCode{StatusCode: tc.status, Response: coreapi.ErrorModel{
				Detail: coreapi.NewOptString("project not found"),
				Title:  coreapi.NewOptString(http.StatusText(tc.status)),
			}}
			core.resolveErr = cause
			_, _, err := executeProjectTrailTest(t, tc.args...)
			require.ErrorIs(t, err, tc.sentinel)
			require.ErrorIs(t, err, cause, "callers can still inspect the client error")
			for _, want := range tc.want {
				assert.Contains(t, err.Error(), want)
			}
			assert.NotContains(t, err.Error(), "Schema:", "the generated client's error dump must not reach the user")
			assert.NotContains(t, err.Error(), "project not found:", "the sentinel text must not prefix the message")
			if tc.noGitHubHint {
				assert.NotContains(t, err.Error(), "GitHub owner", "native projects get no GitHub hint")
			}
		})
	}
}

// Other Core API errors name the project, the server's detail and the status,
// still without the dump, and keep the underlying error for diagnosis.
func TestProjectTrailProjectResolveOtherErrorsKeepCause(t *testing.T) {
	core, _ := setupProjectTrailTest(t, func(http.ResponseWriter, *http.Request) {})
	cause := &coreapi.ErrorModelStatusCode{StatusCode: http.StatusInternalServerError, Response: coreapi.ErrorModel{
		Detail: coreapi.NewOptString("boom detail"),
	}}
	core.resolveErr = cause
	_, _, err := executeProjectTrailTest(t, "list", "--project", "gh/acme")
	require.ErrorIs(t, err, cause)
	require.NotErrorIs(t, err, errProjectTrailProjectNotFound)
	assert.Equal(t, "resolve project gh/acme: boom detail (HTTP 500)", err.Error())
}

// --project takes a project ID too: it is looked up once for its reference,
// which routes the request, and output names the project by that reference.
func TestProjectTrailProjectFlag_AcceptsID(t *testing.T) {
	core, _ := setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		item := projectTrailTestResource()
		item.Project = &api.TrailProject{ID: projectTrailTestProject}
		item.Project.Reference.Forge, item.Project.Reference.Project = "gh", "acme"
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	core.project = &coreapi.Project{Provider: coreapi.ProjectProviderGithub, ID: projectTrailTestProject, Name: mirrorProjectNamePrefix + "1", OwnerName: coreapi.NewOptString("acme")}
	out, _, err := executeProjectTrailTest(t, "show", "42", "--project", strings.ToLower(projectTrailTestProject))
	require.NoError(t, err)
	require.Regexp(t, `(?m)^  Project: +gh/acme$`, out)
	require.NotContains(t, out, projectTrailTestProject)
	require.Equal(t, 1, core.getCalls)
	require.Equal(t, 1, core.resolveCalls)

	_, _, err = executeProjectTrailTest(t, "show", "42", "--project", "01ARZ3NDEKTSV4RRFFQ69G5FAX")
	require.ErrorContains(t, err, "does not exist or is not visible to your login")
}

// A path that reaches the project through a repository checks the
// repository's owning project against the pin; with no pin it asks nothing.
//
// Not parallel: withFakeCellCore swaps the package-level core client.
func TestCheckTrailProjectPinForRepo(t *testing.T) {
	const pinned = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	withFakeCellCore(t, &fakeCellCore{repoErr: errors.New("no request expected")})
	require.NoError(t, checkTrailProjectPinForRepo(t.Context(), "repo-id"), "no pin, no request")

	pinCtx := context.WithValue(t.Context(), trailProjectPinKey{}, pinned)
	withFakeCellCore(t, &fakeCellCore{repo: &coreapi.Repo{ID: "repo-id", OwningProjectId: strings.ToLower(pinned)}})
	require.NoError(t, checkTrailProjectPinForRepo(pinCtx, "repo-id"))

	withFakeCellCore(t, &fakeCellCore{repo: &coreapi.Repo{ID: "repo-id", OwningProjectId: projectTrailTestProject}})
	require.EqualError(t, checkTrailProjectPinForRepo(pinCtx, "repo-id"), "--project "+pinned+" no longer resolves to that project; nothing was done")

	// The ownership lookup is bounded: the command's context has no
	// deadline, and the coreapi client bounds only connection setup.
	deadlined := &deadlineRecordingCellCore{fakeCellCore: &fakeCellCore{repo: &coreapi.Repo{ID: "repo-id", OwningProjectId: pinned}}}
	prevCore := newCellCoreClient
	newCellCoreClient = func() (cellCoreClient, error) { return deadlined, nil }
	t.Cleanup(func() { newCellCoreClient = prevCore })
	require.NoError(t, checkTrailProjectPinForRepo(pinCtx, "repo-id"))
	require.True(t, deadlined.hadDeadline, "GetRepo must run under a deadline")
	require.LessOrEqual(t, deadlined.remaining, requiredCellResolveTimeout)
}

// deadlineRecordingCellCore records whether GetRepo ran under a deadline.
type deadlineRecordingCellCore struct {
	*fakeCellCore

	hadDeadline bool
	remaining   time.Duration
}

func (c *deadlineRecordingCellCore) GetRepo(ctx context.Context, params coreapi.GetRepoParams) (*coreapi.RepoHeaders, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.hadDeadline, c.remaining = true, time.Until(deadline)
	}
	return c.fakeCellCore.GetRepo(ctx, params)
}

// A project ID pins the project: if its reference resolves to a different
// project by the time the command routes (the reference was reassigned in
// between), the command stops before reading or writing anything.
func TestProjectTrailProjectFlag_IDPinsTheProject(t *testing.T) {
	core, _ := setupProjectTrailTest(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("no request may reach the project cell, got %s %s", r.Method, r.URL.Path)
	})
	const requested = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	core.project = &coreapi.Project{Provider: coreapi.ProjectProviderGithub, ID: requested, Name: mirrorProjectNamePrefix + "1", OwnerName: coreapi.NewOptString("acme")}
	// ResolveProject answers gh/acme with projectTrailTestProject, another project.
	_, _, err := executeProjectTrailTest(t, "show", "42", "--project", requested)
	require.EqualError(t, err, "--project "+requested+" no longer resolves to that project; nothing was done")

	_, _, err = executeProjectTrailTest(t, "list", "--project", requested)
	require.ErrorContains(t, err, "no longer resolves to that project")
}

func TestProjectTrailStatusWithoutVisibleChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		phase, status string
		linked        bool
	}{
		{"planning", "open", false},
		{"building", "open", true},
		{"complete", "open", true},
		{"closed", "open", true},
		{"closed", "closed", false},
		{"", "open", false},
	} {
		item := api.ProjectTrail{Phase: tc.phase, Status: tc.status}
		assert.Equal(t, tc.linked, hasLinkedChanges(item, &projectTrailTarget{}), "phase=%q status=%q", tc.phase, tc.status)
	}
}

func TestProjectTrailStatusCapability(t *testing.T) {
	t.Parallel()
	current := api.ProjectTrail{Status: "open", Phase: "planning", Capabilities: &api.ProjectTrailCapabilities{CanEdit: true, CanChangeStatus: new(false)}}
	target := &projectTrailTarget{}
	require.ErrorIs(t, checkTrailStatusUpdate(current, target, new("closed")), errLinkedTrailStatus)
	require.NoError(t, checkTrailStatusUpdate(current, target, new("open")))
	require.NoError(t, checkTrailStatusUpdate(current, target, nil))
	current.Capabilities.CanEdit = false
	require.ErrorContains(t, checkTrailStatusUpdate(current, target, new("closed")), "permission")
	// A change selector can predate an unlink. Prefer the newer trail read.
	target.Change = &projectTrailCurrentChange{}
	current.Capabilities = &api.ProjectTrailCapabilities{CanEdit: true, CanChangeStatus: new(true)}
	require.NoError(t, checkTrailStatusUpdate(current, target, new("closed")))
	current.Capabilities.CanChangeStatus = nil
	require.ErrorIs(t, checkTrailStatusUpdate(current, target, new("closed")), errLinkedTrailStatus)
}

func TestProjectTrailCloseConflict(t *testing.T) {
	item := projectTrailTestResource()
	item.Changes, item.Phase = nil, "planning"
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":"trail_has_changes","error":"linked"}`)
			return
		}
		w.Header().Set("ETag", `"plan"`)
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	_, _, err := executeProjectTrailTest(t, "update", projectTrailTestID, "--project", "gh/acme", "--status", "closed")
	require.ErrorIs(t, err, errLinkedTrailStatus)
}
