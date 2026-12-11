package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/search"
	"github.com/spf13/cobra"
)

// trailRow builds a trail result through the wire format: parent Trail 42
// with one matched Change, as entire-search returns it.
func trailRow(t *testing.T) search.Result {
	t.Helper()
	raw := `{"type":"trail","data":{
	  "projectTrail":{"id":"01JTRAIL0000000000000000AA","number":42,"title":"Token refresh redesign","status":"closed","body":"long body","bodyTruncated":false},
	  "changes":[{"id":"01JCHANGE000000000000000BB","number":7,"title":"cli: refresh tokens early","htmlUrl":"https://entire.io/t/42/7",
	    "status":"open","branch":"alice/refresh","base":"main","headSha":"abc123","mergedAt":null,
	    "author":{"accountId":"acct1","login":"alice"},"org":"entireio","repo":"cli","provider":"github","repoId":"01JREPO",
	    "createdAt":"2026-11-30T10:00:00Z","filesTouched":["internal/auth/token.go"],"filesTouchedComplete":true,
	    "commitShas":["abc123"],"checkpointIds":["a1b2c3d4e5f6"],"linksComplete":true,
	    "matchedSections":[{"section":"discussion","snippet":"refresh at\n80% of lifetime","score":0.9}],
	    "searchMeta":{"matchType":"both","score":0.8,"tier":1}}],
	  "changesComplete":false},
	  "searchMeta":{"matchType":"both","score":0.8,"tier":1}}`
	var r search.Result
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("building trail row: %v", err)
	}
	return r
}

// TestWriteSearchCompactJSON_TrailHit is the ticket's done-when: a compact
// trail hit shows the parent title, Change number, status, matched section,
// and files touched, grouped under the parent Trail.
func TestWriteSearchCompactJSON_TrailHit(t *testing.T) {
	t.Parallel()
	resp := &search.Response{
		Results:  []search.Result{trailRow(t)},
		Total:    1,
		Counts:   &search.TypeCounts{Trails: iptr(1)},
		Grouping: "page",
	}
	var buf bytes.Buffer
	if err := writeSearchCompactJSON(&buf, resp, 0, 1); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Grouping string `json:"grouping"`
		Counts   struct {
			Trails *int `json:"trails"`
		} `json:"counts"`
		Results []struct {
			ID    string `json:"id"`
			Type  string `json:"type"`
			Title string `json:"title"`
			Repo  string `json:"repo"`
			Trail *struct {
				Number  int    `json:"number"`
				Title   string `json:"title"`
				Status  string `json:"status"`
				Changes []struct {
					Number          int    `json:"number"`
					Status          string `json:"status"`
					Repo            string `json:"repo"`
					URL             string `json:"url"`
					MatchedSections []struct {
						Section string `json:"section"`
						Snippet string `json:"snippet"`
					} `json:"matchedSections"`
					FilesTouched []string `json:"filesTouched"`
				} `json:"changes"`
			} `json:"trail"`
		} `json:"results"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("compact output is not JSON: %v\n%s", err, buf.String())
	}
	if out.Grouping != "page" || out.Counts.Trails == nil || *out.Counts.Trails != 1 {
		t.Errorf("grouping=%q counts.trails=%v, want page and 1", out.Grouping, out.Counts.Trails)
	}
	if len(out.Results) != 1 || out.Results[0].Trail == nil {
		t.Fatalf("want one trail hit with a trail object:\n%s", buf.String())
	}
	hit := out.Results[0]
	if hit.Type != "trail" || hit.ID != "01JTRAIL0000000000000000AA" || hit.Title != "Token refresh redesign" || hit.Repo != "entireio/cli" {
		t.Errorf("hit header = %+v", hit)
	}
	if hit.Trail.Number != 42 || hit.Trail.Title != "Token refresh redesign" || hit.Trail.Status != "closed" || len(hit.Trail.Changes) != 1 {
		t.Fatalf("parent = %+v", hit.Trail)
	}
	c := hit.Trail.Changes[0]
	if c.Number != 7 || c.Status != "open" || c.Repo != "entireio/cli" || c.URL != "https://entire.io/t/42/7" {
		t.Errorf("change = %+v", c)
	}
	if len(c.MatchedSections) != 1 || c.MatchedSections[0].Section != "discussion" || c.MatchedSections[0].Snippet != "refresh at 80% of lifetime" {
		t.Errorf("matched sections = %+v, want discussion with a one-line snippet", c.MatchedSections)
	}
	if len(c.FilesTouched) != 1 || c.FilesTouched[0] != "internal/auth/token.go" {
		t.Errorf("files touched = %v", c.FilesTouched)
	}
	if strings.Contains(buf.String(), "long body") {
		t.Errorf("compact output carries the parent body:\n%s", buf.String())
	}
}

func TestWriteSearchJSON_TrailHitKeepsGroupedShape(t *testing.T) {
	t.Parallel()
	resp := &search.Response{Results: []search.Result{trailRow(t)}, Total: 1, Grouping: "page"}
	var buf bytes.Buffer
	if err := writeSearchJSON(&buf, resp, 0, 1); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"grouping": "page"`,
		`"type": "trail"`,
		`"projectTrail": {`,
		`"intent": "long body"`,
		`"intentTruncated": false`,
		`"number": 42`,
		`"status": "closed"`,
		`"changesComplete": false`,
		`"commitShas": [`,
		`"checkpointIds": [`,
		`"section": "discussion"`,
		`"internal/auth/token.go"`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("--json output missing %s:\n%s", want, buf.String())
		}
	}
}

