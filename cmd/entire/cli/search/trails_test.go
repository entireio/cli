package search

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/api"
)

// trailRowJSON is one query-serve trail result: a parent Trail with one
// matched Change, shaped like entire-search's searcher.TrailResult.
const trailRowJSON = `{
  "type": "trail",
  "data": {
    "projectTrail": {"id": "01JTRAIL0000000000000000AA", "number": 42, "title": "Token refresh redesign", "status": "closed", "body": "", "bodyTruncated": false},
    "changes": [{
      "id": "01JCHANGE000000000000000BB", "number": 7, "title": "cli: refresh tokens early",
      "htmlUrl": "https://entire.io/t/42/7", "status": "open", "branch": "alice/refresh", "base": "main",
      "headSha": "abc123", "mergedAt": null, "author": {"accountId": "acct1", "login": "alice"},
      "org": "entireio", "repo": "cli", "provider": "github", "repoId": "01JREPO", "createdAt": "2026-11-30T10:00:00Z",
      "filesTouched": ["internal/auth/token.go"], "filesTouchedComplete": true,
      "commitShas": ["abc123"], "checkpointIds": ["a1b2c3d4e5f6"], "linksComplete": true,
      "matchedSections": [{"section": "discussion", "snippet": "refresh at 80% of lifetime", "score": 0.9}],
      "searchMeta": {"matchType": "both", "score": 0.8, "tier": 1}
    }],
    "changesComplete": false
  },
  "searchMeta": {"matchType": "both", "score": 0.8, "tier": 1}
}`

// captureQuery runs CellV4 against a stub answering body with status and
// returns the query string the stub received.
func captureQuery(t *testing.T, cfg Config, status int, body string) (url.Values, *Response, error) {
	t.Helper()
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body)) //nolint:errcheck // test stub
	}))
	defer srv.Close()
	resp, err := CellV4(context.Background(), api.NewClientWithBaseURL("tok", srv.URL), cfg, nil)
	return got, resp, err
}

const emptyTrailPage = `{"results":[],"total":0,"page":1,"grouping":"page","counts":{"trails":0}}`

// TestCellV4_TrailParams covers request building, one case per trail flag.
func TestCellV4_TrailParams(t *testing.T) {
	t.Parallel()
	trails := []string{TypesTrails}
	cases := []struct {
		name  string
		cfg   Config
		param string
		want  []string
	}{
		{"types", Config{Types: []string{"trails", "commits"}}, "types", []string{"trails,commits"}},
		{"trail_status", Config{Types: trails, TrailStatuses: []string{"open", "closed"}}, "trail_status", []string{"open", "closed"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.cfg.Query = "q"
			got, _, err := captureQuery(t, tc.cfg, http.StatusOK, emptyTrailPage)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got[tc.param], tc.want) {
				t.Errorf("%s = %v, want %v (query %v)", tc.param, got[tc.param], tc.want, got)
			}
		})
	}
}

