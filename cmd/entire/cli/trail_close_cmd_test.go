package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const (
	trailCloseTestPatch  = "/api/v1/repos/repo-id/changes/7"
	trailCloseTestClosed = trailCloseTestPatch + ` {"status":"closed"}`
	// trailCloseTestPromptMark is what the stubbed prompt writes on its stream.
	trailCloseTestPromptMark = "<close prompt>"
)

// stubTrailClosePrompt makes a terminal available and answers the close prompt
// with answer, recording each title shown and marking the stream it was given
// with trailCloseTestPromptMark. Not parallel-safe: replaces seams.
func stubTrailClosePrompt(t *testing.T, answer bool) *[]string {
	t.Helper()
	var titles []string
	previousCanPrompt, previousPrompt := trailCloseCanPrompt, trailClosePrompt
	trailCloseCanPrompt = func() bool { return true }
	trailClosePrompt = func(_ context.Context, errOut io.Writer, title string) (bool, error) {
		titles = append(titles, title)
		_, err := io.WriteString(errOut, trailCloseTestPromptMark)
		return answer, err
	}
	t.Cleanup(func() { trailCloseCanPrompt, trailClosePrompt = previousCanPrompt, previousPrompt })
	return &titles
}

func decodeTrailCloseResult(t *testing.T, out string) trailCloseResultJSON {
	t.Helper()
	var result trailCloseResultJSON
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out)), &result), out)
	return result
}

// close resolves a project trail to its one change and sends exactly the
// closed status to that change's repository-ID route.
// Not parallel: replaces client constructors.
func TestTrailCloseClosesTheSelectedChange(t *testing.T) {
	serveProjectMergeTrail(t)
	repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})

	out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--yes")
	require.NoError(t, err)
	require.Equal(t, []string{trailCloseTestClosed}, repos.changePatches())
	require.Empty(t, repos.mergePosts())
	require.Contains(t, out, "Change widget/7 of trail #42 (feature/work → main)")
	require.Contains(t, out, "Status:     open → closed")
	require.Contains(t, out, "Closed change widget/7 of trail #42\n"+projectMergeTestChangeURL("7"))
	require.NotContains(t, out, "trail #7")
}

