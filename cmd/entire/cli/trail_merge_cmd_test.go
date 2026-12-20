package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/stretchr/testify/require"
)

const (
	trailMergeTestRepoID = "repo_example"
	trailMergeTestHead   = "head-example"
	trailMergeRepoPath   = "/api/v1/repos/" + trailMergeTestRepoID + "/changes/7"
	trailMergeLookupBase = "/api/v1/repos/repo_example/changes"
)

// trailMergeability builds a mergeability body in the server's shape
// (entire-api TrailMergeabilityResponse), starting from a mergeable trail
// whose checks gate passed, then applying edits.
func trailMergeability(t *testing.T, edits ...func(map[string]any)) string {
	t.Helper()
	m := map[string]any{
		"bypass_policy": "admins", "mergeable": true, "approval_gate_passed": true,
		"behind_by": 0, "comparison_status": "available", "conflict_status": "clean",
		"head_sha": trailMergeTestHead,
		"gates": []any{
			map[string]any{"gate_type": "checks", "gate_key": "checks", "blocking": true, "status": "passed", "state": "evaluated", "rationale": nil, "value": nil},
		},
		"checks": map[string]any{"availability": "available", "runs": []any{
			map[string]any{"name": "build", "status": "completed", "conclusion": "success"},
		}},
	}
	for _, edit := range edits {
		edit(m)
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return string(b)
}

func withGate(g map[string]any) func(map[string]any) {
	return func(m map[string]any) {
		gates, ok := m["gates"].([]any)
		if !ok {
			panic("trailMergeability: gates is not a list")
		}
		m["gates"] = append(gates, g)
	}
}

func withField(key string, value any) func(map[string]any) {
	return func(m map[string]any) { m[key] = value }
}

var (
	blocked         = withField("mergeable", false)
	baseChecksRed   = withGate(map[string]any{"gate_type": "base_checks", "gate_key": "base_checks", "blocking": true, "status": "failed", "state": "evaluated", "rationale": "trunk is red: acme/entire-api build #1234 failed", "value": map[string]any{"web_url": "https://ci.example.com/acme/entire-api/builds/1234", "build_number": 1234}})
	findingsAdvisry = withGate(map[string]any{"gate_type": "findings", "gate_key": "findings", "blocking": false, "status": "failed", "state": "evaluated", "rationale": "advisory findings open"})
)

type trailMergeStub struct {
	t            *testing.T
	lookupBase   string
	trailJSON    string
	mergeability string
	// recheck, if set, replaces mergeability once a bypass prompt has been
	// shown (the re-read after confirmation).
	recheck string
	// bypassAction is the detail's actions.merge_with_bypass; empty means
	// enabled. noActions omits actions entirely, as an older server would.
	bypassAction string
	noActions    bool
	mergeStatus  int
	mergeBody    string
	// stack is the /stack read's "stack" value; empty means no stack.
	stack            string
	stackUnavailable bool
	// onStack runs while the server handles the /stack read.
	onStack    func()
	stackReads int
	// beneath is the mergeability of each trail beneath, by its detail path.
	beneath map[string]string

	canPrompt bool     // what the TTY probe reports
	confirm   bool     // the answer to the bypass prompt
	prompts   []string // title of each bypass prompt shown

	mu    sync.Mutex
	posts []string
}

func (s *trailMergeStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	trail := s.trailJSON
	if trail == "" {
		trail = `{"id":"trail-example","number":7,"status":"open","branch":"feature/example","base":"trunk","title":"Example"}`
	}
	switch r.Method + " " + r.URL.Path {
	case "GET " + trailMergeRepoPath:
		// The repo_id-addressed detail, which carries mergeability and actions.
		s.mu.Lock()
		m := s.mergeability
		if len(s.prompts) > 0 && s.recheck != "" {
			m = s.recheck
		}
		s.mu.Unlock()
		extra := `,"mergeability":` + m
		if !s.noActions {
			bypass := s.bypassAction
			if bypass == "" {
				bypass = `{"state":"enabled","reason":null}`
			}
			extra += `,"actions":{"merge":{"state":"blocked","reason":"merge_gates_failed"},"merge_with_bypass":` + bypass + `}`
		}
		_, _ = fmt.Fprint(w, strings.TrimSuffix(strings.TrimSpace(trail), "}")+extra+"}")
	case "GET " + s.lookupBase + "/7":
		_, _ = fmt.Fprint(w, trail)
	case "GET " + s.lookupBase:
		_, _ = fmt.Fprint(w, `{"items":[{"id":"trail-example","number":7,"status":"open","branch":"feature/example","base":"trunk","title":"Example"}]}`)
	case "GET " + trailMergeRepoPath + "/stack":
		s.mu.Lock()
		s.stackReads++
		s.mu.Unlock()
		if s.onStack != nil {
			s.onStack()
		}
		stack := s.stack
		if stack == "" {
			stack = "null"
		}
		if err := json.NewEncoder(w).Encode(struct {
			Stack       json.RawMessage `json:"stack"`
			Unavailable bool            `json:"unavailable,omitempty"`
		}{Stack: json.RawMessage(stack), Unavailable: s.stackUnavailable}); err != nil {
			s.t.Errorf("encode stack response: %v", err)
		}
	case "POST " + trailMergeRepoPath + "/merge":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			s.t.Error(err)
		}
		s.mu.Lock()
		s.posts = append(s.posts, string(body))
		s.mu.Unlock()
		if s.mergeStatus != 0 {
			w.WriteHeader(s.mergeStatus)
		}
		_, _ = fmt.Fprint(w, s.mergeBody)
	default:
		if m, ok := s.beneath[r.URL.Path]; ok && r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `{"mergeability":`+m+`}`)
			return
		}
		s.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *trailMergeStub) mergePosts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.posts...)
}

// Tests using this are not parallel: it replaces the newTrailAPIClient seam.
func runTrailMergeTest(t *testing.T, stub *trailMergeStub, repo string, args ...string) (string, error) {
	t.Helper()
	return runTrailMergeTestArgs(t, stub, append([]string{"merge", "7", "--repo", repo}, args...)...)
}

func runTrailMergeTestArgs(t *testing.T, stub *trailMergeStub, args ...string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	previous := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		return api.NewClientWithBaseURL("token", srv.URL), trailMergeTestRepoID, nil
	}
	t.Cleanup(func() { newTrailAPIClient = previous })
	previousCanPrompt, previousPrompt := trailMergeCanPrompt, trailMergeBypassPrompt
	trailMergeCanPrompt = func() bool { return stub.canPrompt }
	trailMergeBypassPrompt = func(_ context.Context, _ io.Writer, title string) (bool, error) {
		stub.mu.Lock()
		stub.prompts = append(stub.prompts, title)
		stub.mu.Unlock()
		return stub.confirm, nil
	}
	t.Cleanup(func() { trailMergeCanPrompt, trailMergeBypassPrompt = previousCanPrompt, previousPrompt })

	// The repository-scoped tree keeps its own selector semantics; project
	// mode is covered in trail_merge_project_test.go.
	cmd := newTrailCmdForMode(false)
	cmd.SetContext(t.Context())
	cmd.SetArgs(args)
	cmd.SilenceUsage = true // as the root command does
	cmd.SilenceErrors = true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err := cmd.Execute()
	return out.String(), err
}

