package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runTrailChangeUpdate runs a trail subcommand against a fake repository whose
// PATCH records each request body and answers with respond.
func runTrailChangeUpdate(t *testing.T, project bool, args []string, respond func(request map[string]any) api.TrailResource) (patches []map[string]any, stdout string, err error) {
	t.Helper()
	return runTrailChangeUpdateOn(t, project, "", args, respond)
}

// runTrailChangeUpdateOn is runTrailChangeUpdate with the selected work read
// back in workStatus; empty keeps each fixture's default (open in project
// mode, unreported in legacy mode).
func runTrailChangeUpdateOn(t *testing.T, project bool, workStatus string, args []string, respond func(request map[string]any) api.TrailResource) (patches []map[string]any, stdout string, err error) {
	t.Helper()
	if project {
		setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
			if workStatus != "" && r.Method == http.MethodGet && r.URL.Path == projectTrailTestPath+"/changes/"+projectTrailTestChange {
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": projectTrailTestChange, "number": 7, "trailId": projectTrailTestID, "repositoryId": "repo-id", "branch": "feature/work", "base": "main", "status": workStatus}))
				return
			}
			if !serveWorkingProjectRead(t, w, r) {
				t.Errorf("unexpected project request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		})
	}
	setupWorkingRepoClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/repos/repo-id/changes/7":
			assert.False(t, project, "project mode must resolve through its owned route")
			assert.NoError(t, json.NewEncoder(w).Encode(api.TrailResource{ID: projectTrailTestChange, Number: 7, Branch: "feature/work", Status: workStatus}))
		case "PATCH /api/v1/repos/repo-id/changes/7":
			var request map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			patches = append(patches, request)
			assert.NoError(t, json.NewEncoder(w).Encode(api.TrailUpdateResponse{Trail: respond(request)}))
		default:
			t.Errorf("unexpected repository request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	selector := "7"
	if project {
		selector = "42"
	}
	cmd := newTrailCmdForMode(project)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage = true
	cmd.SetArgs(append([]string{args[0], selector, "--repo", "gh/acme/widget"}, args[1:]...))
	err = cmd.Execute()
	return patches, out.String(), err
}

func echoReadiness(request map[string]any) api.TrailResource {
	ready, _ := request["ready_for_review"].(bool) //nolint:errcheck // absent means false
	return api.TrailResource{Number: 7, Branch: "feature/work", Base: "main", ReadyForReview: &ready}
}

func TestTrailReady_SendsReadinessToTheSelectedChange(t *testing.T) {
	// Serial: replaces global clients.
	for _, project := range []bool{false, true} {
		for _, tc := range []struct {
			args  []string
			ready bool
			says  string
		}{
			{[]string{"ready"}, true, "ready for review"},
			{[]string{"ready", "--undo"}, false, "to draft"},
		} {
			t.Run(fmt.Sprintf("project=%t/%v", project, tc.args), func(t *testing.T) {
				patches, out, err := runTrailChangeUpdate(t, project, tc.args, echoReadiness)
				require.NoError(t, err)
				require.Equal(t, []map[string]any{{"ready_for_review": tc.ready}}, patches, "only readiness is sent")
				assert.Contains(t, out, tc.says)
				assert.Contains(t, out, "trail #")
			})
		}
	}
}

func TestTrailReady_FailsWhenTheServerDoesNotRecordReadiness(t *testing.T) {
	// Serial: replaces global clients.
	notTracked := func(map[string]any) api.TrailResource {
		ready := false
		return api.TrailResource{Number: 7, Branch: "feature/work", ReadyForReview: &ready}
	}
	_, out, err := runTrailChangeUpdate(t, true, []string{"ready"}, notTracked)
	require.ErrorIs(t, err, errTrailNotMarkedReady)
	assert.Empty(t, out, "must not claim success")

	stillReady := func(map[string]any) api.TrailResource {
		ready := true
		return api.TrailResource{Number: 7, Branch: "feature/work", ReadyForReview: &ready}
	}
	_, out, err = runTrailChangeUpdate(t, true, []string{"ready", "--undo"}, stillReady)
	require.ErrorContains(t, err, "is still ready for review")
	assert.Empty(t, out, "must not claim a return to draft")
}

func TestTrailReady_DoesNotClaimSuccessWhenTheServerOmitsReadiness(t *testing.T) {
	// Serial: replaces global clients.
	omitted := func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work", URL: "https://entire.example/gh/acme/-/trails/42/changes/widget/7"}
	}
	for _, args := range [][]string{{"ready"}, {"ready", "--undo"}} {
		_, out, err := runTrailChangeUpdate(t, true, args, omitted)
		require.NoError(t, err, "args %v", args)
		assert.Contains(t, out, "did not report its readiness; check it at https://entire.example/gh/acme/-/trails/42/changes/widget/7")
		assert.NotContains(t, out, "trail show", "trail show cannot confirm readiness")
		assert.NotContains(t, out, "Marked")
		assert.NotContains(t, out, "Returned")
	}
}

func TestTrailRetarget_SendsOnlyTheBase(t *testing.T) {
	// Serial: replaces global clients.
	for _, project := range []bool{false, true} {
		t.Run(fmt.Sprintf("project=%t", project), func(t *testing.T) {
			patches, out, err := runTrailChangeUpdate(t, project, []string{"retarget", "--base", " release/1.2 "}, func(request map[string]any) api.TrailResource {
				base, _ := request["base"].(string) //nolint:errcheck // asserted below
				return api.TrailResource{Number: 7, Branch: "feature/work", Base: base}
			})
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"base": "release/1.2"}}, patches)
			assert.Contains(t, out, "onto release/1.2")
		})
	}
}