// serveProjectTrailWithStatus serves the project reads of serveProjectMergeTrail
// with the change's status from status() (empty is open), so the parent's
// summary, the project change read and the repository detail agree.
func serveProjectTrailWithStatus(t *testing.T, status func() string) {
	t.Helper()
	current := func() string {
		if s := status(); s != "" {
			return s
		}
		return "open"
	}
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/gh/acme/trails/42" || r.URL.Path == projectTrailTestPath):
			parent := workingProjectTestResource()
			for i := range parent.Changes {
				parent.Changes[i].Status = current()
			}
			w.Header().Set("ETag", `W/"parent-version"`)
			assert.NoError(t, json.NewEncoder(w).Encode(parent))
		case r.Method == http.MethodGet && r.URL.Path == projectTrailTestPath+"/changes/"+projectTrailTestChange:
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": projectTrailTestChange, "number": 7, "trailId": projectTrailTestID, "repositoryId": "repo-id", "branch": "feature/work", "base": "main", "status": current()}))
		default:
			t.Errorf("unexpected project request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

// --undo reopens a closed change named as <repo>/<number>, without a prompt.
// Not parallel: replaces client constructors.
func TestTrailCloseUndoReopensTheChange(t *testing.T) {
	var repos *projectMergeRepos
	serveProjectTrailWithStatus(t, func() string { return repos.detailStatus })
	repos = setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
	repos.detailStatus = "closed"

	out, _, err := executeProjectTrailTest(t, "close", "widget/7", "--project", "gh/acme", "--undo")
	require.NoError(t, err)
	require.Equal(t, []string{trailCloseTestPatch + ` {"status":"open"}`}, repos.changePatches())
	require.Contains(t, out, "Status:     closed → open")
	require.Contains(t, out, "Reopened change widget/7 of trail #42")
}

// A trail whose only open change is in another repository closes that
// repository's change, through its own repository ID.
// Not parallel: changes CWD and replaces client constructors.
func TestTrailCloseRoutesToTheChangesRepository(t *testing.T) {
	cloneWithOrigin(t, "git@github.com:acme/widget.git")
	const apiChange = "01ARZ3NDEKTSV4RRFFQ69G5FAY"
	parent := projectTrailTestResource()
	parent.Changes = []api.ChangeSummary{
		{ID: projectTrailTestChange, RepositoryID: "repo-id", Repository: "widget", Number: 7, Title: "Merged widget work"},
		{ID: apiChange, RepositoryID: "api-id", Repository: "api", Number: 9, Title: "API work", Branch: "feature/api"},
	}
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/gh/acme/trails/42", projectTrailTestPath:
			assert.NoError(t, json.NewEncoder(w).Encode(parent))
		case projectTrailTestPath + "/changes/" + apiChange:
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": apiChange, "number": 9, "trailId": projectTrailTestID, "repositoryId": "api-id", "branch": "feature/api", "base": "main", "status": "open"}))
		default:
			t.Errorf("unexpected project request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id", "api": "api-id"})

	out, _, err := executeProjectTrailTest(t, "close", "42", "--yes")
	require.NoError(t, err)
	require.Equal(t, []string{`/api/v1/repos/api-id/changes/9 {"status":"closed"}`}, repos.changePatches())
	require.Contains(t, out, "Closed change api/9 of trail #42")
}

// With several open changes close lists them and closes nothing, even when
// one is on the checked-out branch: close never selects by checkout.
// Not parallel: changes CWD and replaces client constructors.
func TestTrailCloseWithSeveralChangesNeverGuesses(t *testing.T) {
	dir := cloneWithOrigin(t, "git@github.com:acme/widget.git")
	current := strings.TrimSpace(testutil.RunGit(t, dir, "branch", "--show-current"))
	parent := projectTrailTestResource()
	parent.Changes = []api.ChangeSummary{
		{ID: projectTrailTestChange, RepositoryID: "repo-id", Repository: "widget", Number: 7, Title: "Widget work", Branch: current},
		{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAY", RepositoryID: "api-id", Repository: "api", Number: 9, Title: "API work", Branch: "feature/api"},
	}
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.NoError(t, json.NewEncoder(w).Encode(parent))
	})
	repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id", "api": "api-id"})

	_, _, err := executeProjectTrailTest(t, "close", "42", "--yes")
	require.Error(t, err)
	require.Contains(t, err.Error(), "trail #42 has 2 open changes; choose one:")
	require.Contains(t, err.Error(), "widget/7 - Widget work")
	require.Contains(t, err.Error(), "api/9 - API work")
	require.Empty(t, repos.changePatches())
	require.Empty(t, repos.details, "listing must not read any change")
}

// Closing one change never touches the changes beneath it in its stack; the
// open ones above it are listed, and the closed ones above are not.
// Not parallel: replaces client constructors.
func TestTrailCloseListsTheOpenChangesStackedOnTop(t *testing.T) {
	serveProjectMergeTrail(t)
	repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
	repos.stack = `{"position":2,"size":4,"base":"main","pull_requests":[{"trail_number":6},{"trail_number":7,"current":true},{"trail_number":8,"status":"open"},{"trail_number":9,"status":"closed"}]}`

	out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--yes")
	require.NoError(t, err)
	require.Equal(t, []string{trailCloseTestClosed}, repos.changePatches(), "only the selected change is patched")
	require.Contains(t, out, "Stacked:    widget/8 is based on it and stays open")
	require.NotContains(t, out, "widget/6")
	require.NotContains(t, out, "widget/9")

	out, _, err = executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run", "--json")
	require.NoError(t, err)
	require.Equal(t, []string{"widget/8"}, decodeTrailCloseResult(t, out).StackedAbove)
}