func TestTrailMerge_BlockedWithoutForce(t *testing.T) {
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed)}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.Error(t, err)
	require.Contains(t, out, "trunk is red: acme/entire-api build #1234 failed")
	require.Contains(t, out, "https://ci.example.com/acme/entire-api/builds/1234")
	require.Contains(t, err.Error(), "trail #7 is not mergeable")
	require.Contains(t, err.Error(), "--force")
	require.Empty(t, stub.mergePosts(), "a blocked merge without --force must not POST")
}

func TestTrailMerge_BlockersComeFromMergeabilityGates(t *testing.T) {
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed, findingsAdvisry)}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.Error(t, err)
	_, blockedBy, ok := strings.Cut(out, "Blocked by:")
	require.True(t, ok, out)
	require.Contains(t, blockedBy, "base_checks: trunk is red")
	require.NotContains(t, blockedBy, "findings", "a non-blocking gate does not block the merge")
	require.NotContains(t, blockedBy, "checks: passed", "a passed gate does not block the merge")
}

// The readiness header is the `trail show` mergeability view (tested with
// printTrailMergeability), plus how far the branch is behind its base.
func TestTrailMerge_HeaderUsesTrailShowView(t *testing.T) {
	failedChecks := func(m map[string]any) {
		m["gates"] = []any{map[string]any{"gate_type": "checks", "gate_key": "checks", "blocking": true, "status": "failed", "state": "evaluated", "rationale": "build failed"}}
		m["checks"] = map[string]any{"availability": "available", "runs": []any{
			map[string]any{"name": "build", "status": "completed", "conclusion": "failure"},
			map[string]any{"name": "lint", "status": "completed", "conclusion": "success"},
			map[string]any{"name": "e2e", "status": "in_progress", "conclusion": nil},
		}}
	}
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, failedChecks, withField("behind_by", 2))}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--dry-run")

	require.Error(t, err)
	for _, want := range []string{
		"Trail #7 (feature/example → trunk)",
		"Mergeable:  no",
		"✗ checks  failed  build failed",
		"Checks:     1 passed · 1 running · 1 failed (3 total)",
		"✗ build  failure",
		"Behind:     2 commits behind its base",
	} {
		require.Contains(t, out, want)
	}
}

func TestTrailMerge_FallbackBlockersReportCI(t *testing.T) {
	// Not mergeable, yet no blocking gate says why: describe from the summary.
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked,
		withField("gates", []any{}),
		withField("checks", map[string]any{"availability": "available", "runs": []any{map[string]any{"name": "build", "status": "completed", "conclusion": "failure"}}}))}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.Error(t, err)
	require.Contains(t, out, "CI checks failed")
	require.Empty(t, stub.mergePosts())
}

func TestTrailMerge_ForceSendsBypass(t *testing.T) {
	for _, target := range []struct{ repo, lookupBase string }{
		{"gh/acme/widget", "/api/v1/repos/repo_example/changes"},
		{"et/acme/widget", trailMergeLookupBase},
	} {
		t.Run(target.repo, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, lookupBase: target.lookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed),
				mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`,
			}
			out, err := runTrailMergeTest(t, stub, target.repo, "--force", "--yes")

			require.NoError(t, err)
			posts := stub.mergePosts()
			require.Len(t, posts, 1)
			require.JSONEq(t, `{"expectedHeadSha":"`+trailMergeTestHead+`","bypass":true}`, posts[0])
			require.Contains(t, out, "trunk is red: acme/entire-api build #1234 failed")
			require.Contains(t, out, "Merged trail #7 into trunk (merge-example), bypassing 1 blocking gate")
		})
	}
}

func TestTrailMerge_MergeableWithoutForceOmitsBypass(t *testing.T) {
	stub := &trailMergeStub{
		t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t),
		mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`,
	}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.NoError(t, err)
	posts := stub.mergePosts()
	require.Len(t, posts, 1)
	require.JSONEq(t, `{"expectedHeadSha":"`+trailMergeTestHead+`"}`, posts[0])
	require.Contains(t, out, "Merged trail #7 into trunk (merge-example)")
}

