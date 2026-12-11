package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/internal/coreapi"
)

// These fixtures replace routing constructors; their callers cannot run in parallel.
func setupRepositoryTrailCreation(t *testing.T, forge string, handler http.HandlerFunc) (*fakeCellCore, *fakeProjectTrailCore) {
	t.Helper()
	return setupRepositoryTrailCreationWithRepo(t, forge, `{"trails_enabled":true}`, handler)
}

// setupRepositoryTrailCreationWithRepo answers create's repository settings
// read with repoJSON ("" for a 404) and passes every other request to handler.
func setupRepositoryTrailCreationWithRepo(t *testing.T, forge, repoJSON string, handler http.HandlerFunc, baseChanges ...api.TrailResource) (*fakeCellCore, *fakeProjectTrailCore) {
	t.Helper()
	project, server := setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/"+projectTrailTestChange {
			if repoJSON == "" {
				http.NotFound(w, r)
				return
			}
			_, err := w.Write([]byte(repoJSON))
			assert.NoError(t, err)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/"+projectTrailTestChange+"/changes" {
			assert.Equal(t, "open,draft", r.URL.Query().Get("status[eq]"))
			assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: baseChanges}))
			return
		}
		handler(w, r)
	})
	core := &fakeCellCore{repo: &coreapi.Repo{ID: projectTrailTestChange, OwningProjectId: projectTrailTestProject}}
	oldCore, oldTrail := newCellCoreClient, newTrailAPIClient
	newCellCoreClient = func() (cellCoreClient, error) { return core, nil }
	newTrailAPIClient = func(_ context.Context, _ bool, host, owner, repo string) (*api.Client, string, error) {
		assert.Equal(t, forge, host)
		assert.Equal(t, "acme", owner)
		assert.Equal(t, "widget", repo)
		return api.NewClientWithBaseURL("repo-token", server.URL), projectTrailTestChange, nil
	}
	t.Cleanup(func() { newCellCoreClient, newTrailAPIClient = oldCore, oldTrail })
	return core, project
}

func TestProjectTrailCreateRepositoryScope(t *testing.T) {
	for _, tt := range []struct {
		name, forge string
		args        []string
	}{
		{"github", "gh", []string{"--repo", "gh/acme/widget"}},
		{"native", "et", []string{"--repo", "et/acme/widget"}},
		{"explicit project", "gh", []string{"--project", "gh/acme", "--repo", "gh/acme/widget"}},
		{"current repository", "gh", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.args == nil {
				dir, _ := setupProjectTrailPublication(t)
				writeTrailCreatePrePushHook(t, dir, "#!/bin/sh\necho unexpected-push >&2\nexit 1\n")
			}
			calls := 0
			_, project := setupRepositoryTrailCreation(t, tt.forge, func(w http.ResponseWriter, r *http.Request) {
				calls++
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/"+tt.forge+"/acme/trails", r.URL.Path)
				assert.Equal(t, projectTrailTestProject, r.URL.Query().Get("project_id"))
				assert.Equal(t, "Bearer repo-token", r.Header.Get("Authorization"))
				assert.Empty(t, r.Header.Get("Idempotency-Key"))
				var request api.ProjectTrailCreateRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				assert.Equal(t, api.ProjectTrailCreateRequest{
					Title: "Scoped intent", Body: "Plan", Status: "open", Type: "task", Priority: "high",
					Assignees: []string{"alice"}, RepositoryIDs: []string{projectTrailTestChange},
				}, request)
				out := projectTrailTestResource()
				out.RepositoryIDs, out.Changes = request.RepositoryIDs, nil
				w.WriteHeader(http.StatusCreated)
				assert.NoError(t, json.NewEncoder(w).Encode(out))
			})
			args := append([]string{"create", "--no-branch", "--title", "Scoped intent", "--body", "Plan", "--status", "open", "--type", "task", "--priority", "high", "--assignee", "alice", "--json"}, tt.args...)
			out, errOut, err := executeProjectTrailTest(t, args...)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Zero(t, project.resolveCalls, "repository-only users must not require project inspection")
			require.Zero(t, project.catalogCalls)
			require.NotContains(t, errOut, "Idempotency")
			require.NotContains(t, errOut, "unexpected-push")
			require.Contains(t, out, projectTrailTestID)
		})
	}
}