// A dry run reads everything and patches nothing; it exits non-zero only when
// the close would be refused. Not parallel: replaces client constructors.
func TestTrailCloseDryRun(t *testing.T) {
	for _, tc := range []struct {
		status, want string
		refused      bool
	}{
		{"open", "Would close change widget/7 of trail #42 (dry run; nothing changed).", false},
		{"closed", "Change widget/7 of trail #42 is already closed; nothing to do.", false},
		{"merged", "", true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			serveProjectMergeTrail(t)
			repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
			repos.detailStatus = tc.status

			out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run")
			require.Empty(t, repos.changePatches())
			if tc.refused {
				require.EqualError(t, err, "cannot close change widget/7 of trail #42: it is merged")
				return
			}
			require.NoError(t, err)
			require.Contains(t, out, tc.want)
		})
	}
}

// A merged change is refused before any PATCH; one already in the requested
// state is a no-op success. Not parallel: replaces client constructors.
func TestTrailCloseRefusesMergedAndSkipsDone(t *testing.T) {
	for _, tc := range []struct {
		status string
		args   []string
		err    string
		says   string
	}{
		{"merged", []string{"--yes"}, "cannot close change widget/7 of trail #42: it is merged", ""},
		{"merged", []string{"--undo"}, "cannot reopen change widget/7 of trail #42: it is merged", ""},
		{"closed", []string{"--yes"}, "", "Change widget/7 of trail #42 is already closed; nothing to do."},
		{"open", []string{"--undo"}, "", "Change widget/7 of trail #42 is already open; nothing to do."},
	} {
		t.Run(tc.status+strings.Join(tc.args, ""), func(t *testing.T) {
			serveProjectMergeTrail(t)
			repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
			repos.detailStatus = tc.status

			out, _, err := executeProjectTrailTest(t, append([]string{"close", "widget/7", "--project", "gh/acme"}, tc.args...)...)
			require.Empty(t, repos.changePatches())
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Contains(t, out, tc.says)
		})
	}
}

// Without a terminal (or with --json) closing needs --yes, so no prompt can
// hang; --yes skips the prompt. Not parallel: replaces client constructors.
func TestTrailCloseNeedsYesWithoutATerminal(t *testing.T) {
	for _, args := range [][]string{{}, {"--json"}} {
		serveProjectMergeTrail(t)
		repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
		previous := trailCloseCanPrompt
		trailCloseCanPrompt = func() bool { return false }
		t.Cleanup(func() { trailCloseCanPrompt = previous })

		_, _, err := executeProjectTrailTest(t, append([]string{"close", "42", "--repo", "gh/acme/widget"}, args...)...)
		require.ErrorContains(t, err, "refusing to close change widget/7 of trail #42 without confirmation; pass --yes", "args %v", args)
		require.Empty(t, repos.changePatches())
	}

	serveProjectMergeTrail(t)
	repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
	titles := stubTrailClosePrompt(t, false)
	_, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--yes")
	require.NoError(t, err)
	require.Empty(t, *titles, "--yes must not prompt")
	require.Equal(t, []string{trailCloseTestClosed}, repos.changePatches())
}

// The prompt names the change with its project, the stack on top, and how to
// undo; declining closes nothing and exits zero.
// Not parallel: changes CWD and replaces client constructors.
func TestTrailClosePromptKeepsTheProject(t *testing.T) {
	cloneWithOrigin(t, "git@github.com:fork/widget.git")
	for _, answer := range []bool{false, true} {
		serveProjectMergeTrail(t)
		repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
		repos.stack = `{"pull_requests":[{"trail_number":7,"current":true},{"trail_number":8}]}`
		titles := stubTrailClosePrompt(t, answer)

		out, errOut, err := executeProjectTrailTest(t, "close", "42", "--project", "gh/acme")
		require.NoError(t, err)
		require.Len(t, *titles, 1)
		// The prompt renders on stderr (or the terminal), never on stdout,
		// so redirecting stdout cannot hide the question.
		require.Contains(t, errOut, trailCloseTestPromptMark)
		require.NotContains(t, out, trailCloseTestPromptMark)
		title := (*titles)[0]
		require.Contains(t, title, "Close change widget/7 of trail #42 without merging it?")
		require.Contains(t, title, "Stacked: widget/8 is based on it and stays open")
		require.Contains(t, title, "'entire trail close widget/7 --project gh/acme --undo'")
		if !answer {
			require.Contains(t, out, "Close cancelled.")
			require.Empty(t, repos.changePatches())
			continue
		}
		require.Equal(t, []string{trailCloseTestClosed}, repos.changePatches())
	}
}