func TestMergeSemanticV4Responses_TrailsFacet(t *testing.T) {
	t.Parallel()
	page := &search.Response{
		Results:  []search.Result{trailRow(t), trailHit("T2", 0.5, "C2"), v4Ckpt("c1", 1, search.Meta{Score: 0.5})},
		Grouping: "page",
	}
	resp, err := mergeSemanticV4Responses(context.Background(), 1, 1, []cellCallResult[*search.Response]{v4CellOK(page)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Grouping != "page" || resp.Counts.Trails == nil || *resp.Counts.Trails != 1 {
		t.Errorf("grouping=%q trails=%v, want page and 1 (capped at limit)", resp.Grouping, resp.Counts.Trails)
	}
	if !resp.TruncatedTypes["trails"] || !resp.CountsLowerBound["trails"] {
		t.Errorf("truncated=%v lowerBound=%v, want trails in both", resp.TruncatedTypes, resp.CountsLowerBound)
	}
	if resp.Partial {
		t.Error("partial set with every cell serving trails")
	}
}

func TestMergeSemanticV4Responses_TrailsOff(t *testing.T) {
	t.Parallel()

	t.Run("every cell refused trails", func(t *testing.T) {
		t.Parallel()
		_, err := mergeSemanticV4Responses(context.Background(), 0, 1, []cellCallResult[*search.Response]{
			v4CellErr(search.ErrTrailSearchUnavailable),
		})
		if err == nil || !strings.Contains(err.Error(), "trail search is not enabled") {
			t.Fatalf("err = %v, want the trail-search-off message", err)
		}
		if strings.Contains(err.Error(), "region") {
			t.Errorf("trails-off must not read as a region outage: %v", err)
		}
	})

	t.Run("cell dropped trails from a mixed list", func(t *testing.T) {
		t.Parallel()
		page := &search.Response{Results: []search.Result{v4Ckpt("c1", 1, search.Meta{Score: 0.5})}, TrailsUnavailable: true}
		resp, err := mergeSemanticV4Responses(context.Background(), 0, 1, []cellCallResult[*search.Response]{v4CellOK(page)})
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Results) != 1 || !resp.Partial || resp.Grouping != "" || resp.Counts.Trails != nil {
			t.Errorf("results=%d partial=%v grouping=%q trails=%v", len(resp.Results), resp.Partial, resp.Grouping, resp.Counts.Trails)
		}
		if len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "trail search is not enabled in 1 region") {
			t.Errorf("warnings = %v", resp.Warnings)
		}
	})
}