func TestTrailRetarget_DoesNotClaimABaseTheServerDidNotApply(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := runTrailChangeUpdate(t, true, []string{"retarget", "--base", "release/1.2"}, func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work", Base: "main"}
	})
	require.ErrorContains(t, err, "still merges into main, not release/1.2")
	assert.NotContains(t, out, "Retargeted")

	_, out, err = runTrailChangeUpdate(t, true, []string{"retarget", "--base", "release/1.2"}, func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work"}
	})
	require.NoError(t, err)
	assert.Contains(t, out, "did not report its base")
	assert.NotContains(t, out, "Retargeted")
}

func TestTrailRetarget_RequiresABase(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"retarget", "7"}, {"retarget", "7", "--base", "  "}} {
		cmd := newTrailCmdForMode(true)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SilenceUsage = true
		cmd.SetArgs(args)
		require.ErrorContains(t, cmd.Execute(), "--base is required", "args %v", args)
	}
}

func TestTrailReadyAndRetarget_RefuseClosedWork(t *testing.T) {
	// Serial: replaces global clients.
	for _, status := range []string{"merged", "closed"} {
		setupWorkingRepoClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("must not update %s work: %s %s", status, r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			assert.NoError(t, json.NewEncoder(w).Encode(api.TrailResource{ID: projectTrailTestChange, Number: 7, Branch: "feature/work", Status: status}))
		})
		for _, args := range [][]string{{"ready", "7"}, {"retarget", "7", "--base", "main"}, {"close", "7"}} {
			cmd := newTrailCmdForMode(false)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SilenceUsage = true
			cmd.SetArgs(append(args, "--repo", "gh/acme/widget"))
			require.ErrorContains(t, cmd.Execute(), "is "+status+"; only open trail work can be changed", "%s %v", status, args)
		}
	}
}

func echoStatus(request map[string]any) api.TrailResource {
	status, _ := request["status"].(string) //nolint:errcheck // asserted by the caller
	return api.TrailResource{Number: 7, Branch: "feature/work", Base: "main", Status: status}
}

func TestTrailClose_SendsOnlyTheClosedStatus(t *testing.T) {
	// Serial: replaces global clients.
	for _, project := range []bool{false, true} {
		t.Run(fmt.Sprintf("project=%t", project), func(t *testing.T) {
			patches, out, err := runTrailChangeUpdate(t, project, []string{"close"}, echoStatus)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"status": "closed"}}, patches, "only the status is sent")
			assert.Contains(t, out, "Closed trail #")
			assert.Contains(t, out, "its branch was kept")
		})
	}
}

func TestTrailClose_JSONNamesTheProjectChange(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := runTrailChangeUpdate(t, true, []string{"close", "--json"}, echoStatus)
	require.NoError(t, err)
	var got trailCloseResultJSON
	require.NoError(t, json.Unmarshal([]byte(out), &got), "stdout carries only JSON: %q", out)
	assert.Equal(t, 7, got.Number)
	assert.Equal(t, "widget/7", got.Change)
	assert.Equal(t, 42, got.Trail)
	assert.NotEmpty(t, got.Project)
	assert.Equal(t, "feature/work", got.Branch)
	assert.Equal(t, "closed", got.Status)

	_, out, err = runTrailChangeUpdate(t, false, []string{"close", "--json"}, echoStatus)
	require.NoError(t, err)
	got = trailCloseResultJSON{}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, 7, got.Number)
	assert.Empty(t, got.Change, "legacy trails have no project change")
	assert.Zero(t, got.Trail)
}

