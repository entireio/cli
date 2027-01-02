package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/api"
)

const projectTrailGatesFixture = `{"head_sha":"abc1234def","mergeable":false,"conflict_status":"clean",` +
	`"checks":{"availability":"available","runs":[{"name":"ci","status":"completed","conclusion":"failure","details_url":"https://ci.example/1"}]},` +
	`"gates":[{"gate_key":"checks","status":"failed","blocking":true,"rationale":"1 check failed"}]}`

// setupProjectTrailGatesTest serves a project trail whose changes span three
// repositories: widget (two open changes), api (one merged change) and web
// (one open change the reader cannot see). It returns the per-repository
// client opens and the repository trail paths read.
func setupProjectTrailGatesTest(t *testing.T) (opens map[string]int, reads func() []string) {
	t.Helper()
	return setupProjectTrailGatesTestWith(t, nil)
}

// setupProjectTrailGatesTestWith is setupProjectTrailGatesTest with edit, when
// set, applied to each widget change's repository trail before it is served.
func setupProjectTrailGatesTestWith(t *testing.T, edit func(*api.TrailResource)) (opens map[string]int, reads func() []string) {
	t.Helper()
	setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		item := projectTrailTestResource()
		item.URL = "https://entire.io/gh/acme/-/trails/42"
		item.Changes = []api.ChangeSummary{
			{ID: "01ARZ3NDEKTSV4RRFFQ69G5FB1", RepositoryID: "repo-widget", Repository: "widget", Number: 7, Branch: "feature/a", Status: "open"},
			{ID: "01ARZ3NDEKTSV4RRFFQ69G5FB2", RepositoryID: "repo-widget", Repository: "widget", Number: 8, Branch: "feature/b", Status: "draft"},
			{ID: "01ARZ3NDEKTSV4RRFFQ69G5FB3", RepositoryID: "repo-api", Repository: "api", Number: 3, Branch: "feature/c", Status: "merged"},
			{ID: "01ARZ3NDEKTSV4RRFFQ69G5FB4", RepositoryID: "repo-web", Repository: "web", Number: 4, Branch: "feature/d", Status: "open"},
		}
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	var (
		mu   sync.Mutex
		seen []string
	)
	repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/repos/repo-widget/changes/7", "/api/v1/repos/repo-widget/changes/8":
			var n int
			_, err := fmt.Sscanf(r.URL.Path, "/api/v1/repos/repo-widget/changes/%d", &n)
			assert.NoError(t, err)
			resource := api.TrailResource{ID: "trail", Number: n, Mergeability: json.RawMessage(projectTrailGatesFixture)}
			if edit != nil {
				edit(&resource)
			}
			assert.NoError(t, json.NewEncoder(w).Encode(resource))
		default:
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		}
	}))
	t.Cleanup(repoServer.Close)
	opens = map[string]int{}
	old := newTrailAPIClient
	newTrailAPIClient = func(_ context.Context, _ bool, _, _, repo string) (*api.Client, string, error) {
		mu.Lock()
		opens[repo]++
		mu.Unlock()
		return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-" + repo, nil
	}
	t.Cleanup(func() { newTrailAPIClient = old })
	return opens, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func TestProjectTrailShowJSONIncludesChangeGates(t *testing.T) {
	opens, reads := setupProjectTrailGatesTest(t)

	out, errOut, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"widget": 1, "web": 1}, opens, "each repository opens once; a merged change's repository is not opened")
	assert.NotContains(t, reads(), "/api/v1/repos/repo-api/changes/3")
	assert.Equal(t, "Warning: could not load merge gates for 1 change(s)\n", errOut)

	var raw struct {
		Changes []map[string]json.RawMessage `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &raw), "stdout stays JSON when a read fails")
	require.Len(t, raw.Changes, 4)
	for i, c := range raw.Changes {
		require.Contains(t, c, "mergeability", "change %d always carries the key", i)
		require.NotContains(t, c, "readyForReview", "change %d has no approvals gate, so readiness is unknown", i)
	}
	for _, i := range []int{0, 1} {
		var mg trailMergeabilityJSON
		require.NoError(t, json.Unmarshal(raw.Changes[i]["mergeability"], &mg))
		assert.False(t, mg.Mergeable)
		require.Len(t, mg.Gates, 1)
		assert.Equal(t, "checks", mg.Gates[0].GateKey)
		require.Len(t, mg.Checks.Runs, 1)
		require.NotNil(t, mg.Checks.Runs[0].DetailsURL)
		assert.Equal(t, "https://ci.example/1", *mg.Checks.Runs[0].DetailsURL)
	}
	assert.JSONEq(t, "null", string(raw.Changes[2]["mergeability"]), "a merged change is not read")
	assert.JSONEq(t, "null", string(raw.Changes[3]["mergeability"]), "an unreadable change is null, not mergeable: false")
}

func TestProjectTrailShowTextIncludesChangeGates(t *testing.T) {
	setupProjectTrailGatesTest(t)

	out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
	require.NoError(t, err)
	require.Regexp(t, `(?s)  Changes:\n.*`+
		`  Gates for widget/7:\n    Mergeable:  no\n    Head:       abc1234d\n    Conflicts:  clean\n    Gates:\n      ✗ checks  failed  1 check failed\n.*`+
		`  Gates for widget/8:\n.*\nIntent:\n`, out, "gates sit under the changes, before the intent")
	require.NotContains(t, out, "Gates for api/3", "a merged change prints no gates")
	require.NotContains(t, out, "Gates for web/4", "an unreadable change prints no gates")
}

// The change a trail is reached through gets its gates even once merged, so
// `trail show <repo>/<number>` still shows why it was mergeable. Its gates
// are read through the repository client the lookup already opened, so a
// one-repository trail resolves that repository once.
func TestProjectTrailShowCurrentMergedChangeGates(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"branch", []string{"--repo", "gh/acme/widget", "--branch", "feature/a"}},
		{"change selector", []string{"widget/7", "--project", "gh/acme"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
				item := projectTrailTestResource()
				item.Changes[0].Repository, item.Changes[0].RepositoryID, item.Changes[0].Status = "", "repo-widget", "merged"
				assert.NoError(t, json.NewEncoder(w).Encode(item))
			})
			parent := &api.TrailParentReference{ID: projectTrailTestID, Number: 42, ProjectID: projectTrailTestProject,
				Host: "gh", Project: "acme", Path: projectTrailTestPath, Jurisdiction: "eu", PrimaryProcessingCell: "project-cell"}
			repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/repos/repo-widget/changes":
					assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{{
						ID: projectTrailTestChange, Number: 7, Branch: "feature/a", Parent: parent,
					}}}))
				case "/api/v1/repos/repo-widget/changes/7":
					assert.NoError(t, json.NewEncoder(w).Encode(api.TrailResource{ID: projectTrailTestChange, Number: 7, Branch: "feature/a",
						Parent: parent, Mergeability: json.RawMessage(projectTrailGatesFixture)}))
				default:
					t.Errorf("unexpected repository request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(repoServer.Close)
			opens := 0
			old := newTrailAPIClient
			newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
				opens++
				return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-widget", nil
			}
			t.Cleanup(func() { newTrailAPIClient = old })

			out, errOut, err := executeProjectTrailTest(t, append([]string{"show", "--json"}, tc.args...)...)
			require.NoError(t, err)
			require.Empty(t, errOut)
			var item struct {
				Changes []struct {
					Current      bool                   `json:"current"`
					Mergeability *trailMergeabilityJSON `json:"mergeability"`
				} `json:"changes"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &item))
			require.Len(t, item.Changes, 1)
			require.True(t, item.Changes[0].Current)
			require.NotNil(t, item.Changes[0].Mergeability, "the current change is read by the name the CLI resolved it in")
			assert.Equal(t, 1, opens, "the gates reuse the repository client the lookup opened")
		})
	}
}

