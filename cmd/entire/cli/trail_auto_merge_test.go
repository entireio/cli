package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/trail"
)

const autoMergeTestHead = "0123456789abcdef0123456789abcdef01234567"

const autoMergeTestHeadSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func echoAutoMerge(request map[string]any) api.TrailResource {
	sw, _ := request["auto_merge"].(map[string]any) //nolint:errcheck // absent means off
	on, _ := sw["enabled"].(bool)                   //nolint:errcheck // absent means off
	login := "alice"
	state := &api.TrailAutoMerge{Enabled: on, Available: true}
	if on {
		state.EnabledBy = &trail.Author{ID: "acct", Login: &login}
	}
	return api.TrailResource{Number: 7, Branch: "feature/work", Base: "main", AutoMerge: state}
}

func TestTrailAutoMerge_SwitchesTheSelectedChange(t *testing.T) {
	// Serial: replaces global clients.
	for _, project := range []bool{false, true} {
		for _, tc := range []struct {
			args []string
			sent map[string]any
			says string
		}{
			{[]string{"auto-merge"}, map[string]any{"enabled": true}, "Auto-merge is on for trail #"},
			{[]string{"auto-merge", "--head", strings.ToUpper(autoMergeTestHead)}, map[string]any{"enabled": true, "expected_head_sha": autoMergeTestHead}, "merges it as @alice once its blocking gates pass"},
			{[]string{"auto-merge", "--head", autoMergeTestHeadSHA256}, map[string]any{"enabled": true, "expected_head_sha": autoMergeTestHeadSHA256}, "merges it as @alice once its blocking gates pass"},
			{[]string{"auto-merge", "--off"}, map[string]any{"enabled": false}, "Auto-merge is off for trail #"},
		} {
			t.Run(fmt.Sprintf("project=%t/%v", project, tc.args), func(t *testing.T) {
				patches, out, err := runTrailChangeUpdate(t, project, tc.args, echoAutoMerge)
				require.NoError(t, err)
				require.Equal(t, []map[string]any{{"auto_merge": tc.sent}}, patches, "only the switch is sent")
				assert.Contains(t, out, tc.says)
			})
		}
	}
}

func TestTrailAutoMerge_DoesNotClaimWhatTheServerDidNotDo(t *testing.T) {
	// Serial: replaces global clients.
	stillOff := func(map[string]any) api.TrailResource {
		return api.TrailResource{Number: 7, Branch: "feature/work", AutoMerge: &api.TrailAutoMerge{Available: true}}
	}
	_, out, err := runTrailChangeUpdate(t, true, []string{"auto-merge"}, stillOff)
	require.ErrorContains(t, err, "auto-merge is still off")
	assert.Empty(t, out)

	omitted := func(map[string]any) api.TrailResource { return api.TrailResource{Number: 7, Branch: "feature/work"} }
	_, out, err = runTrailChangeUpdate(t, true, []string{"auto-merge"}, omitted)
	require.NoError(t, err)
	assert.Contains(t, out, "did not report it")
	assert.NotContains(t, out, "Auto-merge is on")
}

func TestTrailAutoMerge_RefusesABadHeadBeforeSending(t *testing.T) {
	// Serial: replaces global clients.
	for _, args := range [][]string{
		{"auto-merge", "--head", "0123456"},
		{"auto-merge", "--head", autoMergeTestHead + "0"},
		{"auto-merge", "--head", autoMergeTestHeadSHA256[:63]},
		{"auto-merge", "--off", "--head", autoMergeTestHead},
	} {
		patches, _, err := runTrailChangeUpdate(t, true, args, echoAutoMerge)
		require.Error(t, err, "args %v", args)
		assert.Empty(t, patches, "args %v", args)
	}
}