func TestTrailMerge_DeleteBranchFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no flag leaves it to the repo", want: `{"expectedHeadSha":"` + trailMergeTestHead + `"}`},
		{name: "delete-branch", args: []string{"--delete-branch"}, want: `{"expectedHeadSha":"` + trailMergeTestHead + `","deleteBranch":true}`},
		{name: "no-delete-branch sends an explicit false", args: []string{"--no-delete-branch"}, want: `{"expectedHeadSha":"` + trailMergeTestHead + `","deleteBranch":false}`},
		{name: "delete-branch=false keeps the branch", args: []string{"--delete-branch=false"}, want: `{"expectedHeadSha":"` + trailMergeTestHead + `","deleteBranch":false}`},
		{name: "no-delete-branch=false leaves it to the repo", args: []string{"--no-delete-branch=false"}, want: `{"expectedHeadSha":"` + trailMergeTestHead + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, withField("delete_branch_on_merge", true)),
				mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`,
			}
			_, err := runTrailMergeTest(t, stub, "et/acme/widget", tc.args...)

			require.NoError(t, err)
			posts := stub.mergePosts()
			require.Len(t, posts, 1)
			require.JSONEq(t, tc.want, posts[0])
		})
	}
}

func TestTrailMerge_DeleteBranchFlagsAreExclusive(t *testing.T) {
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t)}
	_, err := runTrailMergeTest(t, stub, "et/acme/widget", "--delete-branch", "--no-delete-branch")

	require.ErrorContains(t, err, "[delete-branch no-delete-branch] were all set")
	require.Empty(t, stub.mergePosts())
}

func TestTrailMerge_ReportsBranchOutcome(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		trail string
		body  string
		want  string
	}{
		{name: "deleted", body: `"branchDeleted":true`, want: "Deleted branch feature/example\n"},
		{name: "kept by repo setting", body: `"branchDeleted":false,"branchKeptReason":"disabled"`, want: "Kept branch feature/example: the repo's delete-branch-on-merge setting is off\n"},
		{name: "kept by flag", args: []string{"--no-delete-branch"}, body: `"branchDeleted":false,"branchKeptReason":"not_requested"`, want: "Kept branch feature/example: the merge was asked to keep it\n"},
		{name: "kept by negated delete flag", args: []string{"--delete-branch=false"}, body: `"branchDeleted":false,"branchKeptReason":"not_requested"`, want: "Kept branch feature/example: the merge was asked to keep it\n"},
		{name: "base", body: `"branchDeleted":false,"branchKeptReason":"base"`, want: "Kept branch feature/example: it is the trail's base\n"},
		{name: "stacked", body: `"branchDeleted":false,"branchKeptReason":"stacked"`, want: "Kept branch feature/example: an open trail based on it could not be moved\n"},
		{name: "claimed", body: `"branchDeleted":false,"branchKeptReason":"claimed"`, want: "Kept branch feature/example: another trail claims its name\n"},
		{name: "moved", body: `"branchDeleted":false,"branchKeptReason":"moved"`, want: "Kept branch feature/example: it no longer points at the merged commit\n"},
		{name: "protected", body: `"branchDeleted":false,"branchKeptReason":"protected"`, want: "Kept branch feature/example: it is protected\n"},
		{name: "default branch", body: `"branchDeleted":false,"branchKeptReason":"default_branch"`, want: "Kept branch feature/example: it is the repo's default branch\n"},
		{name: "failed", body: `"branchDeleted":false,"branchKeptReason":"failed"`, want: "Kept branch feature/example: deleting it, or moving the trails based on it, failed\n"},
		{name: "unknown reason is shown sanitized", body: `"branchDeleted":false,"branchKeptReason":"new\u001b[2J_reason"`, want: "Kept branch feature/example: new_reason\n"},
		{
			name:  "branch name is sanitized",
			trail: `{"id":"trail-example","number":7,"status":"open","branch":"feat\u001b]8;;https://example.com\u0007ure","base":"trunk","title":"Example"}`,
			body:  `"branchDeleted":true`, want: "Deleted branch feature\n",
		},
		{
			name:  "no branch name",
			trail: `{"id":"trail-example","number":7,"status":"open","branch":"","base":"trunk","title":"Example"}`,
			body:  `"branchDeleted":true`, want: "Deleted the trail's branch\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, lookupBase: trailMergeLookupBase, trailJSON: tc.trail,
				mergeability: trailMergeability(t, withField("delete_branch_on_merge", true)),
				mergeBody:    `{"ok":true,"mergeCommitSha":"merge-example",` + tc.body + `}`,
			}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", tc.args...)

			require.NoError(t, err)
			_, after, ok := strings.Cut(out, "(merge-example)\n")
			require.True(t, ok, out)
			require.Equal(t, tc.want, after)
		})
	}
}

// A GitHub-backed trail's branch is GitHub's to delete: the server reports
// neither outcome, and the CLI prints none.
func TestTrailMerge_GitHubTrailReportsNoBranchOutcome(t *testing.T) {
	stub := &trailMergeStub{
		t: t, lookupBase: "/api/v1/repos/repo_example/changes", mergeability: trailMergeability(t, withField("delete_branch_on_merge", nil)),
		mergeBody: `{"ok":true,"mergeCommitSha":"merge-example","branchDeleted":false}`,
	}
	out, err := runTrailMergeTest(t, stub, "gh/acme/widget")

	require.NoError(t, err)
	require.Contains(t, out, "Merged trail #7 into trunk (merge-example)")
	require.NotContains(t, out, "Kept ")
	require.NotContains(t, out, "Deleted ")
	require.NotContains(t, out, "Branch:", "GitHub decides whether the branch is deleted")
}

// The server ignores the choice for a GitHub-backed trail, so a flag that
// could be contradicted by GitHub's own setting is refused before anything is
// read or merged.
func TestTrailMerge_GitHubTrailRefusesDeleteBranchFlags(t *testing.T) {
	for _, flag := range []string{"--delete-branch", "--no-delete-branch", "--delete-branch=false"} {
		t.Run(flag, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: "/api/v1/repos/repo_example/changes", mergeability: trailMergeability(t), mergeBody: `{"ok":true}`}
			_, err := runTrailMergeTest(t, stub, "gh/acme/widget", flag)

			require.ErrorContains(t, err, "--delete-branch and --no-delete-branch apply to native trails only")
			require.Empty(t, stub.mergePosts())
		})
	}
}

func TestTrailMerge_ReadinessShowsBranchPlan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edits []func(map[string]any)
		args  []string
		trail string
		want  string
	}{
		{name: "repo deletes", edits: []func(map[string]any){withField("delete_branch_on_merge", true)}, want: "Branch:     delete after merge (repo default); open trails based on it move to trunk\n"},
		{name: "repo keeps", edits: []func(map[string]any){withField("delete_branch_on_merge", false)}, want: "Branch:     keep after merge (repo default)\n"},
		{name: "flag deletes", edits: []func(map[string]any){withField("delete_branch_on_merge", false)}, args: []string{"--delete-branch"}, want: "Branch:     delete after merge (requested); open trails based on it move to trunk\n"},
		{name: "flag keeps", edits: []func(map[string]any){withField("delete_branch_on_merge", true)}, args: []string{"--no-delete-branch"}, want: "Branch:     keep after merge (requested)\n"},
		{name: "negated delete flag keeps", edits: []func(map[string]any){withField("delete_branch_on_merge", true)}, args: []string{"--delete-branch=false"}, want: "Branch:     keep after merge (requested)\n"},
		{name: "negated keep flag defers", edits: []func(map[string]any){withField("delete_branch_on_merge", true)}, args: []string{"--no-delete-branch=false"}, want: "Branch:     delete after merge (repo default); open trails based on it move to trunk\n"},
		{
			name: "base is sanitized", edits: []func(map[string]any){withField("delete_branch_on_merge", true)},
			trail: `{"id":"trail-example","number":7,"status":"open","branch":"feature/example","base":"tru\u001b[2Jnk","title":"Example"}`,
			want:  "open trails based on it move to trunk\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, trailJSON: tc.trail, mergeability: trailMergeability(t, tc.edits...)}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", append([]string{"--dry-run"}, tc.args...)...)

			require.NoError(t, err)
			require.Contains(t, out, tc.want)
			require.Empty(t, stub.mergePosts())
		})
	}
	for name, edits := range map[string][]func(map[string]any){
		"server without the setting": nil,
		"setting reported as null":   {withField("delete_branch_on_merge", nil)},
	} {
		t.Run(name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, edits...)}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--dry-run")

			require.NoError(t, err)
			require.NotContains(t, out, "Branch:", "an unreported setting is unknown, not off")
		})
	}
}

// A server that predates the setting would reject deleteBranch as an unknown
// field, after the readiness report had promised the choice; one that reports
// it as null cannot say what the choice overrides.
func TestTrailMerge_DeleteBranchFlagsNeedServerSupport(t *testing.T) {
	for _, args := range [][]string{{"--delete-branch"}, {"--no-delete-branch"}, {"--delete-branch", "--dry-run"}} {
		for name, edits := range map[string][]func(map[string]any){
			"absent": nil,
			"null":   {withField("delete_branch_on_merge", nil)},
		} {
			t.Run(strings.Join(args, " ")+"/"+name, func(t *testing.T) {
				stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, edits...), mergeBody: `{"ok":true}`}
				out, err := runTrailMergeTest(t, stub, "et/acme/widget", args...)

				require.ErrorContains(t, err, "cannot merge trail #7: the server did not report the repo's delete-branch-on-merge setting")
				require.NotContains(t, out, "Branch:")
				require.Empty(t, stub.mergePosts())
			})
		}
	}
	t.Run("a blocked trail reports its blockers first", func(t *testing.T) {
		stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed)}
		_, err := runTrailMergeTest(t, stub, "et/acme/widget", "--delete-branch")

		require.ErrorContains(t, err, "trail #7 is not mergeable")
		require.Empty(t, stub.mergePosts())
	})
}

func TestTrailMerge_ForceBypassForbidden(t *testing.T) {
	stub := &trailMergeStub{
		t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed),
		mergeStatus: http.StatusForbidden,
		mergeBody:   `{"title":"Forbidden","status":403,"detail":"merge_gates_bypass_forbidden"}`,
	}
	_, err := runTrailMergeTest(t, stub, "et/acme/widget", "--force", "--yes")

	require.Error(t, err)
	require.Contains(t, err.Error(), "bypass policy (admins) does not allow you to bypass")
	require.NotContains(t, err.Error(), "entire login", "a bypass denial is not an auth failure")
	require.Len(t, stub.mergePosts(), 1)
}

func TestTrailMerge_DryRunMakesNoPost(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edits   []func(map[string]any)
		args    []string
		wantErr bool
		wantOut string
	}{
		{name: "mergeable", wantOut: "Trail #7 is mergeable (dry run; no merge performed)."},
		{name: "blocked", edits: []func(map[string]any){blocked, baseChecksRed}, wantErr: true, wantOut: "trunk is red"},
		{name: "blocked with force", edits: []func(map[string]any){blocked, baseChecksRed}, args: []string{"--force"}, wantOut: "--force would bypass 1 blocking gate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, tc.edits...)}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", append([]string{"--dry-run"}, tc.args...)...)

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Contains(t, out, tc.wantOut)
			require.Empty(t, stub.mergePosts(), "--dry-run must not POST")
		})
	}
}

var (
	conflicting  = withField("conflict_status", "conflicting")
	policyNobody = withField("bypass_policy", "nobody")
	noHead       = withField("head_sha", nil)
	checksWait   = withGate(map[string]any{"gate_type": "eval", "gate_key": "eval", "blocking": true, "status": "pending", "state": "running", "rationale": nil})
)

func TestTrailMerge_ConflictRefusesBeforeForceOrDryRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edits []func(map[string]any)
		args  []string
	}{
		{name: "conflict", edits: []func(map[string]any){blocked, conflicting}},
		{name: "conflict with force", edits: []func(map[string]any){blocked, conflicting}, args: []string{"--force"}},
		{name: "conflict with dry-run force", edits: []func(map[string]any){blocked, conflicting}, args: []string{"--dry-run", "--force"}},
		{name: "conflict and failing gate", edits: []func(map[string]any){blocked, conflicting, baseChecksRed}},
		{name: "conflict and failing gate with force", edits: []func(map[string]any){blocked, conflicting, baseChecksRed}, args: []string{"--force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, tc.edits...), mergeBody: `{"ok":true}`}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", tc.args...)

			require.Error(t, err)
			require.Contains(t, err.Error(), "trail #7 conflicts with its base branch trunk")
			require.Contains(t, err.Error(), "--force cannot bypass")
			require.NotContains(t, err.Error(), "merge 7 --force'", "no --force hint")
			require.NotContains(t, out, "would bypass")
			require.Empty(t, stub.mergePosts(), "a conflicting trail must never POST a merge")
		})
	}
}

func TestTrailMerge_PendingGatesSayPending(t *testing.T) {
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, checksWait)}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.Error(t, err)
	require.Contains(t, out, "eval: pending")
	require.Contains(t, err.Error(), "trail #7 is not mergeable yet: 1 blocking gate pending")
	require.NotContains(t, err.Error(), "failing")
	require.Contains(t, err.Error(), "wait for")
}

func TestTrailMerge_PolicyNobodySuppressesForce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "hint", wantErr: "bypass policy (nobody) does not allow bypassing gates"},
		{name: "dry-run force", args: []string{"--dry-run", "--force"}, wantErr: "cannot merge trail #7 with --force: this repo's bypass policy (nobody)"},
		{name: "force", args: []string{"--force"}, wantErr: "cannot merge trail #7 with --force: this repo's bypass policy (nobody)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed, policyNobody)}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", tc.args...)

			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
			require.NotContains(t, err.Error(), "merge 7 --force'", "no --force hint")
			require.NotContains(t, out, "would bypass")
			require.Empty(t, stub.mergePosts())
		})
	}
}

// The detail's merge_with_bypass action is the caller's eligibility: an
// ineligible caller is refused before any prompt or POST, --dry-run --force
// fails so it can gate CI, and no --force hint is offered.
func TestTrailMerge_CallerBypassEligibility(t *testing.T) {
	forbidden := `{"state":"unavailable","reason":"merge_gates_bypass_forbidden"}`
	for _, tc := range []struct {
		name      string
		action    string
		noActions bool
		args      []string
		wantErr   string
		wantOut   string
	}{
		{name: "forbidden hint", action: forbidden, wantErr: "hint: this repo's bypass policy (admins) does not allow you to bypass gates"},
		{name: "forbidden force", action: forbidden, args: []string{"--force"}, wantErr: "cannot merge trail #7 with --force: this repo's bypass policy (admins) does not allow you to bypass gates"},
		{name: "forbidden dry-run force", action: forbidden, args: []string{"--dry-run", "--force"}, wantErr: "does not allow you to bypass gates"},
		{name: "other unavailable reason", action: `{"state":"unavailable","reason":"mergeability_unavailable"}`, args: []string{"--force"}, wantErr: "bypassing gates is not available for this trail (mergeability_unavailable)"},
		{name: "enabled dry-run force", args: []string{"--dry-run", "--force"}, wantOut: "--force would bypass 1 blocking gate (dry run"},
		{name: "no actions falls back to policy", noActions: true, args: []string{"--dry-run", "--force"}, wantOut: "subject to the repo's bypass policy (admins)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed),
				bypassAction: tc.action, noActions: tc.noActions, canPrompt: true, confirm: true, mergeBody: `{"ok":true}`,
			}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", tc.args...)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.NotContains(t, err.Error(), "merge 7 --force'", "no --force hint for an ineligible caller")
			} else {
				require.NoError(t, err)
				require.Contains(t, out, tc.wantOut)
			}
			require.Empty(t, stub.prompts)
			require.Empty(t, stub.mergePosts())
		})
	}
}

func TestTrailMerge_MergeForbiddenIsNotALoginProblem(t *testing.T) {
	for _, tc := range []struct {
		status  int
		want    string
		notWant string
	}{
		{status: http.StatusForbidden, want: "you may not have permission to merge trails in this repo", notWant: "entire login"},
		{status: http.StatusUnauthorized, want: "run 'entire login' to re-authenticate"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), mergeStatus: tc.status, mergeBody: `{"status":` + strconv.Itoa(tc.status) + `,"detail":"denied"}`}
			_, err := runTrailMergeTest(t, stub, "et/acme/widget")

			require.ErrorContains(t, err, tc.want)
			if tc.notWant != "" {
				require.NotContains(t, err.Error(), tc.notWant)
			}
		})
	}
}

func TestTrailMerge_ForceRefusesUnpinnedHead(t *testing.T) {
	for _, args := range [][]string{{"--force"}, {"--dry-run", "--force"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed, noHead)}
			_, err := runTrailMergeTest(t, stub, "et/acme/widget", args...)

			require.Error(t, err)
			require.Contains(t, err.Error(), "head commit")
			require.Empty(t, stub.mergePosts(), "a bypass must be pinned to a head sha")
		})
	}
}

func TestTrailMerge_ServerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		edits   []func(map[string]any)
		want    string
		notWant string
	}{
		{name: "head mismatch", status: http.StatusConflict, body: `{"status":409,"detail":"merge_head_mismatch: expected a, have b"}`, want: "trail #7 changed while it was being merged (merge_head_mismatch: expected a, have b)"},
		{name: "in progress", status: http.StatusConflict, body: `{"status":409,"detail":"merge_in_progress"}`, want: "trail #7 is already being merged"},
		{name: "gates failed at merge", status: http.StatusUnprocessableEntity, body: `{"status":422,"detail":"merge_gates_failed"}`, want: "or rerun 'entire trail merge 7 --force' to bypass"},
		{name: "gates failed at merge, policy nobody", status: http.StatusUnprocessableEntity, body: `{"status":422,"detail":"merge_gates_failed"}`, edits: []func(map[string]any){policyNobody}, want: "blocking gate failed", notWant: "--force"},
		{name: "gates pending at merge, policy nobody", status: http.StatusUnprocessableEntity, body: `{"status":422,"detail":"merge_gates_pending"}`, edits: []func(map[string]any){policyNobody}, want: "still pending", notWant: "--force"},
		{name: "control characters in code", status: http.StatusConflict, body: `{"status":409,"detail":"merge_head_mismatch: \u001b[31mred"}`, want: "merge_head_mismatch: red)", notWant: "\x1b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, tc.edits...), mergeStatus: tc.status, mergeBody: tc.body}
			_, err := runTrailMergeTest(t, stub, "et/acme/widget")

			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
			if tc.notWant != "" {
				require.NotContains(t, err.Error(), tc.notWant)
			}
			require.Len(t, stub.mergePosts(), 1)
		})
	}
}

func TestTrailMerge_SanitizesServerStrings(t *testing.T) {
	stub := &trailMergeStub{
		t: t, lookupBase: trailMergeLookupBase,
		trailJSON:    `{"id":"trail-example","number":7,"status":"open","branch":"feat\u001b[2Jure","base":"tr\u0007unk","title":"Example"}`,
		mergeability: trailMergeability(t, withField("gates", []any{map[string]any{"gate_type": "checks", "gate_key": "checks", "blocking": true, "status": "pass\u001bed"}})),
		mergeBody:    `{"ok":true,"mergeCommitSha":"abc\u001b]0;pwned\u0007"}`,
	}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.NoError(t, err)
	require.NotContains(t, out, "\x1b")
	require.NotContains(t, out, "\x07")
	require.Contains(t, out, "Merged trail #7 into trunk")
}

func TestTrailMerge_EmptyMergeCommitIsNeutral(t *testing.T) {
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), mergeBody: `{"ok":true,"mergeCommitSha":""}`}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.NoError(t, err)
	require.Contains(t, out, "Merged trail #7 into trunk (no merge commit)")
	require.NotContains(t, out, "fast-forward")
}

func TestTrailMerge_Selectors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "positional number", args: []string{"merge", "7", "--repo", "et/acme/widget"}},
		{name: "branch flag", args: []string{"merge", "--branch", "feature/example", "--repo", "et/acme/widget"}},
		{name: "selector and branch", args: []string{"merge", "7", "--branch", "feature/example", "--repo", "et/acme/widget"}, wantErr: "pass a trail selector or --branch, not both"},
		{name: "repo without target", args: []string{"merge", "--repo", "et/acme/widget"}, wantErr: "--repo requires an explicit target"},
		{name: "too many args", args: []string{"merge", "7", "8", "--repo", "et/acme/widget"}, wantErr: "accepts at most 1 arg"},
		{name: "trail flag is gone", args: []string{"merge", "--trail", "7", "--repo", "et/acme/widget"}, wantErr: "unknown flag: --trail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`}
			out, err := runTrailMergeTestArgs(t, stub, tc.args...)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, stub.mergePosts())
				return
			}
			require.NoError(t, err)
			require.Contains(t, out, "Merged trail #7 into trunk (merge-example)")
			require.Len(t, stub.mergePosts(), 1)
		})
	}
}