// Every case fails before any auth or network call, so it needs no stub.
func TestSearchCmd_TrailFlagValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"trail-status without trails", []string{"--types", "commits", "--trail-status", "open"}, "--trail-status needs --types to include trails"},
		{"unknown type", []string{"--types", "trail"}, `invalid --types value "trail"`},
		{"with --code", []string{"--code", "--types", "trails"}, "--types cannot be used with --code"},
		{"file-path with only types that cannot take it", []string{"--types", "repos,prs", "--file-path", "go.mod"}, "--file-path needs --types to include one of: checkpoints, sessions, commits, trails"},
		{"file-path with --code", []string{"--code", "--file-path", "go.mod"}, "--file-path cannot be used with --code"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := NewRootCmd()
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(append([]string{"search", "--json", "q"}, tc.args...))
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestSearchCmd_TrailStatusIsTheTrailStatus(t *testing.T) {
	t.Parallel()
	cmd := newSearchCmd()
	complete, ok := cmd.GetFlagCompletionFunc("trail-status")
	if !ok {
		t.Fatal("--trail-status has no completion")
	}
	if got, directive := complete(cmd, nil, ""); !slices.Equal(got, []string{"open", "closed"}) || directive != cobra.ShellCompDirectiveNoFileComp {
		t.Errorf("completion = %v (directive %v), want the Trail statuses open, closed", got, directive)
	}
	flag := cmd.Flags().Lookup("trail-status")
	if flag == nil {
		t.Fatal("no --trail-status flag")
	}
	if !strings.Contains(flag.Usage, "parent Trail's status") || !strings.Contains(flag.Usage, "open, closed") {
		t.Errorf("--trail-status help = %q, want it to name the parent Trail's status and its values", flag.Usage)
	}
}

func TestWriteSearch_TrailWithoutStatusOmitsIt(t *testing.T) {
	t.Parallel()
	row := trailRow(t)
	row.Trail.ProjectTrail.Status = ""
	resp := &search.Response{Results: []search.Result{row}, Total: 1, Grouping: "page"}

	var compact bytes.Buffer
	if err := writeSearchCompactJSON(&compact, resp, 0, 1); err != nil {
		t.Fatal(err)
	}
	var c struct {
		Results []struct {
			Trail map[string]json.RawMessage `json:"trail"`
		} `json:"results"`
	}
	if err := json.Unmarshal(compact.Bytes(), &c); err != nil || len(c.Results) != 1 || c.Results[0].Trail == nil {
		t.Fatalf("compact output: %v\n%s", err, compact.String())
	}
	if _, has := c.Results[0].Trail["status"]; has {
		t.Errorf("--compact trail has a status key for a Trail with none: %s", compact.String())
	}

	var full bytes.Buffer
	if err := writeSearchJSON(&full, resp, 0, 1); err != nil {
		t.Fatal(err)
	}
	var f struct {
		Results []struct {
			Data struct {
				ProjectTrail map[string]json.RawMessage `json:"projectTrail"`
			} `json:"data"`
		} `json:"results"`
	}
	if err := json.Unmarshal(full.Bytes(), &f); err != nil || len(f.Results) != 1 || f.Results[0].Data.ProjectTrail == nil {
		t.Fatalf("json output: %v\n%s", err, full.String())
	}
	if _, has := f.Results[0].Data.ProjectTrail["status"]; has {
		t.Errorf("--json projectTrail has a status key for a Trail with none: %s", full.String())
	}
}

func TestWriteSearchJSON_TrailIntentNotBody(t *testing.T) {
	t.Parallel()
	resp := &search.Response{Results: []search.Result{trailRow(t)}, Total: 1, Grouping: "page"}
	var buf bytes.Buffer
	if err := writeSearchJSON(&buf, resp, 0, 1); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), `"body"`) || strings.Contains(buf.String(), `"bodyTruncated"`) {
		t.Errorf("--json names the Trail narrative body:\n%s", buf.String())
	}
}