func TestAutoMergeRefusal_PutsEachCodeInPlainWords(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code string
		on   bool
		says string
	}{
		{"auto_merge_needs_session", true, "switch it on on entire.com"},
		{"auto_merge_needs_person", true, "Only a person's own login"},
		{"auto_merge_head_moved", true, "Nothing was switched on. Run entire trail show"},
		{"auto_merge_branches_changed", true, "try again"},
		{"auto_merge_no_push", true, "Entire refused auto-merge (auto_merge_no_push): cannot push"},
		{"merge_in_progress", false, "the merge goes ahead"},
	} {
		err := autoMergeRefusal(fmt.Errorf("trail API: %w", &api.HTTPError{StatusCode: 422, Code: tc.code, Message: "cannot push"}), tc.on)
		require.ErrorContains(t, err, tc.says, tc.code)
		var he *api.HTTPError
		require.ErrorAs(t, err, &he, "%s: entire-api's error stays in the chain", tc.code)
		assert.Equal(t, tc.code, he.Code)
	}
	other := &api.HTTPError{StatusCode: 409, Code: "conflict"}
	require.ErrorIs(t, autoMergeRefusal(other, true), other, "other refusals pass through")
	plain := errors.New("network down")
	assert.Equal(t, plain, autoMergeRefusal(plain, true))
}

// linkTestServer answers trail link and the switch-on after it. autoMerge is
// the state the link response and trail reads report; patch answers the
// switch-on, or nil when none is expected.
func linkTestServer(t *testing.T, autoMerge *api.ChangeAutoMerge, patch func(w http.ResponseWriter, body map[string]any)) (*[]api.ChangeCreateRequest, *[]map[string]any) {
	t.Helper()
	var links []api.ChangeCreateRequest
	var patches []map[string]any
	setupRepositoryTrailCreation(t, "gh", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == projectTrailTestPath:
			w.Header().Set("ETag", `W/"parent-version"`)
			item := projectTrailTestResource()
			item.Changes[0].Repository, item.Changes[0].AutoMerge = "widget", autoMerge
			assert.NoError(t, json.NewEncoder(w).Encode(item))
		case r.Method == http.MethodPost && r.URL.Path == projectTrailTestPath+"/changes":
			var request api.ChangeCreateRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			links = append(links, request)
			w.WriteHeader(http.StatusCreated)
			assert.NoError(t, json.NewEncoder(w).Encode(api.ChangeCreateResponse{ID: projectTrailTestChange, TrailID: projectTrailTestID, RepositoryID: projectTrailTestChange, AutoMerge: autoMerge}))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/"+projectTrailTestChange+"/changes/7":
			assert.Equal(t, "Bearer repo-token", r.Header.Get("Authorization"), "the switch-on goes to the repository's cell")
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			patches = append(patches, body)
			if patch == nil {
				t.Errorf("unexpected switch-on: %v", body)
				http.NotFound(w, r)
				return
			}
			patch(w, body)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	return &links, &patches
}

func linkArgs(extra ...string) []string {
	return append([]string{"link", projectTrailTestID, "--project", "gh/acme", "--repo", "gh/acme/widget", "--branch", "feature/existing"}, extra...)
}

func TestProjectTrailLink_AutoMergeLinksThenSwitchesOn(t *testing.T) {
	// Serial: replaces global clients.
	links, patches := linkTestServer(t, nil, func(w http.ResponseWriter, _ map[string]any) {
		login := "alice"
		requested := "requested"
		assert.NoError(t, json.NewEncoder(w).Encode(api.TrailUpdateResponse{Trail: api.TrailResource{Number: 7,
			AutoMerge: &api.TrailAutoMerge{Enabled: true, Available: true, Source: &requested, EnabledBy: &trail.Author{Login: &login}}}}))
	})
	out, errOut, err := executeProjectTrailTest(t, linkArgs("--auto-merge")...)
	require.NoError(t, err)
	require.Len(t, *links, 1)
	assert.Nil(t, (*links)[0].AutoMerge, "the link does not ask; a refusal would fail it")
	assert.Equal(t, []map[string]any{{"auto_merge": map[string]any{"enabled": true}}}, *patches)
	assert.Contains(t, out, "Linked branch feature/existing to trail #42")
	assert.Contains(t, errOut, "Auto-merge is on for this change as requested: Entire merges it as @alice")
	assert.Contains(t, errOut, "entire trail auto-merge widget/7 --repo=gh/acme/widget --project=gh/acme --off")
}

func TestProjectTrailLink_AutoMergeRefusalKeepsTheChange(t *testing.T) {
	// Serial: replaces global clients.
	_, patches := linkTestServer(t, nil, refuseNeedsSession(t))
	out, errOut, err := executeProjectTrailTest(t, linkArgs("--auto-merge", "--json")...)
	require.NoError(t, err, "the change was linked; the refusal is a warning")
	require.Len(t, *patches, 1)
	assert.Contains(t, out, projectTrailTestID)
	assert.Contains(t, errOut, "Warning: the change was created, but entire refused auto-merge (auto_merge_needs_session)")
	assert.Contains(t, errOut, "with your own sign-in to Entire")
	assert.Contains(t, errOut, "switch it on on entire.com")
	assert.NotContains(t, errOut, "Auto-merge is on")
}

// refuseNeedsSession answers the switch-on with entire-api's problem
// document for auto_merge_needs_session (autoMergeUnavailable).
func refuseNeedsSession(t *testing.T) func(http.ResponseWriter, map[string]any) {
	t.Helper()
	return func(w http.ResponseWriter, _ map[string]any) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, err := w.Write([]byte(`{"type":"https://entire.com/errors/auto_merge_needs_session","title":"Unprocessable Entity","status":422,` +
			`"detail":"Auto-merge can only be switched on with your own sign-in to Entire, not a plugin, connector or API token",` +
			`"code":"auto_merge_needs_session","request_id":"req-1"}`))
		assert.NoError(t, err)
	}
}