// A merged or closed change the trail was reached through keeps its gate
// results as history under its status, but shows no readiness, verdict or conflict status: the
// server resets the first and stops computing the others once a change leaves
// open. --json leaves out readyForReview and keeps the snapshot as served.
func TestProjectTrailShowFinishedChangeOmitsLiveState(t *testing.T) {
	const snapshot = `{"head_sha":"abc1234def","mergeable":false,"conflict_status":"unknown",` +
		`"checks":{"availability":"not_applicable","runs":[]},` +
		`"gates":[{"gate_key":"approvals","status":"passed","blocking":true,"rationale":"1 approval(s) recorded"}]}`
	const heading = "  Gates for widget/7:\n    Status:     "
	const history = "    Head:       abc1234d\n    Gates:\n" +
		"      ✓ approvals  passed  1 approval(s) recorded\n    Checks:     not applicable\n"
	for _, tc := range []struct {
		name, summary, detail, snapshot string
		wantText                        string // what follows the status line
	}{
		{"merged", "merged", "merged", snapshot, history},
		{"closed", "closed", "closed", snapshot, history},
		{"merged since the summary was written", "open", "merged", snapshot, history},
		{"merged without a snapshot", "merged", "merged", "null", "\nIntent:\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
				item := projectTrailTestResource()
				item.Changes[0].Repository, item.Changes[0].RepositoryID, item.Changes[0].Status = "widget", "repo-widget", tc.summary
				assert.NoError(t, json.NewEncoder(w).Encode(item))
			})
			notReady := false
			change := api.TrailResource{ID: projectTrailTestChange, Number: 7, Branch: "feature/a", Status: tc.detail, ReadyForReview: &notReady,
				Parent: &api.TrailParentReference{ID: projectTrailTestID, Number: 42, ProjectID: projectTrailTestProject,
					Host: "gh", Project: "acme", Path: projectTrailTestPath, Jurisdiction: "eu", PrimaryProcessingCell: "project-cell"}}
			repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/repos/repo-widget/changes" {
					assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{change}}))
					return
				}
				assert.Equal(t, "/api/v1/repos/repo-widget/changes/7", r.URL.Path)
				detail := change
				detail.Mergeability = json.RawMessage(tc.snapshot)
				assert.NoError(t, json.NewEncoder(w).Encode(detail))
			}))
			t.Cleanup(repoServer.Close)
			old := newTrailAPIClient
			newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
				return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-widget", nil
			}
			t.Cleanup(func() { newTrailAPIClient = old })

			args := []string{"show", "--repo", "gh/acme/widget", "--branch", "feature/a"}
			text, errOut, err := executeProjectTrailTest(t, args...)
			require.NoError(t, err)
			require.Empty(t, errOut)
			require.Contains(t, text, heading+tc.detail+"\n"+tc.wantText)
			for _, absent := range []string{"Review:", "Mergeable:", "Conflicts:"} {
				require.NotContains(t, text, absent)
			}

			out, _, err := executeProjectTrailTest(t, append(args, "--json")...)
			require.NoError(t, err)
			var raw struct {
				Changes []map[string]json.RawMessage `json:"changes"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &raw))
			require.Len(t, raw.Changes, 1)
			require.NotContains(t, raw.Changes[0], "readyForReview")
			var mg *trailMergeabilityJSON
			require.NoError(t, json.Unmarshal(raw.Changes[0]["mergeability"], &mg))
			if tc.snapshot == "null" {
				require.Nil(t, mg)
				return
			}
			require.NotNil(t, mg, "--json keeps the snapshot")
			assert.False(t, mg.Mergeable)
			assert.Equal(t, "unknown", mg.ConflictStatus)
			assert.Len(t, mg.Gates, 1)
		})
	}
}

// Commands that print a project trail without reading gates omit the key
// rather than claiming every change is unknown.
func TestProjectTrailPrintWithoutGatesOmitsKey(t *testing.T) {
	t.Parallel()
	cmd := newProjectTrailShowCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, cmd.Flags().Set("json", "true"))
	require.NoError(t, printProjectTrail(cmd, projectTrailTestResource(), nil, nil))
	require.NotContains(t, out.String(), "mergeability")
}

// A repository whose ID does not match the trail's change is not read, and
// counts as a failure rather than attaching another repository's gates.
func TestProjectTrailShowGatesRepoMismatchIsUnread(t *testing.T) {
	setupProjectTrailGatesTest(t)
	old := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return api.NewClientWithBaseURL("repo-token", "http://127.0.0.1:1"), "someone-else", nil
	}
	t.Cleanup(func() { newTrailAPIClient = old })

	out, errOut, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	assert.Equal(t, "Warning: could not load merge gates for 3 change(s)\n", errOut)
	var item struct {
		Changes []struct {
			Mergeability *trailMergeabilityJSON `json:"mergeability"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &item))
	for _, c := range item.Changes {
		assert.Nil(t, c.Mergeability)
	}
}

