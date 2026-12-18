package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readTrailChange runs a read subcommand on change widget/7 of project trail
// 42 and serves body for GET <repo-ID route>/<suffix>, recording the query.
func readTrailChange(t *testing.T, suffix string, body any, args ...string) (query, stdout string, err error) {
	t.Helper()
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		if !serveWorkingProjectRead(t, w, r) {
			t.Errorf("unexpected project request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	setupWorkingRepoClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/repo-id/changes/7/"+suffix {
			query = r.URL.RawQuery
			assert.NoError(t, json.NewEncoder(w).Encode(body))
			return
		}
		t.Errorf("unexpected repository request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	cmd := newTrailCmdForMode(true)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs(append([]string{suffix, "42", "--repo", "gh/acme/widget"}, args...))
	err = cmd.Execute()
	return query, out.String(), err
}

const trailTimelineTestBody = `{"items":[
	{"id":"r","kind":"review_posted","actor":{"actorId":"agent:trail-review","login":null},"occurredAt":"2026-10-29T15:45:59Z","findingCount":2,"commentId":"c1"},
	{"id":"f","kind":"finding_resolved","actor":{"login":"alice"},"occurredAt":"2026-10-29T15:44:48Z","commentId":"finding-one"},
	{"id":"a","kind":"approval","actor":{"login":"bob"},"occurredAt":"2026-10-29T15:44:30Z","approvalStatus":"approved"},
	{"id":"c","kind":"commit","actor":{"login":"alice"},"occurredAt":"2026-10-29T15:44:25Z","title":"Add keys","commitSha":"4a028793e32beed4","additions":10,"deletions":2,"agents":["Claude Code"]},
	{"id":"t","kind":"trail_created","actor":{"login":"alice"},"occurredAt":"2026-10-29T12:37:44Z"},
	{"id":"n","kind":"some_future_kind","occurredAt":"2026-10-29T12:00:00Z","newField":true}
],"commitCount":1,"incomplete":true,"nextPageToken":"next-page"}`

func TestTrailTimeline_RendersEachKindAndPages(t *testing.T) {
	// Serial: replaces global clients.
	query, out, err := readTrailChange(t, "timeline", json.RawMessage(trailTimelineTestBody), "--limit", "6", "--page-token", "prev")
	require.NoError(t, err)
	assert.Equal(t, "pageSize=6&pageToken=prev", query)
	for _, want := range []string{
		"2026-10-29T15:45:59Z  review_posted       agent:trail-review  2 finding(s)\n",
		"finding_resolved    alice             finding finding-one\n",
		"approval            bob               approved\n",
		"commit              alice             4a028793 Add keys +10/-2 (Claude Code)\n",
		"trail_created       alice\n",
		"some_future_kind    -\n",
		"(incomplete: some activity could not be loaded)\n",
		"Next page: --page-token next-page\n",
	} {
		assert.Contains(t, out, want)
	}
}

func TestTrailTimeline_NamesTheApproverOfADismissedApproval(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := readTrailChange(t, "timeline", json.RawMessage(`{"items":[
		{"id":"trail-event-2","kind":"trail_approval_dismissed","actor":{"login":"alice"},"occurredAt":"2026-10-29T16:00:00Z","approver":{"login":"bob"},"headSha":"4a028793e32beed4"},
		{"id":"trail-event-3","kind":"trail_approval_dismissed","actor":{"label":"deploy-bot"},"occurredAt":"2026-10-29T15:30:00Z","approver":{"label":"review-bot","actorId":"sa-1"}},
		{"id":"trail-event-1","kind":"trail_approval_dismissed","occurredAt":"2026-10-29T15:00:00Z"}
	]}`))
	require.NoError(t, err)
	assert.Contains(t, out, "2026-10-29T16:00:00Z  trail_approval_dismissed  alice             approval by bob dismissed as stale\n")
	assert.Contains(t, out, "2026-10-29T15:30:00Z  trail_approval_dismissed  deploy-bot        approval by review-bot dismissed as stale\n")
	assert.Contains(t, out, "2026-10-29T15:00:00Z  trail_approval_dismissed  -                 approval dismissed as stale\n")
}

func TestTrailTimeline_JSONPassesItemsThrough(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := readTrailChange(t, "timeline", json.RawMessage(trailTimelineTestBody), "--json")
	require.NoError(t, err)
	var got struct {
		Items         []map[string]any `json:"items"`
		NextPageToken string           `json:"nextPageToken"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	require.Len(t, got.Items, 6)
	assert.Equal(t, true, got.Items[5]["newField"], "unknown fields survive")
	assert.Equal(t, "next-page", got.NextPageToken)

	// The whole response passes through, top-level fields the CLI does not
	// model included.
	_, out, err = readTrailChange(t, "timeline", json.RawMessage(`{"items":[],"incomplete":false,"cursorExpiresAt":"later"}`), "--json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"items":[],"incomplete":false,"cursorExpiresAt":"later"}`, out)
}

func TestTrailTimeline_RejectsAnOutOfRangeLimitBeforeAnyRequest(t *testing.T) {
	// Serial: replaces global clients.
	noRequest := func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
	setupProjectTrailTest(t, noRequest)
	setupWorkingRepoClient(t, noRequest)
	for _, limit := range []string{"0", strconv.Itoa(trailListServerMaxLimit + 1)} {
		cmd := newTrailCmdForMode(true)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetArgs([]string{"timeline", "42", "--repo", "gh/acme/widget", "--limit", limit})
		require.ErrorContains(t, cmd.Execute(), fmt.Sprintf("--limit must be between 1 and %d", trailListServerMaxLimit), "limit %s", limit)
	}
}

func TestTrailTimeline_EmptyPageStillReportsIncompletenessAndTheNextPage(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := readTrailChange(t, "timeline", json.RawMessage(`{"items":[],"commitCount":0,"incomplete":true,"nextPageToken":"next-page"}`))
	require.NoError(t, err)
	assert.Contains(t, out, "No activity on this page of trail #42")
	assert.Contains(t, out, "(incomplete: some activity could not be loaded)\n")
	assert.Contains(t, out, "Next page: --page-token next-page\n")
}

func TestTrailSessions_ListsSessions(t *testing.T) {
	// Serial: replaces global clients.
	body := json.RawMessage(`{"sessions":[{"sessionId":"session-1","displayName":"Keys","agent":"Claude Code","model":"claude-opus-5-5","startedAt":"2026-10-29T12:37:22.000Z","checkpointCount":2,"prompt":"secret prompt"}],"nextPage":"later"}`)
	_, out, err := readTrailChange(t, "sessions", body)
	require.NoError(t, err)
	assert.Regexp(t, `session-1\s+Claude Code\s+claude-opus-5-5\s+2026-10-29T12:37:22\.000Z\s+2\s+Keys`, out, "startedAt prints as the server sent it")
	assert.NotContains(t, out, "secret prompt", "the table does not print prompts")

	// --json prints the server's response object, like timeline and stack,
	// so top-level fields the CLI does not model survive.
	_, out, err = readTrailChange(t, "sessions", body, "--json")
	require.NoError(t, err)
	var got struct {
		Sessions []map[string]any `json:"sessions"`
		NextPage string           `json:"nextPage"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "session-1", got.Sessions[0]["sessionId"])
	assert.Equal(t, "later", got.NextPage)
}

func TestTrailStack_RendersTheStackOrItsAbsence(t *testing.T) {
	// Serial: replaces global clients.
	stack := json.RawMessage(`{"stack":{"position":2,"size":2,"base":"main","pull_requests":[
		{"pr_number":10,"status":"open"},
		{"pr_number":11,"trail_number":7,"title":"Add keys","status":"open","current":true}
	]}}`)
	_, out, err := readTrailChange(t, "stack", stack)
	require.NoError(t, err)
	assert.Contains(t, out, "Position 2 of 2 onto main:\n")
	assert.Regexp(t, `(?m)^  -\s+open\s+\(PR #10\)$`, out)
	assert.Regexp(t, `(?m)^> widget/7\s+open\s+Add keys \(PR #11\)$`, out)

	_, out, err = readTrailChange(t, "stack", json.RawMessage(`{"stack":null}`))
	require.NoError(t, err)
	assert.Contains(t, out, "is not in a stack")

	// A lookup the server could not make is a failure, not a trail in no stack.
	_, out, err = readTrailChange(t, "stack", json.RawMessage(`{"stack":null,"unavailable":true}`))
	require.ErrorContains(t, err, "could not be read; try again shortly")
	assert.NotContains(t, out, "is not in a stack")
}

func TestTrailStack_NativeMembersDoNotInventPullRequests(t *testing.T) {
	body := json.RawMessage(`{"stack":{"position":2,"size":2,"pull_requests":[
		{"pr_number":null,"trail_number":6,"title":"Base change","status":"open"},
		{"pr_number":null,"trail_number":7,"title":"Add keys","status":"open","current":true}
	]}}`)
	_, out, err := readTrailChange(t, "stack", body)
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^  widget/6 {13}open {7}Base change$`, out)
	assert.Regexp(t, `(?m)^> widget/7 {13}open {7}Add keys$`, out)
	assert.NotContains(t, out, "#0")
	assert.NotContains(t, out, "(PR #")

	_, out, err = readTrailChange(t, "stack", body, "--json")
	require.NoError(t, err)
	assert.JSONEq(t, string(body), out)
}

func TestTrailStack_JSONPassesTheServersResponseThrough(t *testing.T) {
	// Serial: replaces global clients.
	body := `{"stack":{"position":1,"size":2,"base":"main","newField":"kept","pull_requests":[{"pr_number":10,"trail_number":null,"title":"Base","status":"open","current":true,"author":"alice"}]}}`
	_, out, err := readTrailChange(t, "stack", json.RawMessage(body), "--json")
	require.NoError(t, err)
	assert.JSONEq(t, body, out)

	_, out, err = readTrailChange(t, "stack", json.RawMessage(`{"stack":null}`), "--json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"stack":null}`, out)
}

func TestTrailTimeline_AnUnreadableItemDoesNotHideTheRest(t *testing.T) {
	// Serial: replaces global clients.
	body := json.RawMessage(`{"items":[
		{"kind":"pr.opened","occurredAt":"2026-10-29T12:00:00.000Z","title":42},
		null,
		{"kind":"comment","occurredAt":"2026-10-29T13:00:00.000Z"}
	]}`)
	_, out, err := readTrailChange(t, "timeline", body)
	require.NoError(t, err)
	assert.Contains(t, out, "2026-10-29T12:00:00.000Z  pr.opened")
	assert.Contains(t, out, "(unreadable item; see --json)")
	assert.Contains(t, out, "2026-10-29T13:00:00.000Z  comment", "the next item still prints")
	assert.Equal(t, 2, strings.Count(out, trailUnreadableNote), "a null item is unreadable too")
}

func TestTrailSessions_AnUnreadableSessionDoesNotHideTheRest(t *testing.T) {
	// Serial: replaces global clients.
	body := json.RawMessage(`{"sessions":[
		{"sessionId":"session-1","checkpointCount":"two"},
		null,
		{"sessionId":"session-2","agent":"Codex","checkpointCount":1}
	]}`)
	_, out, err := readTrailChange(t, "sessions", body)
	require.NoError(t, err)
	assert.Regexp(t, `session-1\s+\(unreadable item; see --json\)`, out)
	assert.Regexp(t, `session-2\s+Codex\s+1`, out, "the next session still prints")
	assert.Equal(t, 2, strings.Count(out, trailUnreadableNote), "a null session is unreadable too")
}

func TestTrailStack_AnUnreadableFieldOrEntryDoesNotHideTheRest(t *testing.T) {
	// Serial: replaces global clients.
	body := json.RawMessage(`{"stack":{"position":"2","size":{"n":2},"pull_requests":[
		{"pr_number":"ten"},
		null,
		{"pr_number":11,"status":"open","current":true}
	]}}`)
	_, out, err := readTrailChange(t, "stack", body)
	require.NoError(t, err)
	assert.Contains(t, out, "Position 2 of ?:\n")
	assert.Contains(t, out, "  (unreadable item; see --json)\n")
	assert.Regexp(t, `(?m)^> -\s+open\s+\(PR #11\)$`, out, "the next entry still prints")
	assert.Equal(t, 2, strings.Count(out, trailUnreadableNote), "a null entry is unreadable too")
	assert.NotContains(t, out, "#0")
}