func TestProjectTrailLink_RefusalKeepsTheRepositoryDefault(t *testing.T) {
	// Serial: replaces global clients.
	byDefault := autoMergeSourceRepoDefault
	_, patches := linkTestServer(t, &api.ChangeAutoMerge{Enabled: true, Available: true, Source: &byDefault}, refuseNeedsSession(t))
	out, errOut, err := executeProjectTrailTest(t, linkArgs("--auto-merge", "--json")...)
	require.NoError(t, err)
	require.Len(t, *patches, 1)
	assert.Contains(t, errOut, "Warning: the change was created, but entire refused auto-merge (auto_merge_needs_session)")
	assert.Contains(t, errOut, "Auto-merge is on for this change because the repository switches it on by default")
	assert.Contains(t, errOut, "entire trail auto-merge widget/7 --repo=gh/acme/widget --project=gh/acme --off")
	assert.Contains(t, out, `"autoMerge"`)
}

func TestProjectTrailLink_WarnsWhenTheSwitchOnDidNotTakeHold(t *testing.T) {
	// Serial: replaces global clients.
	for name, tc := range map[string]struct {
		answer *api.TrailAutoMerge
		says   string
	}{
		"still off":  {&api.TrailAutoMerge{Available: true}, "auto-merge is still off for the new change"},
		"not stated": {nil, "the server did not report it"},
	} {
		t.Run(name, func(t *testing.T) {
			linkTestServer(t, nil, func(w http.ResponseWriter, _ map[string]any) {
				assert.NoError(t, json.NewEncoder(w).Encode(api.TrailUpdateResponse{Trail: api.TrailResource{Number: 7, AutoMerge: tc.answer}}))
			})
			_, errOut, err := executeProjectTrailTest(t, linkArgs("--auto-merge")...)
			require.NoError(t, err)
			assert.Contains(t, errOut, "Warning: ")
			assert.Contains(t, errOut, tc.says)
			assert.NotContains(t, errOut, "Auto-merge is on")
		})
	}
}