func TestTrailMerge_JSON(t *testing.T) {
	t.Run("merged", func(t *testing.T) {
		stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, withField("delete_branch_on_merge", true)), mergeBody: `{"ok":true,"mergeCommitSha":"merge-example","branchDeleted":true}`}
		out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--json")

		require.NoError(t, err)
		require.JSONEq(t, `{"number":7,"branch":"feature/example","base":"trunk","headSha":"head-example",
			"mergeable":true,"conflictStatus":"clean","bypassPolicy":"admins","deleteBranchOnMerge":true,"blockers":[],
			"dryRun":false,"merged":true,"bypassed":false,"wouldBypass":false,"mergeCommitSha":"merge-example","branchDeleted":true}`, out)
	})
	t.Run("blocked dry run", func(t *testing.T) {
		stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed)}
		out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--json", "--dry-run")

		require.Error(t, err, "a blocked trail still exits non-zero with --json")
		require.JSONEq(t, `{"number":7,"branch":"feature/example","base":"trunk","headSha":"head-example",
			"mergeable":false,"conflictStatus":"clean","bypassPolicy":"admins",
			"blockers":[{"gateKey":"base_checks","gateType":"base_checks","status":"failed",
				"rationale":"trunk is red: acme/entire-api build #1234 failed","url":"https://ci.example.com/acme/entire-api/builds/1234"}],
			"dryRun":true,"merged":false,"bypassed":false,"wouldBypass":false}`, out)
		require.Empty(t, stub.mergePosts())
	})
	t.Run("kept branch carries the reason", func(t *testing.T) {
		stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, withField("delete_branch_on_merge", false)),
			mergeBody: `{"ok":true,"mergeCommitSha":"merge-example","branchDeleted":false,"branchKeptReason":"disabled"}`}
		out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--json")

		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.Equal(t, false, got["deleteBranchOnMerge"], "an explicit false is reported")
		require.Equal(t, false, got["branchDeleted"])
		require.Equal(t, "disabled", got["branchKeptReason"])
	})
	t.Run("github trail omits the repo setting", func(t *testing.T) {
		// The server reports null for a GitHub-backed repo, where GitHub decides.
		stub := &trailMergeStub{t: t, lookupBase: "/api/v1/repos/repo_example/changes", mergeability: trailMergeability(t, withField("delete_branch_on_merge", nil)),
			mergeBody: `{"ok":true,"mergeCommitSha":"merge-example","branchDeleted":false}`}
		out, err := runTrailMergeTest(t, stub, "gh/acme/widget", "--json")

		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.NotContains(t, got, "deleteBranchOnMerge")
		require.NotContains(t, got, "branchKeptReason")
		require.NotContains(t, got, "branchDeleted", "GitHub may have deleted it; false would claim otherwise")
	})
	t.Run("dry run force reports wouldBypass", func(t *testing.T) {
		stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed)}
		out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--json", "--dry-run", "--force")

		require.NoError(t, err)
		var got trailMergeResultJSON
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.True(t, got.WouldBypass)
		require.False(t, got.Merged)
		require.Empty(t, stub.mergePosts())
	})
	t.Run("blocked without gates carries reasons", func(t *testing.T) {
		stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked,
			withField("gates", []any{}), withField("behind_by", 2))}
		out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--json", "--dry-run")

		require.Error(t, err)
		var got trailMergeResultJSON
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.Empty(t, got.Blockers)
		require.Equal(t, []string{"branch is 2 commits behind its base"}, got.Reasons)
	})
}