// trailHit builds a trail row for merge tests: parent Trail parent (or none
// when parent is ""), one Change per id, with the row and each Change scored
// rerank.
func trailHit(parent string, rerank float64, changeIDs ...string) search.Result {
	tr := &search.TrailResult{}
	if parent != "" {
		tr.ProjectTrail = &search.TrailRef{ID: parent, Title: parent}
	}
	for _, id := range changeIDs {
		tr.Changes = append(tr.Changes, search.TrailChange{ID: id, SearchMeta: search.Meta{RerankScore: fptr(rerank)}})
	}
	return search.Result{Type: search.TypeTrail, Meta: search.Meta{Tier: iptr(1), RerankScore: fptr(rerank)}, Trail: tr}
}

func changeIDs(r search.Result) []string {
	var ids []string
	for _, c := range r.Trail.Changes {
		ids = append(ids, c.ID)
	}
	return ids
}

func TestMergeSemanticV4Responses_JoinsTrailAcrossCells(t *testing.T) {
	t.Parallel()
	a := &search.Response{Grouping: "page", Results: []search.Result{
		trailHit("T1", 0.4, "C1", "C2"),
		trailHit("", 0.3, "LONE"),
	}}
	b := &search.Response{Grouping: "page", Results: []search.Result{
		trailHit("T1", 0.9, "C3", "C2"),
		trailHit("", 0.2, "LONE"),
		trailHit("T2", 0.5, "C4"),
	}}
	resp, err := mergeSemanticV4Responses(context.Background(), 10, 1, []cellCallResult[*search.Response]{v4CellOK(a), v4CellOK(b)})
	if err != nil {
		t.Fatal(err)
	}
	if got := v4ResultIDs(t, resp.Results); !slices.Equal(got, []string{"T1", "T2", "LONE"}) {
		t.Fatalf("results = %v, want T1, T2, LONE (each once)", got)
	}
	// C3 and C2 (0.9) from the better copy outrank C1 (0.4); C2 is listed once.
	if got := changeIDs(resp.Results[0]); !slices.Equal(got, []string{"C3", "C2", "C1"}) {
		t.Errorf("T1 changes = %v, want C3, C2, C1", got)
	}
	if resp.Counts.Trails == nil || *resp.Counts.Trails != 3 {
		t.Errorf("counts.trails = %v, want 3", resp.Counts.Trails)
	}
	if got := changeIDs(a.Results[0]); !slices.Equal(got, []string{"C1", "C2"}) {
		t.Errorf("cell response changed: %v", got)
	}
}

// Were the unscored exact row sorted inside tier 0, it would switch the band to
// positional interleave: a-hi, PINNED, a-lo, b-mid.
func TestMergeSemanticV4Responses_ExactMatchesFirst(t *testing.T) {
	t.Parallel()
	exact := trailHit("PINNED", 0, "C9")
	exact.Meta = search.Meta{MatchType: search.MatchTypeExact, Tier: iptr(0)}
	a := &search.Response{Grouping: "page", Results: []search.Result{
		v4Ckpt("a-hi", 0, search.Meta{BM25Score: fptr(1), RerankScore: fptr(0.9)}),
		v4Ckpt("a-lo", 0, search.Meta{BM25Score: fptr(1), RerankScore: fptr(0.1)}),
	}}
	b := &search.Response{Grouping: "page", Results: []search.Result{
		exact,
		v4Ckpt("b-mid", 0, search.Meta{BM25Score: fptr(1), RerankScore: fptr(0.5)}),
	}}
	resp, err := mergeSemanticV4Responses(context.Background(), 10, 1, []cellCallResult[*search.Response]{v4CellOK(a), v4CellOK(b)})
	if err != nil {
		t.Fatal(err)
	}
	if got := v4ResultIDs(t, resp.Results); !slices.Equal(got, []string{"PINNED", "a-hi", "b-mid", "a-lo"}) {
		t.Errorf("order = %v, want PINNED first, then tier 0 by rerank", got)
	}
}