// PATCH refusals: 401 is a login problem, 403 a missing permission, 409 the
// server's own words, all sanitized. Not parallel: replaces client constructors.
func TestTrailClosePatchErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
		not    string
	}{
		{http.StatusUnauthorized, `{"error":"unauthenticated"}`, "(run 'entire login' to re-authenticate)", ""},
		{http.StatusForbidden, `{"error":"forbidden"}`, "(you may not have permission to close changes in this repo)", "entire login"},
		{http.StatusConflict, `{"error":"Change was modified \u001b[31mconcurrently","detail":"reload and retry"}`, "Change was modified concurrently", "\x1b"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			serveProjectMergeTrail(t)
			repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
			repos.patchStatus, repos.patchBody = tc.status, tc.body

			out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--yes")
			require.Error(t, err)
			require.Len(t, repos.changePatches(), 1)
			require.True(t, strings.HasPrefix(err.Error(), "cannot close change widget/7 of trail #42: "), err.Error())
			require.Contains(t, err.Error(), tc.want)
			require.True(t, api.IsHTTPErrorStatus(err, tc.status), "the API error stays reachable")
			require.NotContains(t, out, "Closed change")
			if tc.not != "" {
				require.NotContains(t, err.Error(), tc.not)
			}
			if tc.status == http.StatusConflict {
				require.Contains(t, err.Error(), "reload and retry")
			}
		})
	}
}

// Server strings in the text report are sanitized.
// Not parallel: replaces client constructors.
func TestTrailCloseSanitizesServerStrings(t *testing.T) {
	serveProjectMergeTrail(t)
	repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
	repos.detailStatus = "draft\x1b[2J"

	out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run")
	require.NoError(t, err)
	require.NotContains(t, out, "\x1b[2J")
	require.Contains(t, out, "Would close change widget/7 of trail #42")
}

// --json writes one object for every outcome after the read: a dry run, a
// close, and a refusal (which still exits non-zero).
// Not parallel: replaces client constructors.
func TestTrailCloseJSON(t *testing.T) {
	var repos *projectMergeRepos
	serveProjectTrailWithStatus(t, func() string { return repos.detailStatus })
	repos = setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})

	out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run", "--json")
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &raw), out)
	for _, key := range []string{"number", "change", "project", "trail", "branch", "base", "status", "previousStatus", "dryRun", "closed", "url", "reasons"} {
		require.Contains(t, raw, key)
	}
	require.NotContains(t, raw, "reopened")
	dry := decodeTrailCloseResult(t, out)
	require.Equal(t, trailCloseResultJSON{
		Number: 7, Change: "widget/7", Project: "gh/acme", Trail: 42, Branch: "feature/work", Base: "main",
		Status: "open", PreviousStatus: "open", DryRun: true, Closed: dry.Closed, URL: projectMergeTestChangeURL("7"), Reasons: []string{},
	}, dry)
	require.False(t, *dry.Closed)
	require.Empty(t, repos.changePatches())

	out, _, err = executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--json", "--yes")
	require.NoError(t, err)
	done := decodeTrailCloseResult(t, out)
	require.True(t, *done.Closed)
	require.Equal(t, "closed", done.Status)
	require.Equal(t, "open", done.PreviousStatus)
	require.NotContains(t, out, "Closed change", "stdout carries only the JSON")

	repos.detailStatus = "merged"
	out, _, err = executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--json", "--yes")
	require.Error(t, err)
	refused := decodeTrailCloseResult(t, out)
	require.False(t, *refused.Closed)
	require.Equal(t, "merged", refused.Status)
	require.Equal(t, []string{err.Error()}, refused.Reasons)

	repos.detailStatus = "closed"
	out, _, err = executeProjectTrailTest(t, "close", "widget/7", "--project", "gh/acme", "--json", "--undo")
	require.NoError(t, err)
	reopened := decodeTrailCloseResult(t, out)
	require.Nil(t, reopened.Closed)
	require.True(t, *reopened.Reopened)
	require.Equal(t, "open", reopened.Status)
}