// Past the lookup cap the current change is still read, and the reader is
// told how many changes were not.
func TestProjectTrailShowGatesCapKeepsCurrent(t *testing.T) {
	const extra = 5
	setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		item := projectTrailTestResource()
		item.Changes = nil
		for i := range trailChangeReviewLimit + extra {
			item.Changes = append(item.Changes, api.ChangeSummary{ID: fmt.Sprintf("other-%d", i), RepositoryID: "repo-widget",
				Repository: "widget", Number: 100 + i, Status: "open"})
		}
		item.Changes = append(item.Changes, api.ChangeSummary{ID: projectTrailTestChange, RepositoryID: "repo-widget",
			Repository: "widget", Number: 7, Branch: "feature/a", Status: "open"})
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/repos/repo-widget/changes" {
			assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{{
				ID: projectTrailTestChange, Number: 7, Branch: "feature/a",
				Parent: &api.TrailParentReference{ID: projectTrailTestID, Number: 42, ProjectID: projectTrailTestProject,
					Host: "gh", Project: "acme", Path: projectTrailTestPath, Jurisdiction: "eu", PrimaryProcessingCell: "project-cell"},
			}}}))
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(api.TrailResource{ID: "trail", Number: 1, Mergeability: json.RawMessage(projectTrailGatesFixture)}))
	}))
	t.Cleanup(repoServer.Close)
	old := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-widget", nil
	}
	t.Cleanup(func() { newTrailAPIClient = old })

	out, errOut, err := executeProjectTrailTest(t, "show", "--repo", "gh/acme/widget", "--branch", "feature/a", "--json")
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("Merge gates are shown for the first %d changes; %d more were not read.\n", trailChangeReviewLimit, extra+1), errOut)
	var item struct {
		Changes []struct {
			Current      bool                   `json:"current"`
			Mergeability *trailMergeabilityJSON `json:"mergeability"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &item))
	current := item.Changes[len(item.Changes)-1]
	require.True(t, current.Current)
	require.NotNil(t, current.Mergeability, "the current change is read even past the cap")
	read := 0
	for _, c := range item.Changes {
		if c.Mergeability != nil {
			read++
		}
	}
	assert.Equal(t, trailChangeReviewLimit, read)
}

// A change read successfully whose server has no snapshot yet is null in
// --json, like the repository trail's own --json, but unlike a failed read it
// raises no warning; the text view shows it as unknown.
func TestProjectTrailShowServedNullGates(t *testing.T) {
	setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
		item := projectTrailTestResource()
		item.Changes = []api.ChangeSummary{{ID: "01ARZ3NDEKTSV4RRFFQ69G5FB1", RepositoryID: "repo-widget", Repository: "widget", Number: 7, Branch: "feature/a", Status: "open"}}
		assert.NoError(t, json.NewEncoder(w).Encode(item))
	})
	repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/repos/repo-widget/changes/7", r.URL.Path)
		assert.NoError(t, json.NewEncoder(w).Encode(api.TrailResource{ID: "trail", Number: 7, Mergeability: json.RawMessage("null")}))
	}))
	t.Cleanup(repoServer.Close)
	old := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-widget", nil
	}
	t.Cleanup(func() { newTrailAPIClient = old })

	out, errOut, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	assert.Empty(t, errOut, "no snapshot is not a failed read")
	var raw struct {
		Changes []map[string]json.RawMessage `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &raw))
	require.Len(t, raw.Changes, 1)
	assert.JSONEq(t, "null", string(raw.Changes[0]["mergeability"]))

	out, errOut, err = executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
	require.NoError(t, err)
	assert.Empty(t, errOut)
	assert.Contains(t, out, "  Gates for widget/7:\n    Mergeable:  unknown\n")
}