func TestTrailFilterTypes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		types       []string
		trailStatus bool
		want        []string
		wantErr     bool
	}{
		{"no filter keeps the default", nil, false, nil, false},
		{"no filter keeps an explicit list", []string{"commits"}, false, []string{"commits"}, false},
		{"filter without --types narrows to trails", nil, true, []string{"trails"}, false},
		{"filter with trails listed", []string{"commits", "trails"}, true, []string{"commits", "trails"}, false},
		{"filter with trails left out", []string{"commits"}, true, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := trailFilterTypes(tc.types, tc.trailStatus)
			if (err != nil) != tc.wantErr || !slices.Equal(got, tc.want) {
				t.Errorf("trailFilterTypes(%v, %v) = %v, %v", tc.types, tc.trailStatus, got, err)
			}
		})
	}
}

func TestFilePathTypesConflict(t *testing.T) {
	t.Parallel()
	paths := []string{"go.mod"}
	for _, types := range [][]string{nil, {"checkpoints"}, {"sessions"}, {"commits"}, {"trails"}, {"repos", "sessions"}} {
		if err := filePathTypesConflict(types, paths); err != nil {
			t.Errorf("types %v: %v", types, err)
		}
	}
	for _, types := range [][]string{{"repos"}, {"prs"}, {"repos", "prs"}} {
		if err := filePathTypesConflict(types, paths); err == nil {
			t.Errorf("types %v: want an error, none can take --file-path", types)
		}
		if err := filePathTypesConflict(types, nil); err != nil {
			t.Errorf("types %v without --file-path: %v", types, err)
		}
	}
}

// A glob can carry commas, so --file-path must not split on them.
func TestSearchCmd_FilePathFlagKeepsCommas(t *testing.T) {
	t.Parallel()
	cmd := newSearchCmd()
	if err := cmd.ParseFlags([]string{"--file-path", "src/{a,b}/*.go", "--file-path", "go.mod"}); err != nil {
		t.Fatal(err)
	}
	got, err := cmd.Flags().GetStringArray("file-path")
	if err != nil || !slices.Equal(got, []string{"src/{a,b}/*.go", "go.mod"}) {
		t.Errorf("--file-path = %v, %v", got, err)
	}
}

func TestSearchTotalIsLowerBound_OnlyWhenCapped(t *testing.T) {
	t.Parallel()
	cell := func() *search.Response {
		return &search.Response{Grouping: "page", Results: []search.Result{
			trailHit("T1", 0.9, "C1"),
			trailHit("T2", 0.5, "C2"),
		}}
	}
	for _, tc := range []struct {
		name  string
		limit int
		want  bool
	}{
		{"trails served, nothing capped", 10, false},
		{"trails capped", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp, err := mergeSemanticV4Responses(context.Background(), tc.limit, 1, []cellCallResult[*search.Response]{v4CellOK(cell())})
			if err != nil {
				t.Fatal(err)
			}
			if !resp.CountsLowerBound[facetTrails] {
				t.Fatalf("counts_lower_bound = %v, want trails marked", resp.CountsLowerBound)
			}
			if got := searchTotalIsLowerBound(resp); got != tc.want {
				t.Errorf("searchTotalIsLowerBound = %v, want %v (truncated types %v)", got, tc.want, resp.TruncatedTypes)
			}
		})
	}
}

func trailTUIModel(t *testing.T, cfg search.Config) searchModel {
	t.Helper()
	hit := trailHit("T1", 0.9, "C1")
	hit.Trail.ProjectTrail.Number = 42
	hit.Trail.ProjectTrail.Title = "Retry token refresh"
	hit.Trail.Changes[0].Number = 7
	hit.Trail.Changes[0].Title = "Back off on 429"
	hit.Trail.Changes[0].Status = "merged"
	hit.Trail.Changes[0].MatchedSections = []search.TrailMatchedSection{{Section: "intent", Snippet: "retry with backoff"}}
	hit.Trail.Changes[0].FilesTouched = []string{"auth/refresh.go"}
	results := append(testMultiTypeResults(), hit)
	m := newSearchModel(results, "retry", len(results), cfg, statusStyles{colorEnabled: false, width: 120}, nil)
	return initTestViewport(m)
}