func TestProjectTrailCreate_AutoMergeSwitchesOnTheNewChange(t *testing.T) {
	// Serial: replaces global clients.
	var patches []map[string]any
	handler := repositoryTrailCreationHandler(t, "gh", func(change api.ChangeCreateRequest) {
		assert.Nil(t, change.AutoMerge, "the link does not ask; a refusal would fail it")
	})
	setupRepositoryTrailCreation(t, "gh", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == projectTrailTestPath:
			item := projectTrailTestResource()
			item.Changes[0].Repository = "widget"
			assert.NoError(t, json.NewEncoder(w).Encode(item))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/"+projectTrailTestChange+"/changes/7":
			assert.Equal(t, "Bearer repo-token", r.Header.Get("Authorization"))
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			patches = append(patches, body)
			assert.NoError(t, json.NewEncoder(w).Encode(api.TrailUpdateResponse{Trail: api.TrailResource{Number: 7, AutoMerge: &api.TrailAutoMerge{Enabled: true, Available: true}}}))
		default:
			handler(w, r)
		}
	})
	out, errOut, err := executeProjectTrailTest(t, "create", "--project", "gh/acme", "--repo", "gh/acme/widget", "--title", "Intent", "--branch", "feature/new", "--auto-merge", "--json")
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"auto_merge": map[string]any{"enabled": true}}}, patches)
	assert.Contains(t, errOut, "Auto-merge is on for this change as requested")
	assert.Contains(t, errOut, "entire trail auto-merge widget/7")
	var created api.ProjectTrail
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	require.NotEmpty(t, created.Changes)
	require.NotNil(t, created.Changes[0].AutoMerge, "the switch-on's state reaches the printed trail")
	assert.True(t, created.Changes[0].AutoMerge.Enabled)
}

func TestTrailMerge_PendingGatesHintAtAutoMerge(t *testing.T) {
	// Serial: replaces newTrailAPIClient.
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, checksWait),
		trailJSON: `{"id":"trail-example","number":7,"status":"open","branch":"feature/example","base":"trunk","title":"Example","auto_merge":{"enabled":false,"available":true}}`}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")
	require.Error(t, err)
	assert.Contains(t, out, "Auto-merge: off")
	assert.Contains(t, err.Error(), "hint: to have Entire merge it once the gates pass, run 'entire trail auto-merge 7")
}

func TestProjectTrailLink_NoAutoMergeDeclinesTheRepositoryDefault(t *testing.T) {
	// Serial: replaces global clients.
	links, _ := linkTestServer(t, &api.ChangeAutoMerge{Available: true}, nil)
	_, errOut, err := executeProjectTrailTest(t, linkArgs("--no-auto-merge")...)
	require.NoError(t, err)
	require.Len(t, *links, 1)
	require.NotNil(t, (*links)[0].AutoMerge)
	assert.False(t, *(*links)[0].AutoMerge)
	assert.NotContains(t, errOut, "Auto-merge")
}

func TestProjectTrailLink_SaysWhenTheRepositoryDefaultSwitchedItOn(t *testing.T) {
	// Serial: replaces global clients.
	byDefault := autoMergeSourceRepoDefault
	links, _ := linkTestServer(t, &api.ChangeAutoMerge{Enabled: true, Available: true, Source: &byDefault}, nil)
	out, errOut, err := executeProjectTrailTest(t, linkArgs("--json")...)
	require.NoError(t, err)
	assert.Nil(t, (*links)[0].AutoMerge, "nothing asked: the repository decides")
	assert.Contains(t, errOut, "Auto-merge is on for this change because the repository switches it on by default")
	assert.Contains(t, errOut, "entire trail auto-merge widget/7")
	assert.Contains(t, out, `"autoMerge"`)
}