// TestCellV4_DefaultAsksForEveryTypeWithTrails: a search with no types asks
// for every type, trails included (the server's own default leaves trails
// out), and sends no trail filter.
func TestCellV4_DefaultAsksForEveryTypeWithTrails(t *testing.T) {
	t.Parallel()
	got, _, err := captureQuery(t, Config{Query: "q"}, http.StatusOK, `{"results":[],"total":0,"page":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := "repos,checkpoints,commits,prs,sessions,trails"; got.Get("types") != want {
		t.Errorf("types = %q, want %q", got.Get("types"), want)
	}
	for _, p := range []string{"file_path", "trail_status", "trail", "exclude_self"} {
		if got.Has(p) {
			t.Errorf("%s sent without being asked for: %v", p, got)
		}
	}
}

// TestCellV4_TrailsOff covers both answers of a server with trail search off.
func TestCellV4_TrailsOff(t *testing.T) {
	t.Parallel()

	t.Run("400 refusing trails-only types", func(t *testing.T) {
		t.Parallel()
		_, _, err := captureQuery(t, Config{Query: "q", Types: []string{TypesTrails}}, http.StatusBadRequest,
			`{"error":"invalid types. Must include at least one of: repos, checkpoints, commits, prs, sessions"}`)
		if !errors.Is(err, ErrTrailSearchUnavailable) {
			t.Fatalf("err = %v, want ErrTrailSearchUnavailable", err)
		}
	})

	t.Run("200 that dropped trails", func(t *testing.T) {
		t.Parallel()
		_, resp, err := captureQuery(t, Config{Query: "q", Types: []string{TypesTrails, "commits"}}, http.StatusOK,
			`{"results":[],"total":0,"page":1}`)
		if err != nil {
			t.Fatal(err)
		}
		if !resp.TrailsUnavailable {
			t.Error("TrailsUnavailable = false for a 200 without grouping")
		}
	})

	t.Run("trails on", func(t *testing.T) {
		t.Parallel()
		_, resp, err := captureQuery(t, Config{Query: "q", Types: []string{TypesTrails}}, http.StatusOK, emptyTrailPage)
		if err != nil {
			t.Fatal(err)
		}
		if resp.TrailsUnavailable || resp.Grouping != "page" || resp.Counts.Trails == nil {
			t.Errorf("trails-on page misread: unavailable=%v grouping=%q counts=%+v", resp.TrailsUnavailable, resp.Grouping, resp.Counts)
		}
	})

	t.Run("other 400 stays a server error", func(t *testing.T) {
		t.Parallel()
		_, _, err := captureQuery(t, Config{Query: "q", Types: []string{TypesTrails}}, http.StatusBadRequest,
			`{"error":"file_path must be relative to the repo root"}`)
		var statusErr *HTTPStatusError
		if errors.Is(err, ErrTrailSearchUnavailable) || !errors.As(err, &statusErr) {
			t.Fatalf("err = %v, want a plain HTTPStatusError", err)
		}
	})

	t.Run("no trails asked, no trails check", func(t *testing.T) {
		t.Parallel()
		_, resp, err := captureQuery(t, Config{Query: "q"}, http.StatusOK, `{"results":[],"total":0,"page":1}`)
		if err != nil {
			t.Fatal(err)
		}
		if resp.TrailsUnavailable {
			t.Error("TrailsUnavailable set on a request that did not name trails")
		}
	})
}

// TestResult_TrailRoundTripAndAccessors decodes a trail row into its typed
// payload, re-encodes it unchanged in shape, and reads it through the shared
// accessors.
func TestResult_TrailRoundTripAndAccessors(t *testing.T) {
	t.Parallel()
	var r Result
	if err := json.Unmarshal([]byte(trailRowJSON), &r); err != nil {
		t.Fatal(err)
	}
	if r.Trail == nil || len(r.Trail.Changes) != 1 {
		t.Fatalf("trail payload not decoded: %+v", r)
	}
	for name, pair := range map[string][2]string{
		"ID":     {r.ResultID(), "01JTRAIL0000000000000000AA"},
		"Title":  {r.ResultTitle(), "Token refresh redesign"},
		"Org":    {r.ResultOrg(), "entireio"},
		"Repo":   {r.ResultRepo(), "cli"},
		"Branch": {r.ResultBranch(), "alice/refresh"},
		"Author": {r.ResultAuthor(), "alice"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", name, pair[0], pair[1])
		}
	}

	out, err := json.Marshal(&r)
	if err != nil {
		t.Fatal(err)
	}
	var back Result
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	c := back.Trail.Changes[0]
	if strings.Contains(string(out), `"body"`) || !strings.Contains(string(out), `"intent":""`) {
		t.Errorf("re-encoded Trail should name its narrative intent, not body: %s", out)
	}
	if back.Trail.ProjectTrail.Number != 42 || back.Trail.ProjectTrail.Status != "closed" || c.Number != 7 || c.Status != "open" ||
		c.MatchedSections[0].Section != "discussion" || !slices.Equal(c.CheckpointIDs, []string{"a1b2c3d4e5f6"}) {
		t.Errorf("round trip lost the grouped shape: %s", out)
	}
}

// TestResult_OrphanChangeTitledByChange covers a Change with no parent Trail.
func TestResult_OrphanChangeTitledByChange(t *testing.T) {
	t.Parallel()
	raw := `{"type":"trail","data":{"projectTrail":null,"changes":[{"id":"01JCHANGE000000000000000BB","number":3,"title":"lone change","status":"draft"}]},"searchMeta":{"tier":1}}`
	var r Result
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	if r.ResultID() != "01JCHANGE000000000000000BB" || r.ResultTitle() != "lone change" {
		t.Errorf("id=%q title=%q, want the Change's", r.ResultID(), r.ResultTitle())
	}
}

func TestNormalizeTypes(t *testing.T) {
	t.Parallel()
	got, err := NormalizeTypes([]string{" Trails", "commits", "trails", ""})
	if err != nil || !slices.Equal(got, []string{"trails", "commits"}) {
		t.Errorf("NormalizeTypes = %v, %v", got, err)
	}
	if _, err := NormalizeTypes([]string{"trail"}); err == nil {
		t.Error("unknown type accepted")
	}
}

// TestTrailRef_ReadsBodyOrIntent: the search service's body/bodyTruncated and
// the intent names both decode into Intent.
func TestTrailRef_ReadsBodyOrIntent(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"id":"T","body":"why we did it","bodyTruncated":true}`,
		`{"id":"T","intent":"why we did it","intentTruncated":true}`,
	} {
		var r TrailRef
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		if r.Intent != "why we did it" || !r.IntentTruncated {
			t.Errorf("%s decoded to %+v", raw, r)
		}
	}
}