func TestProjectTrailCreateRepositoryScopeRejectsOptions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, want string
		args       []string
	}{
		{"foreign project", "must match", []string{"--project", "gh/other"}},
		{"different forge", "must match", []string{"--project", "et/acme"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"create", "--no-branch", "--title", "Intent", "--repo", "gh/acme/widget"}, tt.args...)
			_, _, err := executeProjectTrailTest(t, args...)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestProjectTrailCreateRepositoryScopeExplicitIdempotency(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			setupRepositoryTrailCreation(t, "gh", func(w http.ResponseWriter, r *http.Request) {
				calls++
				assert.Equal(t, "retry-me", r.Header.Get("Idempotency-Key"))
				var request api.ProjectTrailCreateRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				assert.Equal(t, []string{projectTrailTestChange}, request.RepositoryIDs)
				assert.Empty(t, request.Changes)
				if status == http.StatusForbidden {
					http.Error(w, "Project management is required for initial Changes or idempotent batch creation", status)
					return
				}
				w.WriteHeader(status)
				assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
			})
			_, errOut, err := executeProjectTrailTest(t, "create", "--no-branch", "--repo", "gh/acme/widget", "--title", "Intent", "--idempotency-key", "retry-me")
			if status == http.StatusForbidden {
				require.ErrorContains(t, err, "Project management is required")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, calls, "never downgrade a denied idempotent request")
			require.Contains(t, errOut, "Idempotency key: retry-me")
		})
	}
}

func TestProjectTrailCreateRepositoryScopeRefusesUnknownOwnership(t *testing.T) {
	for _, tt := range []struct {
		name string
		repo *coreapi.Repo
		err  error
		want string
	}{
		{"denied", nil, errors.New("repository access denied"), "repository access denied"},
		{"missing response", nil, nil, "identity does not match"},
		{"wrong repository", &coreapi.Repo{ID: projectTrailTestID, OwningProjectId: projectTrailTestProject}, nil, "identity does not match"},
		{"missing owner", &coreapi.Repo{ID: projectTrailTestChange}, nil, "valid project ID"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			core, project := setupRepositoryTrailCreation(t, "gh", func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected creation: %s %s", r.Method, r.URL)
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			})
			core.repo, core.repoErr = tt.repo, tt.err
			_, _, err := executeProjectTrailTest(t, "create", "--no-branch", "--repo", "gh/acme/widget", "--title", "Intent")
			require.ErrorContains(t, err, tt.want)
			require.Zero(t, project.resolveCalls)
		})
	}
}

func TestProjectTrailCreateRepositoryScopeDoesNotRetry(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			setupRepositoryTrailCreation(t, "gh", func(w http.ResponseWriter, _ *http.Request) {
				calls++
				http.Error(w, "creation refused", status)
			})
			_, errOut, err := executeProjectTrailTest(t, "create", "--no-branch", "--repo", "gh/acme/widget", "--title", "Intent")
			require.Error(t, err)
			require.Equal(t, 1, calls)
			require.NotContains(t, err.Error(), "retry with --idempotency-key")
			require.NotContains(t, errOut, "Idempotency")
		})
	}
}

func TestProjectTrailCreateRepositoryScopeChecksResponseOwner(t *testing.T) {
	setupRepositoryTrailCreation(t, "gh", func(w http.ResponseWriter, _ *http.Request) {
		out := projectTrailTestResource()
		out.ProjectID = projectTrailTestChange
		assert.NoError(t, json.NewEncoder(w).Encode(out))
	})
	_, _, err := executeProjectTrailTest(t, "create", "--no-branch", "--repo", "gh/acme/widget", "--title", "Intent")
	require.ErrorContains(t, err, "identity does not match")
}