// A legacy repository trail closes through the same route and request.
func TestTrailCloseLegacyTrail(t *testing.T) {
	// Serial: replaces global clients.
	patches, out, err := runTrailChangeUpdate(t, false, []string{"close", "--yes"}, func(request map[string]any) api.TrailResource {
		status, _ := request["status"].(string) //nolint:errcheck // asserted below
		return api.TrailResource{Number: 7, Branch: "feature/work", Base: "main", Status: status}
	})
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"status": "closed"}}, patches)
	require.Contains(t, out, "Closed trail #7")
}

// A GitHub stack can hold pull requests no change links (trail_number null);
// they are named by pull request number rather than making the stack read as
// unreadable. A member with neither number still does.
// Not parallel: replaces client constructors.
func TestTrailCloseNamesUnlinkedPullRequestsAbove(t *testing.T) {
	for _, tc := range []struct {
		name, stack, says string
		above             []string
		unavailable       bool
	}{
		{"unlinked pull request",
			`{"pull_requests":[{"pr_number":10,"trail_number":6},{"pr_number":11,"trail_number":7,"current":true},{"pr_number":12,"trail_number":null,"status":"open"},{"pr_number":13,"trail_number":8}]}`,
			"Stacked:    PR #12, widget/8 are based on it and stay open", []string{"PR #12", "widget/8"}, false},
		{"member without any number",
			`{"pull_requests":[{"trail_number":7,"current":true},{"pr_number":null,"trail_number":null}]}`,
			"Stacked:    the stack could not be read; any changes based on this one stay open", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveProjectMergeTrail(t)
			repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
			repos.stack = tc.stack

			out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run")
			require.NoError(t, err)
			require.Contains(t, out, tc.says)
			require.NotContains(t, out, "widget/6", "the change beneath is not listed")

			out, _, err = executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run", "--json")
			require.NoError(t, err)
			result := decodeTrailCloseResult(t, out)
			require.Equal(t, tc.above, result.StackedAbove)
			require.Equal(t, tc.unavailable, result.StackUnavailable, "JSON tells an unreadable stack from an empty one")
			require.Empty(t, repos.changePatches())
		})
	}
}

// The plan shows a status transition only when the command will request it,
// never just before refusing. Not parallel: replaces client constructors.
func TestTrailClosePlanShowsNoTransitionBeforeARefusal(t *testing.T) {
	for _, tc := range []struct{ status, line string }{
		{"merged", "Status:     merged\n"},
		// Whitespace trims to no status: the server did not report one.
		{"  ", "Status:     unknown\n"},
	} {
		t.Run(tc.line, func(t *testing.T) {
			serveProjectMergeTrail(t)
			repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
			repos.detailStatus = tc.status

			out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run")
			require.Error(t, err)
			require.Contains(t, out, tc.line)
			require.NotContains(t, out, "→ closed")
		})
	}
}