func TestSearchModel_TrailsTabShowsTrailRows(t *testing.T) {
	t.Parallel()
	m := trailTUIModel(t, search.Config{Owner: "o", Repo: "r", Limit: 20})
	if view := m.View().Content; !strings.Contains(view, "Trails 1") {
		t.Errorf("tab bar has no Trails count:\n%s", view)
	}
	m = m.switchTab(typeFilterTrails)
	if got := len(m.filteredResults()); got != 1 {
		t.Fatalf("trails tab rows = %d, want 1", got)
	}
	m = m.refreshBrowseContent()
	if view := m.View().Content; !strings.Contains(view, "Retry token refresh") {
		t.Errorf("trails tab does not list the Trail:\n%s", view)
	}
	detail := m.renderDetailContent(*m.selectedResult(), 100, true)
	for _, want := range []string{"#42", "CHANGE #7", "Back off on 429", "merged", "intent: retry with backoff", "auth/refresh.go"} {
		if !strings.Contains(detail, want) {
			t.Errorf("trail detail missing %q:\n%s", want, detail)
		}
	}
}

func TestSearchModel_TrailsOnlySearchOpensOnTrailsTab(t *testing.T) {
	t.Parallel()
	m := trailTUIModel(t, search.Config{Owner: "o", Repo: "r", Limit: 20, Types: []string{search.TypesTrails}})
	if m.filterType != typeFilterTrails {
		t.Fatalf("filterType = %q, want %q", m.filterType, typeFilterTrails)
	}
	if got := len(m.filteredResults()); got != 1 {
		t.Errorf("visible rows = %d, want the 1 trail", got)
	}
}

func TestSearchModel_TrailsTabUsesAPICount(t *testing.T) {
	t.Parallel()
	m := trailTUIModel(t, search.Config{Owner: "o", Repo: "r", Limit: 20})
	m.counts = &search.TypeCounts{Commits: 1, Sessions: 1, Trails: iptr(9)}
	m.countsLowerBound = map[string]bool{"trails": true}
	m = m.switchTab(typeFilterTrails)
	if total, lower := m.tabTotal(); total != 9 || !lower {
		t.Errorf("trails tab total = %d (lower bound %v), want 9+", total, lower)
	}
}

// A fallback cell's Changes carry no rerank score; sorted with 0 they would
// sink behind the reranked copy's, and its exact match would land last.
func TestWithJoinedChanges_ExactFirstAndCellOrderWhenUnscored(t *testing.T) {
	t.Parallel()
	fallback := trailHit("T1", 0, "C2", "C3")
	fallback.Trail.ChangesComplete = true
	fallback.Trail.Changes[0].SearchMeta = search.Meta{Score: 0.95}
	fallback.Trail.Changes[1].SearchMeta = search.Meta{MatchType: search.MatchTypeExact}
	reranked := trailHit("T1", 0.5, "C1")
	reranked.Trail.ChangesComplete = false

	got := withJoinedChanges(fallback, reranked.Trail)
	if ids := changeIDs(got); !slices.Equal(ids, []string{"C3", "C2", "C1"}) {
		t.Errorf("changes = %v, want the exact C3 first, then C2 and C1 (both first in their copy)", ids)
	}

	fallback = trailHit("T1", 0, "C2", "C4")
	fallback.Trail.Changes[0].SearchMeta = search.Meta{Score: 0.95}
	fallback.Trail.Changes[1].SearchMeta = search.Meta{Score: 0.9}
	if ids := changeIDs(withJoinedChanges(fallback, reranked.Trail)); !slices.Equal(ids, []string{"C2", "C1", "C4"}) {
		t.Errorf("changes = %v, want each copy's Changes interleaved by position: C2, C1, C4", ids)
	}
	if got.Trail.ChangesComplete {
		t.Error("joined row claims every Change though one copy was incomplete")
	}
}

func TestWithTrailsOffHint(t *testing.T) {
	t.Parallel()
	off := fmt.Errorf("semantic search: %w", search.ErrTrailSearchUnavailable)
	if got := withTrailsOffHint(off, search.Config{TrailStatuses: []string{"open"}}).Error(); strings.Contains(got, "--types") {
		t.Errorf("--trail-status search told to edit --types it never passed: %q", got)
	}
	if got := withTrailsOffHint(off, search.Config{}).Error(); !strings.Contains(got, "leaving trails out of --types") {
		t.Errorf("err = %q, want the --types advice", got)
	}
	other := errors.New("boom")
	if got := withTrailsOffHint(other, search.Config{TrailStatuses: []string{"open"}}); got.Error() != "boom" {
		t.Errorf("unrelated error rewritten: %v", got)
	}
}