// Not parallel: sets ENTIRE_WEB_BASE_URL and swaps the package-level
// webOpenURL seam and client constructors.
func TestProjectTrailShow_Web(t *testing.T) {
	const page = "https://entire.io/gh/acme/-/trails/42"
	// openInWeb only opens pages on the web origin; match the fixture's URLs.
	t.Setenv(api.WebBaseURLEnvVar, "https://entire.io")

	t.Run("a trail selected directly opens the trail page", func(t *testing.T) {
		opens, reads := setupProjectTrailGatesTest(t)
		opened := stubWebOpenURL(t, nil)
		out, errOut, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--web")
		require.NoError(t, err)
		assert.Equal(t, page+"\n", out)
		assert.Empty(t, errOut)
		assert.Equal(t, []string{page}, *opened)
		assert.Empty(t, opens, "--web opens no repository to read merge gates")
		assert.Empty(t, reads(), "--web reads no merge gates")
	})

	t.Run("a trail reached through a change opens the change page", func(t *testing.T) {
		setupProjectTrailTest(t, func(w http.ResponseWriter, _ *http.Request) {
			item := projectTrailTestResource()
			item.URL = page + "/"
			// The repository name is known only from how the change was reached.
			item.Changes[0].Repository, item.Changes[0].RepositoryID = "", "repo-widget"
			assert.NoError(t, json.NewEncoder(w).Encode(item))
		})
		repoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only the list the branch resolves through; the change's detail
			// is the merge gates read --web skips.
			if r.URL.Path != "/api/v1/repos/repo-widget/changes" {
				t.Errorf("trail show --web must not request %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			assert.NoError(t, json.NewEncoder(w).Encode(api.TrailListResponse{Trails: []api.TrailResource{{
				ID: projectTrailTestChange, Number: 7, Branch: "feature/a",
				Parent: &api.TrailParentReference{ID: projectTrailTestID, Number: 42, ProjectID: projectTrailTestProject,
					Host: "gh", Project: "acme", Path: projectTrailTestPath, Jurisdiction: "eu", PrimaryProcessingCell: "project-cell"},
			}}}))
		}))
		t.Cleanup(repoServer.Close)
		old := newTrailAPIClient
		newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
			return api.NewClientWithBaseURL("repo-token", repoServer.URL), "repo-widget", nil
		}
		t.Cleanup(func() { newTrailAPIClient = old })
		opened := stubWebOpenURL(t, nil)

		out, errOut, err := executeProjectTrailTest(t, "show", "--repo", "gh/acme/widget", "--branch", "feature/a", "-w")
		require.NoError(t, err)
		assert.Equal(t, page+"/changes/widget/7\n", out)
		assert.Empty(t, errOut)
		assert.Equal(t, []string{page + "/changes/widget/7"}, *opened)
	})

	t.Run("json is refused", func(t *testing.T) {
		opens, _ := setupProjectTrailGatesTest(t)
		opened := stubWebOpenURL(t, nil)
		_, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--web", "--json")
		require.ErrorContains(t, err, "none of the others can be")
		assert.Empty(t, *opened)
		assert.Empty(t, opens)
	})
}