// A PATCH the server accepts without reporting the status claims nothing: the
// text says so, and --json leaves status empty with a reason, so a script can
// tell it from a close that never ran. Not parallel: replaces client constructors.
func TestTrailCloseUnconfirmedStatus(t *testing.T) {
	page := projectMergeTestChangeURL("7")
	setup := func(t *testing.T) *projectMergeRepos {
		t.Helper()
		serveProjectMergeTrail(t)
		repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
		repos.patchStatus, repos.patchBody = http.StatusOK, `{"trail":{"number":7,"url":"`+page+`"}}`
		return repos
	}

	t.Run("text", func(t *testing.T) {
		repos := setup(t)
		out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--yes")
		require.NoError(t, err)
		require.Len(t, repos.changePatches(), 1)
		require.Contains(t, out, "Requested close of change widget/7 of trail #42, but the server did not report its status; check it at "+page)
		require.NotContains(t, out, "Closed change")
	})
	t.Run("json", func(t *testing.T) {
		setup(t)
		out, _, err := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--yes", "--json")
		require.NoError(t, err)
		result := decodeTrailCloseResult(t, out)
		require.Empty(t, result.Status, "the status is unknown, not the one read before")
		require.Equal(t, "open", result.PreviousStatus)
		require.False(t, *result.Closed)
		require.Equal(t, []string{"the server accepted the request to close change widget/7 of trail #42 but did not report its status; check it at " + page}, result.Reasons)
	})
}

// A response the CLI cannot read may follow an applied close: the error says
// the outcome is unknown and where to check, and --json claims no status.
// Not parallel: replaces client constructors.
func TestTrailCloseUnreadableResponseIsUnconfirmed(t *testing.T) {
	page := projectMergeTestChangeURL("7")
	for _, jsonOut := range []bool{false, true} {
		serveProjectMergeTrail(t)
		repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
		repos.patchStatus, repos.patchBody = http.StatusOK, `not json`
		args := []string{"close", "42", "--repo", "gh/acme/widget", "--yes"}
		if jsonOut {
			args = append(args, "--json")
		}

		out, _, err := executeProjectTrailTest(t, args...)
		require.Error(t, err)
		require.Len(t, repos.changePatches(), 1)
		require.Contains(t, err.Error(), "cannot confirm whether change widget/7 of trail #42 was closed; check it at "+page)
		if jsonOut {
			result := decodeTrailCloseResult(t, out)
			require.Empty(t, result.Status)
			require.False(t, *result.Closed)
			require.Equal(t, []string{err.Error()}, result.Reasons)
		}
	}
}

// A close that will not be requested reads no stack and lists none.
// Not parallel: replaces client constructors.
func TestTrailCloseNoOpListsNoStack(t *testing.T) {
	for _, status := range []string{"closed", "merged"} {
		serveProjectMergeTrail(t)
		repos := setupProjectMergeRepos(t, trailMergeability(t), map[string]string{"widget": "repo-id"})
		repos.detailStatus = status
		repos.stack = `{"pull_requests":[{"trail_number":7,"current":true},{"trail_number":8,"status":"open"}]}`

		out, _, _ := executeProjectTrailTest(t, "close", "42", "--repo", "gh/acme/widget", "--dry-run") //nolint:errcheck // merged refuses; only the output matters
		require.NotContains(t, out, "Stacked:", status)
		require.Empty(t, repos.changePatches())
	}
}

// Undo hints name the same trail when run from this clone: a legacy number
// keeps --repo, and both keep --context; a project change is already global.
func TestTrailCloseHintArgsKeepTheTarget(t *testing.T) {
	t.Parallel()
	closeCmd, _, err := newTrailCmdForMode(false).Find([]string{"close"})
	require.NoError(t, err)
	closeCmd.Flags().String("context", "", "")
	require.NoError(t, closeCmd.ParseFlags([]string{"--repo", "gh/acme/api", "--context", "work"}))

	require.Equal(t, "7 --repo gh/acme/api --context work", trailCloseHintArgs(closeCmd, legacyTrailChangeRef(7), true))
	require.Equal(t, "widget/7 --project gh/acme --context work", trailCloseHintArgs(closeCmd, projectTrailChangeRef("widget", 7, 42, "gh/acme"), false))
}