func TestNormalizeTrailStatuses(t *testing.T) {
	t.Parallel()
	if got := search.NormalizeTrailStatuses([]string{" Open", "open", "", "CLOSED"}); !slices.Equal(got, []string{"open", "closed"}) {
		t.Errorf("got %v, want [open closed]", got)
	}
}

func TestSearchModel_TrailSplitAcrossPagesIsJoined(t *testing.T) {
	t.Parallel()
	m := trailTUIModel(t, search.Config{Owner: "o", Repo: "r", Limit: 20})
	m = updateModel(t, m, searchMoreResultsMsg{results: []search.Result{trailHit("T1", 0.4, "C2")}})
	m = m.switchTab(typeFilterTrails)
	rows := m.filteredResults()
	if len(rows) != 1 {
		t.Fatalf("trails tab rows = %d, want the Trail once", len(rows))
	}
	if ids := changeIDs(rows[0]); !slices.Equal(ids, []string{"C1", "C2"}) {
		t.Errorf("changes = %v, want both pages' Changes", ids)
	}
}

func TestFormatResultID_TrailShowsNumber(t *testing.T) {
	t.Parallel()
	hit := trailHit("01M3HTQ60907AAAA", 0.9, "C1")
	hit.Trail.ProjectTrail.Number = 478
	if got := formatResultID(hit); got != "#478" {
		t.Errorf("formatResultID = %q, want #478", got)
	}
}

func TestInitialTab_FirstTabTypesCanFill(t *testing.T) {
	t.Parallel()
	cases := []struct {
		types []string
		want  typeFilter
	}{
		{nil, typeFilterCommits},
		{[]string{"sessions"}, typeFilterSessions},
		{[]string{"trails", "checkpoints"}, typeFilterSessions},
		{[]string{"trails"}, typeFilterTrails},
	}
	for _, c := range cases {
		if got := initialTab(search.Config{Types: c.types}); got != c.want {
			t.Errorf("initialTab(%v) = %q, want %q", c.types, got, c.want)
		}
	}
}

