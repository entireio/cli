//go:build integration

package integration

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/contexts"
	"github.com/entireio/cli/internal/entireclient/discovery"
	"github.com/entireio/cli/internal/entireclient/tokenstore"
)

// trailResumeIntegrationClusterSlug is the fake processing placement's
// cluster, used to join /api/v1/repos' RepoPlacement.ClusterSlug to
// /api/v1/clusters' Cluster.Slug (see cell_target.go's cellTargetForPlacement).
const trailResumeIntegrationClusterSlug = "trail-resume-cluster"

func TestTrailResume_UsesCheckpointSessionsWhenLocalStateIsMissing(t *testing.T) {
	t.Parallel()

	env := NewFeatureBranchEnv(t)
	addTrailResumeIntegrationOrigin(t, env, "https://github.com/entireio/cli.git")

	firstSession := env.NewSession()
	firstPrompt := "Create hello method"
	if err := env.SimulateUserPromptSubmitWithPrompt(firstSession.ID, firstPrompt); err != nil {
		t.Fatalf("SimulateUserPromptSubmit first session: %v", err)
	}
	firstContent := "def hello; :hello; end\n"
	env.WriteFile("hello.rb", firstContent)
	firstSession.CreateTranscript(firstPrompt, []FileChange{{Path: "hello.rb", Content: firstContent}})
	if err := env.SimulateStop(firstSession.ID, firstSession.TranscriptPath); err != nil {
		t.Fatalf("SimulateStop first session: %v", err)
	}

	secondSession := env.NewSession()
	secondPrompt := "Create goodbye method"
	if err := env.SimulateUserPromptSubmitWithPrompt(secondSession.ID, secondPrompt); err != nil {
		t.Fatalf("SimulateUserPromptSubmit second session: %v", err)
	}
	secondContent := "def goodbye; :goodbye; end\n"
	env.WriteFile("goodbye.rb", secondContent)
	secondSession.CreateTranscript(secondPrompt, []FileChange{{Path: "goodbye.rb", Content: secondContent}})
	if err := env.SimulateStop(secondSession.ID, secondSession.TranscriptPath); err != nil {
		t.Fatalf("SimulateStop second session: %v", err)
	}

	env.GitCommitWithHooks("Add hello and goodbye methods", "hello.rb", "goodbye.rb")
	checkpointID := env.GetLatestCheckpointIDFromHistory()

	if err := env.ClearSessionState(firstSession.ID); err != nil {
		t.Fatalf("clear first session state: %v", err)
	}
	if err := env.ClearSessionState(secondSession.ID); err != nil {
		t.Fatalf("clear second session state: %v", err)
	}

	trail := api.TrailResource{
		ID:        "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Number:    7,
		URL:       "https://entire.io/gh/entireio/cli/trails/7",
		Branch:    env.GetCurrentBranch(),
		Base:      masterBranch,
		Title:     "Resume checkpoint sessions from trail",
		Status:    "open",
		Phase:     "building",
		CreatedAt: time.Now().Add(-time.Hour).UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	server := newTrailResumeIntegrationAPIServer(t, trail)
	defer server.Close()
	configureTrailResumeIntegrationAuth(t, env, server.URL)

	contextOutput := env.RunCLI("trail", "--insecure-http-auth", "resume", "321", "--no-resume")
	for _, want := range []string{
		"Trail #321",
		"Checkpoint sessions:",
		firstSession.ID,
		secondSession.ID,
		checkpointID,
		"Create hello method",
		"Create goodbye method",
		"entire trail resume 321 --project gh/entireio --branch feature/test-branch --session " + firstSession.ID,
		"entire trail resume 321 --project gh/entireio --branch feature/test-branch --session " + secondSession.ID,
		"entire trail finding 321 --project gh/entireio --branch feature/test-branch --json",
	} {
		if !strings.Contains(contextOutput, want) {
			t.Fatalf("trail resume --no-resume output missing %q:\n%s", want, contextOutput)
		}
	}
	if strings.Contains(contextOutput, "none found") {
		t.Fatalf("trail resume should not report missing local sessions after reading checkpoint metadata:\n%s", contextOutput)
	}

	resumeOutput := env.RunCLI("trail", "--insecure-http-auth", "resume", "321", "--session", secondSession.ID)
	for _, want := range []string{
		"Restored checkpoint " + checkpointID + " (1 session)",
		"claude -r " + secondSession.ID,
		"Create goodbye method",
	} {
		if !strings.Contains(resumeOutput, want) {
			t.Fatalf("trail resume --session output missing %q:\n%s", want, resumeOutput)
		}
	}

	restoredTranscript := filepath.Join(env.ClaudeProjectDir, secondSession.ID+".jsonl")
	data, err := os.ReadFile(restoredTranscript)
	if err != nil {
		t.Fatalf("read restored transcript %s: %v", restoredTranscript, err)
	}
	if !strings.Contains(string(data), "Create goodbye method") {
		t.Fatalf("restored transcript does not contain selected session prompt:\n%s", data)
	}
}

func newTrailResumeIntegrationAPIServer(t *testing.T, trail api.TrailResource) *httptest.Server {
	t.Helper()
	const parentID = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	const parentPath = "/api/v1/gh/entireio/trails/" + parentID
	const projectID = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	parent := api.ProjectTrail{ID: parentID, Number: 321, ProjectID: projectID, Title: trail.Title, Status: "open",
		Changes: []api.ChangeSummary{{ID: trail.ID, RepositoryID: "placement-primary", Repository: "cli", Branch: trail.Branch}}}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveIntegrationCellCatalog(t, w, r, true) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/project-resolver/gh/entireio":
			writeTrailResumeIntegrationJSON(t, w, map[string]any{
				"project": map[string]any{
					"capabilities": map[string]bool{"canCreateRepository": true, "canDelete": false, "canManageAccess": false, "canManageTrails": false, "canManagePlugins": false},
					"id":           projectID, "name": "entireio", "region": "us", "ownerId": projectID,
					"ownerType": "org", "provider": "github", "createdAt": "2026-09-01T00:00:00Z",
					"primaryProcessingCell": trailResumeIntegrationClusterSlug, "apiUrl": serverURLWithPath(r, ""),
				},
				"reference": map[string]string{"host": "gh", "forge_prefix": "gh", "project": "entireio"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == parentPath || r.URL.Path == "/api/v1/gh/entireio/trails/321"):
			writeTrailResumeIntegrationJSON(t, w, parent)
		case r.Method == http.MethodGet && r.URL.Path == parentPath+"/changes/"+trail.ID:
			writeTrailResumeIntegrationJSON(t, w, api.ChangeResource{TrailResource: trail, TrailID: parentID, RepositoryID: "placement-primary"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/placement-primary/changes":
			writeTrailResumeIntegrationJSON(t, w, api.TrailListResponse{
				Trails: []api.TrailResource{trail},
				Total:  1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/placement-primary/changes/7":
			writeTrailResumeIntegrationJSON(t, w, trail)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/placement-primary/changes/7/reviews/comments":
			writeTrailResumeIntegrationJSON(t, w, map[string]any{
				"comments": []any{},
				"hasMore":  false,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	return server
}

// serveIntegrationCellCatalog answers the fake core's token exchange, repos
// index and cluster catalog, which resolveRepoCellPlacement (cell_target.go)
// reads to route entireio/cli to the fake cell at this same server. With
// onboarded false the index holds no repos, so the repo resolves as not
// onboarded. Reports whether it handled the request.
func serveIntegrationCellCatalog(t *testing.T, w http.ResponseWriter, r *http.Request, onboarded bool) bool {
	t.Helper()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == pathOAuthToken:
		writeTrailResumeIntegrationJSON(t, w, map[string]any{
			"access_token": "trail-resume-data-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos":
		// A single placement, named as this repo's processing placement,
		// joined to the cluster below by ClusterSlug.
		// *ListReposOutputBody, not the value: its MarshalJSON (which
		// correctly omits unset Opt* fields via the generated jx encoder)
		// has a pointer receiver, and stdlib encoding/json only picks that
		// up if the boxed value's dynamic type is the pointer.
		body := &coreapi.ListReposOutputBody{Repos: []coreapi.RepoIndexEntry{}}
		if onboarded {
			body.Repos = append(body.Repos, coreapi.RepoIndexEntry{
				FullName: "entireio/cli",
				ID:       "repo-entireio-cli",
				Primaries: coreapi.NewOptRepoPrimaries(coreapi.RepoPrimaries{
					Processing: "placement-primary",
					GitData:    "placement-primary",
				}),
				Placements: []coreapi.RepoPlacement{
					{
						ID:           "placement-primary",
						ClusterSlug:  trailResumeIntegrationClusterSlug,
						Cell:         trailResumeIntegrationClusterSlug,
						Jurisdiction: "us",
						Status:       coreapi.RepoPlacementStatusReady,
					},
				},
			})
		}
		writeTrailResumeIntegrationJSON(t, w, body)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/clusters":
		writeTrailResumeIntegrationJSON(t, w, &coreapi.ListClustersOutputBody{
			Clusters: []coreapi.Cluster{
				{
					Slug:         trailResumeIntegrationClusterSlug,
					Jurisdiction: "us",
					PublicUrl:    serverURLWithPath(r, ""),
					ApiUrl:       coreapi.NewOptString(serverURLWithPath(r, "")),
					IsDefault:    true,
				},
			},
		})
	default:
		return false
	}
	return true
}

func writeTrailResumeIntegrationJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("encode JSON response: %v", err)
	}
}

func configureTrailResumeIntegrationAuth(t *testing.T, env *TestEnv, coreURL string) {
	t.Helper()

	configDir := filepath.Join(env.RepoDir, ".entire-test-config")
	xdgCacheHome := filepath.Join(env.RepoDir, ".entire-test-cache")
	tokenStorePath := filepath.Join(env.RepoDir, ".entire-test-tokens.json")
	service := tokenstore.CoreKeyringService(coreURL)
	handle := "tester"

	if err := contexts.Save(configDir, &contexts.File{
		CurrentContext: "tester@trail-resume",
		Contexts: []*contexts.Context{
			{
				Name:            "tester@trail-resume",
				CoreURL:         coreURL,
				Handle:          handle,
				KeychainService: service,
			},
		},
	}); err != nil {
		t.Fatalf("save auth context: %v", err)
	}

	host := mustTrailResumeIntegrationHost(t, coreURL)
	cacheDir := filepath.Join(xdgCacheHome, "entire")
	if err := discovery.ModifyAPICores(cacheDir, func(c discovery.ClusterCoresCache) error {
		c.SetEntry(host, discovery.CoresEntry{CoreURLs: []string{coreURL}})
		return nil
	}); err != nil {
		t.Fatalf("seed API discovery cache: %v", err)
	}

	tokenStore := map[string]map[string]string{
		service: {
			handle: tokenstore.EncodeTokenWithExpiration(fakeTrailCellLoginJWT(coreURL), 7200),
		},
	}
	tokenData, err := json.Marshal(tokenStore)
	if err != nil {
		t.Fatalf("marshal token store: %v", err)
	}
	if err := os.WriteFile(tokenStorePath, tokenData, 0o600); err != nil {
		t.Fatalf("write token store: %v", err)
	}

	env.ExtraEnv = append(env.ExtraEnv,
		"ENTIRE_API_BASE_URL="+coreURL,
		"ENTIRE_CONFIG_DIR="+configDir,
		"XDG_CACHE_HOME="+xdgCacheHome,
		"ENTIRE_TOKEN_STORE=file",
		"ENTIRE_TOKEN_STORE_PATH="+tokenStorePath,
	)
}

func fakeTrailCellLoginJWT(iss string) string {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload := enc.EncodeToString(fmt.Appendf(nil,
		`{"iss":%q,"sub":"user-123","home_jurisdiction":"us","exp":%d}`,
		iss, time.Now().Add(time.Hour).Unix()))
	return header + "." + payload + "." + enc.EncodeToString([]byte("sig"))
}

func mustTrailResumeIntegrationHost(t *testing.T, rawURL string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse URL %q: %v", rawURL, err)
	}
	if parsed.Host == "" {
		t.Fatalf("URL %q has no host", rawURL)
	}
	return parsed.Host
}

func addTrailResumeIntegrationOrigin(t *testing.T, env *TestEnv, remoteURL string) {
	t.Helper()

	testutil.RunGit(t, env.RepoDir, "remote", "add", "origin", remoteURL)

	configData, err := os.ReadFile(filepath.Join(env.RepoDir, ".git", "config"))
	if err != nil {
		t.Fatalf("read git config after remote add: %v", err)
	}
	if !strings.Contains(string(configData), remoteURL) {
		t.Fatalf("git config does not contain origin URL %q:\n%s", remoteURL, configData)
	}
	env.AcceptGitConfigChanges(string(configData))
}