func TestProjectTrailCreateInheritsBaseTrail(t *testing.T) {
	for _, status := range []string{"open", "draft"} {
		t.Run(status, func(t *testing.T) {
			changes, reads := 0, 0
			below := api.TrailResource{ID: projectTrailTestChange, Branch: "lower", Status: status, Parent: &api.TrailParentReference{ID: projectTrailTestID, ProjectID: projectTrailTestProject, Number: 42}}
			setupRepositoryTrailCreationWithRepo(t, "et", `{"trails_enabled":true}`, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/et/acme/trails/"+projectTrailTestID:
					reads++
					w.Header().Set("ETag", `W/"base-parent"`)
					out := projectTrailTestResource()
					out.Title = "Existing intent"
					assert.NoError(t, json.NewEncoder(w).Encode(out))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/et/acme/trails/"+projectTrailTestID+"/changes":
					changes++
					assert.Equal(t, `W/"base-parent"`, r.Header.Get("If-Match"))
					assert.Equal(t, "stack-retry", r.Header.Get("Idempotency-Key"))
					var in api.ChangeCreateRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&in))
					assert.Equal(t, "upper", in.BranchName)
					assert.Equal(t, "refs/heads/lower", in.Base)
					assert.NoError(t, json.NewEncoder(w).Encode(api.ChangeCreateResponse{ID: projectTrailTestChange, TrailID: projectTrailTestID, RepositoryID: projectTrailTestChange}))
				default:
					t.Errorf("unexpected write or read: %s %s", r.Method, r.URL)
					http.Error(w, "unexpected", http.StatusInternalServerError)
				}
			}, below)
			out, notice, err := executeProjectTrailTest(t, "create", "--repo", "et/acme/widget", "--branch", "upper", "--base", "refs/heads/lower", "--title", "Unused new intent", "--intent", "Unused body", "--priority", "high", "--idempotency-key", "stack-retry", "--json")
			require.NoError(t, err)
			require.Equal(t, 1, changes)
			require.Equal(t, 2, reads)
			require.Contains(t, out, "Existing intent")
			require.NotContains(t, out, "Unused new intent")
			require.Contains(t, notice, "base Change's trail")
			require.Contains(t, notice, "Warning: --title, --intent, --priority did not update the existing Trail")
			var result struct {
				Ignored []string `json:"ignoredTrailFlags"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			require.Equal(t, []string{"--title", "--intent", "--priority"}, result.Ignored)
			require.NotContains(t, out, "Unused body")
		})
	}
}

func TestProjectTrailCreateIgnoresInactiveBaseChanges(t *testing.T) {
	for _, status := range []string{"merged", "closed"} {
		t.Run(status, func(t *testing.T) {
			below := api.TrailResource{Branch: "lower", Status: status, Parent: &api.TrailParentReference{ID: projectTrailTestID, ProjectID: projectTrailTestProject}}
			setupRepositoryTrailCreationWithRepo(t, "et", `{"trails_enabled":true}`, repositoryTrailCreationHandler(t, "et", nil), below)
			out, notice, err := executeProjectTrailTest(t, "create", "--repo", "et/acme/widget", "--branch", "upper", "--base", "lower", "--title", "New intent", "--json")
			require.NoError(t, err)
			require.Contains(t, notice, "Created trail #")
			require.NotContains(t, out, "ignoredTrailFlags")
		})
	}
}

func TestProjectTrailCreateChecksBaseTrailEligibility(t *testing.T) {
	for _, mode := range []string{"closed", "foreign project", "missing parent"} {
		t.Run(mode, func(t *testing.T) {
			below := api.TrailResource{Branch: "lower", Status: "open", Parent: &api.TrailParentReference{ID: projectTrailTestID, ProjectID: projectTrailTestProject}}
			switch mode {
			case "foreign project":
				below.Parent.ProjectID = projectTrailTestChange
			case "missing parent":
				below.Parent = nil
			}
			reads, creates := 0, 0
			handler := repositoryTrailCreationHandler(t, "et", nil)
			setupRepositoryTrailCreationWithRepo(t, "et", `{"trails_enabled":true}`, func(w http.ResponseWriter, r *http.Request) {
				if mode == "closed" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/et/acme/trails/"+projectTrailTestID && reads == 0 {
					reads++
					out := projectTrailTestResource()
					out.Status = "closed"
					assert.NoError(t, json.NewEncoder(w).Encode(out))
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/et/acme/trails" {
					creates++
				}
				handler(w, r)
			}, below)
			_, _, err := executeProjectTrailTest(t, "create", "--repo", "et/acme/widget", "--branch", "upper", "--base", "lower", "--title", "New intent", "--json")
			if mode == "missing parent" {
				require.ErrorContains(t, err, "no discoverable Trail")
				require.Zero(t, creates)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, creates)
			}
		})
	}
}

func TestProjectTrailCreateInheritedFailureGuidance(t *testing.T) {
	for _, mode := range []string{"link", "read after link"} {
		t.Run(mode, func(t *testing.T) {
			reads, links := 0, 0
			below := api.TrailResource{Branch: "lower", Status: "open", Parent: &api.TrailParentReference{ID: projectTrailTestID, ProjectID: projectTrailTestProject}}
			setupRepositoryTrailCreationWithRepo(t, "et", `{"trails_enabled":true}`, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/et/acme/trails/"+projectTrailTestID:
					reads++
					if reads > 1 {
						http.Error(w, "result unavailable", http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("ETag", `W/"base-parent"`)
					assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/et/acme/trails/"+projectTrailTestID+"/changes":
					links++
					assert.Equal(t, "stack-retry", r.Header.Get("Idempotency-Key"))
					if mode == "link" {
						http.Error(w, "link unavailable", http.StatusServiceUnavailable)
						return
					}
					assert.NoError(t, json.NewEncoder(w).Encode(api.ChangeCreateResponse{ID: projectTrailTestChange, TrailID: projectTrailTestID, RepositoryID: projectTrailTestChange}))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.Error(w, "unexpected", http.StatusInternalServerError)
				}
			}, below)
			_, notice, err := executeProjectTrailTest(t, "create", "--repo", "et/acme/widget", "--branch", "upper", "--base", "lower", "--title", "Intent", "--idempotency-key", "stack-retry", "--json")
			require.Error(t, err)
			require.Equal(t, 1, links)
			if mode == "link" {
				require.Equal(t, 1, reads)
				require.ErrorContains(t, err, "link stacked Change to trail "+projectTrailTestID)
				require.ErrorContains(t, err, "entire trail link")
				require.ErrorContains(t, err, "--idempotency-key='stack-retry'")
				require.NotContains(t, notice, "Linked branch")
			} else {
				require.Equal(t, 2, reads)
				require.ErrorContains(t, err, "branch linked to trail "+projectTrailTestID)
				require.ErrorContains(t, err, "do not rerun trail create")
				require.Contains(t, notice, "Linked branch")
			}
		})
	}
}