func TestProjectTrailWebURL(t *testing.T) {
	t.Parallel()
	const page = "https://entire.io/gh/acme/-/trails/42"
	item := api.ProjectTrail{URL: page, Changes: []api.ChangeSummary{
		{ID: "named", Repository: "widget", Number: 7},
		{ID: "unnumbered", Repository: "widget"},
	}}
	for name, tc := range map[string]struct {
		current *projectTrailCurrentChange
		want    string
	}{
		"no current change":            {nil, page},
		"current change":               {&projectTrailCurrentChange{ID: "named"}, page + "/changes/widget/7"},
		"change without a number yet":  {&projectTrailCurrentChange{ID: "unnumbered", Repo: "widget"}, page},
		"change missing from the list": {&projectTrailCurrentChange{ID: "gone", Repo: "widget"}, page},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, projectTrailWebURL(item, tc.current))
		})
	}
}

func TestProjectTrailChangeURL(t *testing.T) {
	t.Parallel()
	const want = "https://entire.io/gh/acme/-/trails/42/changes/widget/7"
	for name, tc := range map[string]struct{ trailURL, selector, want string }{
		"plain":            {"https://entire.io/gh/acme/-/trails/42", "widget/7", want},
		"trailing slash":   {" https://entire.io/gh/acme/-/trails/42/ ", "widget/7", want},
		"query is kept":    {"https://entire.io/gh/acme/-/trails/42?view=intent", "widget/7", want + "?view=intent"},
		"fragment dropped": {"https://entire.io/gh/acme/-/trails/42#top", "widget/7", want},
		"no trail URL":     {"", "widget/7", ""},
		"no selector":      {"https://entire.io/gh/acme/-/trails/42", "", ""},
		"unparseable":      {"https://entire.io/%zz", "widget/7", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, projectTrailChangeURL(tc.trailURL, tc.selector))
		})
	}
}