func TestProjectTrailCreate_AutoMergeFlagsNeedABranch(t *testing.T) {
	// Serial: replaces global clients.
	setupRepositoryTrailCreation(t, "gh", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	for _, args := range [][]string{
		{"create", "--repo", "gh/acme/widget", "--title", "Intent", "--no-branch", "--auto-merge"},
		{"create", "--repo", "gh/acme/widget", "--title", "Intent", "--branch", "x", "--auto-merge", "--no-auto-merge"},
	} {
		_, _, err := executeProjectTrailTest(t, args...)
		require.Error(t, err, "args %v", args)
	}
}

func TestProjectTrailLinkRetry_RepeatsTheAutoMergeChoice(t *testing.T) {
	t.Parallel()
	target := &projectTrailTarget{TrailID: projectTrailTestID, Host: "gh", Project: "acme", RepoRef: "gh/acme/widget"}
	for _, tc := range []struct {
		flag    string
		decline bool
		want    string
	}{
		{"--auto-merge", false, " --auto-merge"},
		{"--no-auto-merge", true, " --no-auto-merge"},
	} {
		cmd := newProjectTrailCreateCmd()
		require.NoError(t, cmd.ParseFlags([]string{tc.flag}))
		change := projectTrailChangeRequest("", "", "feature/x", "main", trailBranchActionLink)
		change.AutoMerge = declineAutoMerge(tc.decline)
		assert.Contains(t, projectTrailLinkRetry(cmd, target, change, "key"), tc.want)
	}
}

func TestAutoMergeShowLine(t *testing.T) {
	t.Parallel()
	login, byDefault := "alice", autoMergeSourceRepoDefault
	assert.Empty(t, autoMergeShowLine(nil))
	assert.Empty(t, autoMergeShowLine(&api.ChangeAutoMerge{}), "off and unavailable says nothing")
	assert.Equal(t, "off", autoMergeShowLine(&api.ChangeAutoMerge{Available: true}))
	assert.Equal(t, "on, switched on by @alice, repository default; merges once its blocking gates pass",
		autoMergeShowLine(&api.ChangeAutoMerge{Enabled: true, Source: &byDefault, EnabledBy: &api.ChangeAutoMergeActor{Login: &login}}))
}

func TestAutoMergeTimelineSummary(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "auto-merge on (repository default)", autoMergeTimelineSummary(trailTimelineItem{Kind: "auto_merge_enabled", Source: "repo_default"}))
	assert.Equal(t, "auto-merge off: someone other than the person who switched it on pushed",
		autoMergeTimelineSummary(trailTimelineItem{Kind: "auto_merge_disabled", Reason: "pushed_by_other"}))
	assert.Equal(t, "auto-merge off: some_new_reason (why)", autoMergeTimelineSummary(trailTimelineItem{Kind: "auto_merge_disabled", Reason: "some_new_reason", Detail: "why"}))
	assert.Empty(t, autoMergeTimelineSummary(trailTimelineItem{Kind: "trail_branch_pushed"}))
}

func TestWithAutoMergeHint_OnlyForPendingGatesWhenItCanHelp(t *testing.T) {
	t.Parallel()
	blocked := errors.New("blocked")
	ref := trailMergeRef{Args: "widget/7 --project gh/acme"}
	pending := []api.TrailGate{{GateKey: "checks", Status: trailGatePending}}
	available := &api.TrailResource{AutoMerge: &api.TrailAutoMerge{Available: true}}

	err := withAutoMergeHint(blocked, available, ref, pending)
	require.ErrorIs(t, err, blocked)
	assert.Contains(t, err.Error(), "entire trail auto-merge widget/7 --project gh/acme")

	assert.Equal(t, blocked, withAutoMergeHint(blocked, available, ref, []api.TrailGate{{Status: "failed"}}), "a failing gate needs fixing first")
	assert.Equal(t, blocked, withAutoMergeHint(blocked, &api.TrailResource{AutoMerge: &api.TrailAutoMerge{Enabled: true, Available: true}}, ref, pending), "already on")
	assert.Equal(t, blocked, withAutoMergeHint(blocked, &api.TrailResource{}, ref, pending), "not available")
}

func TestPrintProjectTrailChangeGates_ShowsAutoMerge(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	styles := newStatusStyles(&out)
	label := func(s string) string { return s }
	changes := []projectTrailChangeJSON{
		{ChangeSummary: api.ChangeSummary{Branch: "a", AutoMerge: &api.ChangeAutoMerge{Available: true}}, gatesLoaded: true, selector: "widget/7"},
		{ChangeSummary: api.ChangeSummary{Branch: "b", AutoMerge: &api.ChangeAutoMerge{}}, gatesLoaded: true, selector: "widget/8"},
	}
	printProjectTrailChangeGates(&out, styles, label, changes)
	assert.Equal(t, 1, strings.Count(out.String(), "Auto-merge: "), out.String())
	assert.Contains(t, out.String(), "Auto-merge: off")
}