func TestTrailClose_DoesNotClaimAStatusTheServerDidNotApply(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := runTrailChangeUpdate(t, true, []string{"close"}, func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work", Status: "open"}
	})
	require.ErrorContains(t, err, "is still open")
	assert.NotContains(t, out, "Closed")

	_, out, err = runTrailChangeUpdate(t, true, []string{"close"}, func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work", URL: "https://entire.example/gh/acme/-/trails/42/changes/widget/7"}
	})
	require.NoError(t, err)
	assert.Contains(t, out, "did not report its status; check it at https://entire.example/gh/acme/-/trails/42/changes/widget/7")
	assert.NotContains(t, out, "Closed")
}

func TestTrailCloseUndo_SendsOnlyTheOpenStatus(t *testing.T) {
	// Serial: replaces global clients.
	for _, project := range []bool{false, true} {
		t.Run(fmt.Sprintf("project=%t", project), func(t *testing.T) {
			patches, out, err := runTrailChangeUpdateOn(t, project, "closed", []string{"close", "--undo"}, echoStatus)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"status": "open"}}, patches, "only the status is sent")
			assert.Contains(t, out, "Reopened trail #")
			assert.NotContains(t, out, "Closed")
		})
	}
}

func TestTrailCloseUndo_DoesNotClaimAStatusTheServerDidNotApply(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := runTrailChangeUpdateOn(t, true, "closed", []string{"close", "--undo"}, func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work", Status: "closed"}
	})
	require.ErrorContains(t, err, "is still closed")
	assert.NotContains(t, out, "Reopened")

	_, out, err = runTrailChangeUpdateOn(t, true, "closed", []string{"close", "--undo"}, func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work"}
	})
	require.NoError(t, err)
	assert.Contains(t, out, "Requested reopening")
	assert.NotContains(t, out, "Reopened")
}

func TestTrailCloseUndo_ReopensOnlyClosedWork(t *testing.T) {
	// Serial: replaces global clients.
	for _, project := range []bool{false, true} {
		for status, want := range map[string]string{
			"open":   "is open; only closed trail work can be reopened",
			"merged": "is merged; merged trail work cannot be reopened",
		} {
			t.Run(fmt.Sprintf("project=%t/%s", project, status), func(t *testing.T) {
				patches, out, err := runTrailChangeUpdateOn(t, project, status, []string{"close", "--undo"}, echoStatus)
				require.ErrorContains(t, err, want)
				assert.Empty(t, patches, "must not reopen %s work", status)
				assert.Empty(t, out)
			})
		}
	}
}

func TestTrailCloseUndo_LeavesAnUnreportedStatusToTheServer(t *testing.T) {
	// Serial: replaces global clients.
	// The legacy fixture reports no status for the selected work.
	patches, out, err := runTrailChangeUpdateOn(t, false, "", []string{"close", "--undo"}, echoStatus)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"status": "open"}}, patches)
	assert.Contains(t, out, "Reopened trail #7")
}

func TestTrailCloseUndo_JSONReportsTheReopenedChange(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := runTrailChangeUpdateOn(t, true, "closed", []string{"close", "--undo", "--json"}, echoStatus)
	require.NoError(t, err)
	var got trailCloseResultJSON
	require.NoError(t, json.Unmarshal([]byte(out), &got), "stdout carries only JSON: %q", out)
	assert.Equal(t, "widget/7", got.Change)
	assert.Equal(t, 42, got.Trail)
	assert.Equal(t, "open", got.Status)
}

func TestTrailClose_RefusesMergedOrClosedProjectWork(t *testing.T) {
	// Serial: replaces global clients.
	for _, status := range []string{"merged", "closed"} {
		t.Run(status, func(t *testing.T) {
			patches, out, err := runTrailChangeUpdateOn(t, true, status, []string{"close"}, echoStatus)
			require.ErrorContains(t, err, "is "+status+"; only open trail work can be changed")
			assert.Empty(t, patches, "must not close %s work", status)
			assert.Empty(t, out)
		})
	}
}