func TestTrailMerge_ConfirmsBeforeBypass(t *testing.T) {
	for _, tc := range []struct {
		name       string
		canPrompt  bool
		confirm    bool
		args       []string
		wantPrompt bool
		wantPost   bool
		wantErr    string
		wantOut    string
	}{
		{name: "confirmed", canPrompt: true, confirm: true, wantPrompt: true, wantPost: true, wantOut: "bypassing 1 blocking gate"},
		{name: "declined", canPrompt: true, confirm: false, wantPrompt: true, wantOut: "Trail merge cancelled."},
		{name: "yes skips the prompt", canPrompt: true, args: []string{"--yes"}, wantPost: true},
		{name: "non-interactive without yes", canPrompt: false, wantErr: "refusing to bypass 1 blocking gate on trail #7 without confirmation; pass --yes"},
		{name: "json never prompts", canPrompt: true, confirm: true, args: []string{"--json"}, wantErr: "pass --yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed),
				mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`, canPrompt: tc.canPrompt, confirm: tc.confirm,
			}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", append([]string{"--force"}, tc.args...)...)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.wantPrompt {
				require.Len(t, stub.prompts, 1)
				require.Contains(t, stub.prompts[0], "Bypass 1 blocking gate and merge trail #7 into trunk?")
				require.Contains(t, stub.prompts[0], "base_checks: trunk is red", "the prompt lists the gates being bypassed")
			} else {
				require.Empty(t, stub.prompts)
			}
			if tc.wantPost {
				require.Len(t, stub.mergePosts(), 1)
			} else {
				require.Empty(t, stub.mergePosts())
			}
			require.Contains(t, out, tc.wantOut)
		})
	}
}

// Gates can change while the prompt is open without the head moving; the
// bypass must not cover a gate the user never saw.
func TestTrailMerge_BypassRechecksAfterConfirmation(t *testing.T) {
	approvalsFailed := withGate(map[string]any{"gate_type": "approvals", "gate_key": "approvals", "blocking": true, "status": "failed", "state": "evaluated", "rationale": "approval revoked"})
	for _, tc := range []struct {
		name     string
		recheck  string
		wantPost bool
	}{
		{name: "unchanged merges", recheck: trailMergeability(t, blocked, baseChecksRed), wantPost: true},
		{name: "new failing gate refuses", recheck: trailMergeability(t, blocked, baseChecksRed, approvalsFailed)},
		{name: "new head refuses", recheck: trailMergeability(t, blocked, baseChecksRed, withField("head_sha", "head-newer"))},
		{name: "now mergeable refuses", recheck: trailMergeability(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed), recheck: tc.recheck,
				mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`, canPrompt: true, confirm: true,
			}
			_, err := runTrailMergeTest(t, stub, "et/acme/widget", "--force")

			require.Len(t, stub.prompts, 1)
			if tc.wantPost {
				require.NoError(t, err)
				require.Len(t, stub.mergePosts(), 1)
				return
			}
			require.ErrorContains(t, err, "changed while you were confirming the bypass; nothing was merged")
			require.Empty(t, stub.mergePosts())
		})
	}
}