// Readiness is only recorded behind an approvals gate and reset once a change
// is merged or closed, so `trail show` reports it for a live change with that
// gate and leaves it out otherwise, where a stored false would wrongly read as
// a draft. A change in the legacy draft status is one, so it keeps its false.
func TestReadTrailChangeStateReadiness(t *testing.T) {
	t.Parallel()
	const withApprovals = `{"mergeable":false,"conflict_status":"clean","checks":{"availability":"available","runs":[]},` +
		`"gates":[{"gate_key":"approvals","status":"failed","blocking":true,"rationale":"No reviewers have approved this trail"}]}`
	draft, ready := false, true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resource := api.TrailResource{ID: "trail", Status: "open", ReadyForReview: &draft, Mergeability: json.RawMessage(withApprovals)}
		switch r.URL.Path {
		case "/api/v1/trails/gh/acme/widget/1":
			resource.Number = 1
		case "/api/v1/trails/gh/acme/widget/2":
			resource.Number, resource.ReadyForReview = 2, &ready
		case "/api/v1/trails/gh/acme/widget/3":
			resource.Number, resource.Mergeability = 3, json.RawMessage(projectTrailGatesFixture)
		case "/api/v1/trails/gh/acme/widget/4":
			resource.Number, resource.Status = 4, "merged"
		case "/api/v1/trails/gh/acme/widget/5":
			resource.Number, resource.Status = 5, "closed"
		case "/api/v1/trails/gh/acme/widget/6":
			resource.Number, resource.Status = 6, "draft"
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(resource))
	}))
	t.Cleanup(srv.Close)
	access := &trailRepoAccess{Client: api.NewClientWithBaseURL("tok", srv.URL), BasePath: "/api/v1/trails/gh/acme/widget"}

	for number, want := range map[int]*bool{1: &draft, 2: &ready, 3: nil, 4: nil, 5: nil, 6: &draft} {
		state, err := readTrailChangeState(t.Context(), access, number)
		require.NoError(t, err)
		require.NotNil(t, state.mergeability, "change %d", number)
		assert.Equal(t, want, state.readyForReview, "change %d", number)
	}
}

func TestProjectTrailShowTextPrintsReadiness(t *testing.T) {
	t.Parallel()
	draft, ready := false, true
	render := func(readiness *bool) string {
		var out bytes.Buffer
		changes := []projectTrailChangeJSON{{
			ChangeSummary:  api.ChangeSummary{ID: "c1", Repository: "widget", Number: 7, Branch: "feature/a", Status: "open"},
			ReadyForReview: readiness, selector: "widget/7", gatesLoaded: true,
		}}
		printProjectTrailDetails(&out, projectTrailTestResource(), changes)
		return out.String()
	}
	require.Contains(t, render(&draft), "  Gates for widget/7:\n    Review:     draft\n    Mergeable:  unknown\n")
	require.Contains(t, render(&ready), "    Review:     ready for review\n")
	require.NotContains(t, render(nil), "Review:")
	require.NotContains(t, render(&draft), "    Status:", "only a merged or closed change repeats its status")
}

// Through the whole command: a change with an approvals gate carries its
// readiness in --json, one without leaves the key out.
func TestProjectTrailShowJSONIncludesReadiness(t *testing.T) {
	const withApprovals = `{"mergeable":false,"conflict_status":"clean","checks":{"availability":"available","runs":[]},` +
		`"gates":[{"gate_key":"approvals","status":"failed","blocking":true,"rationale":"No reviewers have approved this trail"}]}`
	stored := false // the change's readiness; set to true below
	setupProjectTrailGatesTestWith(t, func(resource *api.TrailResource) {
		ready := stored
		resource.ReadyForReview = &ready
		if resource.Number == 7 {
			resource.Mergeability = json.RawMessage(withApprovals)
		}
	})

	out, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	var raw struct {
		Changes []map[string]json.RawMessage `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &raw))
	require.Len(t, raw.Changes, 4)
	require.Contains(t, raw.Changes[0], "readyForReview", "widget/7 has an approvals gate")
	assert.JSONEq(t, "false", string(raw.Changes[0]["readyForReview"]), "a draft is false, not omitted")
	assert.NotContains(t, raw.Changes[1], "readyForReview", "widget/8 has no approvals gate")

	text, _, err := executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
	require.NoError(t, err)
	require.Contains(t, text, "  Gates for widget/7:\n    Review:     draft\n")
	require.NotRegexp(t, `Gates for widget/8:\n    Review:`, text)

	// Once marked ready, the same change reads true.
	stored = true
	out, _, err = executeProjectTrailTest(t, "show", "42", "--project", "gh/acme", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &raw))
	assert.JSONEq(t, "true", string(raw.Changes[0]["readyForReview"]), "a ready change is true")
	text, _, err = executeProjectTrailTest(t, "show", "42", "--project", "gh/acme")
	require.NoError(t, err)
	require.Contains(t, text, "  Gates for widget/7:\n    Review:     ready for review\n")
}