func TestPrintProjectTrailChangeGates_ShowsAutoMergeWithoutGates(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	changes := []projectTrailChangeJSON{
		{ChangeSummary: api.ChangeSummary{Branch: "a", AutoMerge: &api.ChangeAutoMerge{Enabled: true, Available: true}}, selector: "widget/7"},
		{ChangeSummary: api.ChangeSummary{Branch: "b"}, selector: "widget/8"},
	}
	printProjectTrailChangeGates(&out, newStatusStyles(&out), func(s string) string { return s }, changes)
	assert.Equal(t, "  Auto-merge for widget/7: on; merges once its blocking gates pass\n", out.String(),
		"a change that will merge by itself says so even when its gates were not read")
}

func TestAutoMergeCommand(t *testing.T) {
	t.Parallel()
	command := func(flags ...string) *cobra.Command {
		cmd := &cobra.Command{}
		cmd.Flags().String("repo", "", "")
		cmd.Flags().String("project", "", "")
		require.NoError(t, cmd.ParseFlags(flags))
		return cmd
	}
	other := &projectTrailTarget{Host: "gh", Project: "other"}
	for name, tc := range map[string]struct {
		cmd    *cobra.Command
		repo   string
		number int
		branch string
		want   string
	}{
		"change known":          {command(), "widget", 7, "feature/x", "entire trail auto-merge widget/7 --off"},
		"change unknown":        {command(), "", 0, "feature/x", "entire trail auto-merge --branch=feature/x --off"},
		"repo of another owner": {command("--repo", "gh/other/api"), "api", 7, "feature/x", "entire trail auto-merge api/7 --repo=gh/other/api --project=gh/other --off"},
		"typed project kept":    {command("--repo", "gh/other/api", "--project", "gh/other"), "", 0, "feature/x", "entire trail auto-merge --branch=feature/x --repo=gh/other/api --project=gh/other --off"},
	} {
		assert.Equal(t, tc.want, autoMergeCommand(tc.cmd, other, tc.repo, tc.number, tc.branch, true), name)
		assert.Equal(t, strings.TrimSuffix(tc.want, " --off"), autoMergeCommand(tc.cmd, other, tc.repo, tc.number, tc.branch, false), name)
	}
}

func TestPrintReviewStreamEvent_AutoMerge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ev   reviewStreamEvent
		want string
	}{
		{reviewStreamEvent{EventType: "auto_merge.enabled", ActorID: "01ACCOUNT", Payload: map[string]any{"source": "requested", "delegation_id": "d"}},
			"auto-merge on by 01ACCOUNT\n"},
		{reviewStreamEvent{EventType: "auto_merge.disabled", Payload: map[string]any{"reason": "token_expired"}},
			"auto-merge off: the 7-day permission to merge ran out (by Entire)\n"},
		{reviewStreamEvent{EventType: "auto_merge.disabled", ActorID: "01ACCOUNT", Payload: map[string]any{"reason": "requested"}},
			"auto-merge off: someone switched it off (by 01ACCOUNT)\n"},
	} {
		var out bytes.Buffer
		printReviewStreamEvent(&out, tc.ev)
		assert.Equal(t, tc.want, out.String())
	}
}

func TestSwitchOnAutoMergeAfterLink_NamesTheLinkedChangeWhenNotListed(t *testing.T) {
	t.Parallel()
	onCmd := "entire trail auto-merge --branch=feature/b --repo=gh/acme/widget --project=gh/acme"
	got, warning := switchOnAutoMergeAfterLink(t.Context(), nil, "repo", api.ProjectTrail{}, "missing", onCmd)
	assert.Nil(t, got)
	assert.Contains(t, warning, "once it is, run "+onCmd, "a bare command would switch the checked-out branch instead")
}