func TestTrailMerge_MergeableForceDoesNotPrompt(t *testing.T) {
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`, canPrompt: true}
	_, err := runTrailMergeTest(t, stub, "et/acme/widget", "--force")

	require.NoError(t, err)
	require.Empty(t, stub.prompts, "nothing is bypassed, so nothing to confirm")
	require.JSONEq(t, `{"expectedHeadSha":"`+trailMergeTestHead+`"}`, stub.mergePosts()[0])
}

// A cancelled context is an interruption, not a decline: it must come back as
// an error wrapping context.Canceled so main.go re-raises the signal, rather
// than (false, nil), which exits 0 as if the user had said no.
func TestConfirmTrailMergeBypassCancelledContextIsAnError(t *testing.T) {
	previous := trailMergeBypassPrompt
	t.Cleanup(func() { trailMergeBypassPrompt = previous })
	trailMergeBypassPrompt = func(context.Context, io.Writer, string) (bool, error) {
		t.Fatal("the prompt must not open on a cancelled context")
		return false, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	rationale := "main is red: acme/app build #1 failed"
	gates := []api.TrailGate{{GateType: "base_checks", Status: "failed", Rationale: &rationale}}

	ok, err := confirmTrailMergeBypass(ctx, &out, io.Discard, &api.TrailResource{Number: 7, Base: "main"}, legacyTrailChangeRef(7), gates, "", false, true)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, ok)
	require.NotContains(t, out.String(), "Trail merge cancelled.", "an interruption is not reported as a decline")
}

// Trail #7 on top of #5 and #6.
const trailMergeTestStack = `{"position":3,"size":3,"base":"main","pull_requests":[{"trail_number":5},{"trail_number":6},{"trail_number":7,"current":true}]}`

func TestTrailMerge_StackMergesTheTrailsBeneath(t *testing.T) {
	stub := &trailMergeStub{
		t: t, stack: trailMergeTestStack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t),
		mergeBody: `{"ok":true,"mergeCommitSha":"merge-example","mergedTrails":[5,6,7],"mergedBase":"main"}`,
	}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.NoError(t, err)
	posts := stub.mergePosts()
	require.Len(t, posts, 1)
	require.JSONEq(t, `{"expectedHeadSha":"`+trailMergeTestHead+`"}`, posts[0])
	require.Contains(t, out, "Stack:      also merges #5, #6 beneath it, all into main")
	require.Contains(t, out, "Merged trail #7 and the 2 beneath it in the stack (#5, #6) into main (merge-example)")
}

func TestTrailMerge_StackWithNothingBeneathReadsAsAPlainMerge(t *testing.T) {
	stub := &trailMergeStub{
		t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t),
		mergeBody: `{"ok":true,"mergeCommitSha":"merge-example","mergedBase":"release"}`,
	}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.NoError(t, err)
	require.Contains(t, out, "Merged trail #7 into release (merge-example)")
}

func TestTrailMerge_StackRefusalNamesTheTrailBeneath(t *testing.T) {
	stub := &trailMergeStub{
		t: t, stack: trailMergeTestStack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t),
		mergeStatus: http.StatusUnprocessableEntity,
		mergeBody:   `{"error":"The Trail's merge gates are failing; resolve them before merging","code":"merge_gates_failed","detail":"a gate of the trail under this one is red","blocking_trail":5}`,
	}
	_, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.ErrorContains(t, err, "cannot merge trail #7 with its stack: trail #5 beneath it blocks the merge: a gate of the trail under this one is red")
	require.NotContains(t, err.Error(), "--dry-run", "a dry run reads this trail's gates, not the one beneath")
}

// GitHub decides what a stacked merge takes, so the CLI reads no stack there.
func TestTrailMerge_GitHubTrailReadsNoStack(t *testing.T) {
	stub := &trailMergeStub{t: t, lookupBase: "/api/v1/repos/repo_example/changes", mergeability: trailMergeability(t), mergeBody: `{"ok":true}`}
	_, err := runTrailMergeTest(t, stub, "gh/acme/widget")

	require.NoError(t, err)
	require.Len(t, stub.mergePosts(), 1)
	require.Zero(t, stub.stackReads)
}

// Not parallel: runTrailMergeTest replaces client constructors and prompt seams.
func TestTrailMerge_StackJSONReportsMergedMembersAndDestination(t *testing.T) {
	for _, members := range []string{`[5,6,7]`, `[]`} {
		t.Run(members, func(t *testing.T) {
			stub := &trailMergeStub{t: t, stack: trailMergeTestStack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t),
				mergeBody: `{"ok":true,"mergedTrails":` + members + `,"mergedBase":"release"}`}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--json")
			require.NoError(t, err)
			var result trailMergeResultJSON
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			var want []int
			require.NoError(t, json.Unmarshal([]byte(members), &want))
			require.Equal(t, want, append([]int{}, result.MergedTrails...))
			require.Equal(t, "release", result.MergedBase)
			require.True(t, result.Merged)
			require.Len(t, stub.mergePosts(), 1)
			require.JSONEq(t, `{"expectedHeadSha":"`+trailMergeTestHead+`"}`, stub.mergePosts()[0])
		})
	}
}

// Not parallel: runTrailMergeTest replaces process-global client constructors.
func TestTrailMerge_StackRefusalPreservesRecoveryHints(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   string
	}{
		{"login", http.StatusUnauthorized, "unauthenticated", "entire login"},
		{"permission", http.StatusForbidden, "merge_forbidden", "permission to merge"},
		{"bypass", http.StatusForbidden, trailMergeOverrideDenied, "does not allow you to bypass"},
		{"head", http.StatusConflict, "merge_head_mismatch", "merge 7' to merge the new head"},
		{"reserved", http.StatusConflict, "merge_in_progress", "already being merged"},
		{"failed gates", http.StatusUnprocessableEntity, "merge_gates_failed", "merge 7 --force"},
		{"pending gates", http.StatusUnprocessableEntity, "merge_gates_pending", "wait for it to finish"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"error": "Merge refused", "code": tc.code, "detail": "The selected trail cannot be merged"})
			require.NoError(t, err)
			stub := &trailMergeStub{t: t, stack: trailMergeTestStack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), mergeStatus: tc.status, mergeBody: string(body)}
			_, err = runTrailMergeTest(t, stub, "et/acme/widget")
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "with its stack")
		})
	}
}

// The CLI reads the blocking trail from its field, never from the detail's
// wording. Not parallel: runTrailMergeTest replaces client constructors.
func TestTrailMerge_StackRefusalIgnoresDetailWording(t *testing.T) {
	stub := &trailMergeStub{
		t: t, stack: trailMergeTestStack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t),
		mergeStatus: http.StatusUnprocessableEntity,
		mergeBody:   `{"error":"gates failing","code":"merge_gates_failed","detail":"trail #5 below this one in the stack blocks the merge"}`,
	}
	_, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.ErrorContains(t, err, "entire trail merge 7 --dry-run")
	require.NotContains(t, err.Error(), "with its stack")
}

// A trail at the bottom of its stack takes nothing with it, so the report has
// no Stack line. Not parallel: replaces client constructors.
func TestTrailMerge_BottomOfStackPrintsNoStackLine(t *testing.T) {
	stub := &trailMergeStub{
		t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), mergeBody: `{"ok":true}`,
		stack: `{"position":1,"size":2,"base":"main","pull_requests":[{"trail_number":7,"current":true},{"trail_number":8}]}`,
	}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget")

	require.NoError(t, err)
	require.NotContains(t, out, "Stack:")
	require.JSONEq(t, `{"expectedHeadSha":"`+trailMergeTestHead+`"}`, stub.mergePosts()[0])
}

// The server merges the trails beneath whatever the CLI could read, so an
// unreadable stack is said, not hidden. Not parallel: replaces client constructors.
func TestTrailMerge_UnreadableStackIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		stack       string
		unavailable bool
	}{
		"no current member":         {stack: `{"position":2,"size":2,"pull_requests":[{"trail_number":6}]}`},
		"a failed lookup":           {unavailable: true},
		"a member with no trail":    {stack: `{"position":2,"size":2,"pull_requests":[{"pr_number":41},{"trail_number":7,"current":true}]}`},
		"a member that cannot read": {stack: `{"position":2,"size":2,"pull_requests":["?",{"trail_number":7,"current":true}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), mergeBody: `{"ok":true}`, stack: tc.stack, stackUnavailable: tc.unavailable}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget")

			require.NoError(t, err)
			require.Contains(t, out, "Stack:      could not be read; any trails beneath this one merge too")
			require.JSONEq(t, `{"expectedHeadSha":"`+trailMergeTestHead+`"}`, stub.mergePosts()[0])
		})
	}
}

