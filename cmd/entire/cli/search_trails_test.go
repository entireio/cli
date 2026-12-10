package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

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

func trailCount(n int) *int { return &n }

// TestWriteSearchCompactJSON_TrailHit is the ticket's done-when: a compact
// trail hit shows the parent title, Change number, status, matched section,
// and files touched, grouped under the parent Trail.
func TestWriteSearchCompactJSON_TrailHit(t *testing.T) {
	t.Parallel()
	resp := &search.Response{
		Results:  []search.Result{trailRow(t)},
		Total:    1,
		Counts:   &search.TypeCounts{Trails: trailCount(1)},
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
	// The parent body is detail, not a compact field.
	if strings.Contains(buf.String(), "long body") {
		t.Errorf("compact output carries the parent body:\n%s", buf.String())
	}
}

// TestWriteSearchJSON_TrailHitKeepsGroupedShape: full --json passes the
// grouped payload through, with linked commits and checkpoints as references.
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

// TestMergeSemanticV4Responses_TrailsFacet: trail rows are a capped, counted
// facet, and a served trails page marks grouping and a lower-bound count.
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

// TestMergeSemanticV4Responses_TrailsOff: a server with trail search off is a
// clear error when trails was all that was asked, and a warning plus partial
// when other types still came back. No trails count is invented.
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

// TestSearchCmd_TrailFlagValidation: trail-only flags need --types trails,
// --types values are checked, and none of them mix with --code. All fail
// before any auth or network call.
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
		{"--trail is gone", []string{"--types", "trails", "--trail", "42"}, "unknown flag: --trail"},
		{"--exclude-self is gone", []string{"--types", "trails", "--exclude-self"}, "unknown flag: --exclude-self"},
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
	if !strings.Contains(flag.Usage, "parent Trail's status") || !strings.Contains(flag.Usage, "open, closed") || strings.Contains(flag.Usage, "merged") {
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

// TestWriteSearchJSON_TrailIntentNotBody: the Trail's narrative is named
// intent in --json, though the search service sends it as body.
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

// TestMergeSemanticV4Responses_JoinsTrailAcrossCells: a Trail from two cells
// becomes one result at the better copy's place, its Changes listed once each,
// best first, and counted once.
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
	// The cell's own response is left as it was.
	if got := changeIDs(a.Results[0]); !slices.Equal(got, []string{"C1", "C2"}) {
		t.Errorf("cell response changed: %v", got)
	}
}

// TestMergeSemanticV4Responses_ExactMatchesFirst: a pasted-ID row (exact, tier
// 0, no rerank score) comes first, and the rest of tier 0 keeps rerank order
// instead of falling back to positional interleave.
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

// TestTrailFilterTypes: a trail-only filter narrows a search with no --types to
// trails, keeps an explicit list that names trails, and is refused with a
// list that leaves trails out.
func TestTrailFilterTypes(t *testing.T) {
	t.Parallel()
	status := []string{"--trail-status"}
	cases := []struct {
		name    string
		types   []string
		filters []string
		want    []string
		wantErr bool
	}{
		{"no filter keeps the default", nil, nil, nil, false},
		{"no filter keeps an explicit list", []string{"commits"}, nil, []string{"commits"}, false},
		{"filter without --types narrows to trails", nil, status, []string{"trails"}, false},
		{"filter with trails listed", []string{"commits", "trails"}, status, []string{"commits", "trails"}, false},
		{"filter with trails left out", []string{"commits"}, status, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := trailFilterTypes(tc.types, tc.filters)
			if (err != nil) != tc.wantErr || !slices.Equal(got, tc.want) {
				t.Errorf("trailFilterTypes(%v, %v) = %v, %v", tc.types, tc.filters, got, err)
			}
		})
	}
}