// A default search asks for trails too, so a cell with trail search off must
// not turn every default search into a warning and a partial result.
func TestSemanticSearch_DefaultSearchSilentWhenCellHasTrailsOff(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[],"total":0,"page":1}`)) //nolint:errcheck // test stub
	}))
	defer srv.Close()
	page, err := search.CellV4(context.Background(), api.NewClientWithBaseURL("tok", srv.URL), search.Config{Query: "q"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := mergeSemanticV4Responses(context.Background(), 10, 1, []cellCallResult[*search.Response]{v4CellOK(page)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Partial || len(resp.Warnings) > 0 {
		t.Errorf("partial=%v warnings=%v, want a silent, complete default search", resp.Partial, resp.Warnings)
	}
}

func TestRenderSearchStatic_TrailRow(t *testing.T) {
	t.Parallel()
	hit := trailHit("T1", 0.9, "C1")
	hit.Trail.ProjectTrail.Number = 478
	hit.Trail.ProjectTrail.Title = "Retry token refresh"
	var buf bytes.Buffer
	renderSearchStatic(&buf, []search.Result{hit}, "retry", 1, false, statusStyles{colorEnabled: false, width: 120})
	for _, want := range []string{"TR", "#478", "Retry token refresh"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("static output missing %q:\n%s", want, buf.String())
		}
	}
}

// Copies of one Trail from two cells are one row: joined before the per-type
// cap, they fit a limit of 1 without marking trails truncated.
func TestMergeSemanticV4Responses_JoinedTrailAtCapBoundary(t *testing.T) {
	t.Parallel()
	a := &search.Response{Grouping: "page", Results: []search.Result{trailHit("T1", 0.9, "C1")}}
	b := &search.Response{Grouping: "page", Results: []search.Result{trailHit("T1", 0.5, "C2")}}
	resp, err := mergeSemanticV4Responses(context.Background(), 1, 1, []cellCallResult[*search.Response]{v4CellOK(a), v4CellOK(b)})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || !slices.Equal(changeIDs(resp.Results[0]), []string{"C1", "C2"}) {
		t.Fatalf("results = %d, want one T1 row with C1, C2", len(resp.Results))
	}
	if resp.TruncatedTypes["trails"] {
		t.Error("trails marked truncated though the joined Trail fits the limit")
	}
}

func TestMergeSemanticV4Responses_ThreeCopiesInterleaveByPosition(t *testing.T) {
	t.Parallel()
	a := &search.Response{Grouping: "page", Results: []search.Result{trailHit("T1", 0, "A0", "A1")}}
	b := &search.Response{Grouping: "page", Results: []search.Result{trailHit("T1", 0, "B0")}}
	c := &search.Response{Grouping: "page", Results: []search.Result{trailHit("T1", 0, "C0")}}
	for _, r := range []*search.Response{a, b, c} {
		for i := range r.Results[0].Trail.Changes {
			r.Results[0].Trail.Changes[i].SearchMeta = search.Meta{}
		}
	}
	resp, err := mergeSemanticV4Responses(context.Background(), 10, 1, []cellCallResult[*search.Response]{v4CellOK(a), v4CellOK(b), v4CellOK(c)})
	if err != nil {
		t.Fatal(err)
	}
	if ids := changeIDs(resp.Results[0]); !slices.Equal(ids, []string{"A0", "B0", "C0", "A1"}) {
		t.Errorf("changes = %v, want each copy's first Change before any second: A0, B0, C0, A1", ids)
	}
}

func TestHasSearchTab(t *testing.T) {
	t.Parallel()
	cases := []struct {
		types []string
		want  bool
	}{
		{nil, true},
		{[]string{"trails"}, true},
		{[]string{"repos", "checkpoints"}, true},
		{[]string{"repos"}, false},
		{[]string{"prs", "repos"}, false},
	}
	for _, c := range cases {
		if got := hasSearchTab(c.types); got != c.want {
			t.Errorf("hasSearchTab(%v) = %v, want %v", c.types, got, c.want)
		}
	}
}

// Soph's repro: without rerank scores, a page-2 Change with a better BM25
// score must not jump ahead of page 1's and become the row's lead.
func TestSearchModel_UnscoredTrailSplitAcrossPagesKeepsPageOrder(t *testing.T) {
	t.Parallel()
	unscored := func(ids []string, bm25 []float64) search.Result {
		r := trailHit("X", 0, ids...)
		for i := range r.Trail.Changes {
			r.Trail.Changes[i].SearchMeta = search.Meta{BM25Score: fptr(bm25[i])}
			r.Trail.Changes[i].Branch = "branch-" + ids[i]
		}
		return r
	}
	page1 := unscored([]string{"a", "b"}, []float64{2, 1})
	m := newSearchModel([]search.Result{page1}, "q", 10, search.Config{Owner: "o", Repo: "r", Limit: 20}, statusStyles{colorEnabled: false, width: 120}, nil)
	m = initTestViewport(m)
	m = updateModel(t, m, searchMoreResultsMsg{results: []search.Result{unscored([]string{"c"}, []float64{5})}})
	m = m.switchTab(typeFilterTrails)
	rows := m.filteredResults()
	if len(rows) != 1 {
		t.Fatalf("trails tab rows = %d, want 1", len(rows))
	}
	if ids := changeIDs(rows[0]); !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Errorf("changes = %v, want page 1's a, b before page 2's c", ids)
	}
	if got := rows[0].ResultBranch(); got != "branch-a" {
		t.Errorf("lead branch = %q, want page 1's lead branch-a", got)
	}
	if ids := changeIDs(page1); !slices.Equal(ids, []string{"a", "b"}) {
		t.Errorf("page 1's row changed in place: %v", ids)
	}
}