func TestTrailMergeRef_MembersUseTheRefsNumbering(t *testing.T) {
	t.Parallel()
	require.Equal(t, "#5, #6", legacyTrailChangeRef(7).members([]int{5, 6}))
	require.Equal(t, "widget/5, widget/6", projectTrailChangeRef("widget", 7, 42, "et/acme").members([]int{5, 6}))
}

// An interrupt during the stack read stops the command; it is not reported as
// an unreadable stack.
func TestMergeResolvedTrail_InterruptDuringStackReadStops(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	stub := &trailMergeStub{t: t, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t), onStack: cancel}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	found := &api.TrailResource{Number: 7, Branch: "feature/example", Base: "trunk"}

	err := mergeResolvedTrail(ctx, io.Discard, io.Discard, api.NewClientWithBaseURL("token", srv.URL), trailMergeTestRepoID,
		found, legacyTrailChangeRef(7), trailMergeOptions{DryRun: true, ReadStack: true})

	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, stub.mergePosts())
}

// A GitHub-backed merge sweeps the pull requests beneath without being asked,
// so a refusal one of them caused names it too. Not parallel: replaces client
// constructors.
func TestTrailMerge_GitHubRefusalNamesTheTrailBeneath(t *testing.T) {
	stub := &trailMergeStub{
		t: t, lookupBase: "/api/v1/repos/repo_example/changes", mergeability: trailMergeability(t),
		mergeStatus: http.StatusUnprocessableEntity,
		mergeBody:   `{"error":"gates failing","code":"merge_gates_failed","detail":"its checks are red","blocking_trail":5}`,
	}
	_, err := runTrailMergeTest(t, stub, "gh/acme/widget")

	require.ErrorContains(t, err, "trail #5 beneath it blocks the merge: its checks are red")
	require.NotContains(t, err.Error(), "--force", "bypassing this trail's gates cannot clear the one beneath")
}

func TestTrailMerge_BypassConfirmsTheStackAndRechecksIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		after   string
		wantErr string
	}{
		{name: "unchanged stack merges", after: trailMergeTestStack},
		{
			name:    "changed stack refuses",
			after:   `{"position":2,"size":2,"base":"main","pull_requests":[{"trail_number":6},{"trail_number":7,"current":true}]}`,
			wantErr: "the stack of trail #7 changed while you were confirming the bypass; nothing was merged",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, stack: trailMergeTestStack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed),
				mergeBody: `{"ok":true,"mergeCommitSha":"merge-example"}`, canPrompt: true, confirm: true,
			}
			stub.onStack = func() {
				stub.mu.Lock()
				defer stub.mu.Unlock()
				if len(stub.prompts) > 0 {
					stub.stack = tc.after
				}
			}
			_, err := runTrailMergeTest(t, stub, "et/acme/widget", "--force")

			require.Len(t, stub.prompts, 1)
			require.Contains(t, stub.prompts[0], "Bypass 1 blocking gate and merge trail #7?\nStack: also merges #5, #6 beneath it, all into main")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, stub.mergePosts())
				return
			}
			require.NoError(t, err)
			require.Len(t, stub.mergePosts(), 1)
		})
	}
}

func TestTrailMerge_DryRunChecksTheTrailsBeneath(t *testing.T) {
	changes := "/api/v1/repos/" + trailMergeTestRepoID + "/changes/"
	for _, tc := range []struct {
		name    string
		stack   string
		six     string
		wantErr string
	}{
		{name: "all mergeable passes", stack: trailMergeTestStack, six: trailMergeability(t)},
		{
			name: "a blocked trail beneath fails", stack: trailMergeTestStack, six: trailMergeability(t, blocked, baseChecksRed),
			wantErr: "cannot merge trail #7 with its stack: trail #6 beneath it blocks the merge: base_checks: trunk is red",
		},
		{
			name: "a blocked trail beneath with no gate names no other trail", stack: trailMergeTestStack, six: trailMergeability(t, blocked),
			wantErr: "trail #6 beneath it blocks the merge: a blocking gate failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &trailMergeStub{
				t: t, stack: tc.stack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t),
				beneath: map[string]string{changes + "5": trailMergeability(t), changes + "6": tc.six},
			}
			out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--dry-run")

			require.Empty(t, stub.mergePosts())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.NotContains(t, err.Error(), "entire trail show 7")
				require.NotContains(t, out, "is mergeable")

				jsonOut, err := runTrailMergeTest(t, stub, "et/acme/widget", "--dry-run", "--json")
				require.Error(t, err)
				var got struct {
					Mergeable bool     `json:"mergeable"`
					Reasons   []string `json:"reasons"`
				}
				require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
				require.False(t, got.Mergeable)
				require.Len(t, got.Reasons, 1)
				require.Contains(t, got.Reasons[0], tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Contains(t, out, "Trail #7 is mergeable (dry run; no merge performed).")
		})
	}
}

func TestTrailMerge_DryRunFailsWhenTheStackIsUnreadable(t *testing.T) {
	stub := &trailMergeStub{t: t, stack: `{"position":1}`, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t)}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--dry-run")

	require.ErrorContains(t, err, "cannot tell whether trail #7 can be merged: its stack could not be read")
	require.NotContains(t, out, "is mergeable")
}

func TestTrailMerge_DryRunReportsThisTrailsBlockersBeforeTheStack(t *testing.T) {
	changes := "/api/v1/repos/" + trailMergeTestRepoID + "/changes/"
	stub := &trailMergeStub{
		t: t, stack: trailMergeTestStack, lookupBase: trailMergeLookupBase, mergeability: trailMergeability(t, blocked, baseChecksRed),
		beneath: map[string]string{changes + "5": trailMergeability(t), changes + "6": trailMergeability(t, blocked)},
	}
	out, err := runTrailMergeTest(t, stub, "et/acme/widget", "--dry-run")

	require.ErrorContains(t, err, "trail #7 is not mergeable")
	require.Contains(t, out, "base_checks: trunk is red")
}
