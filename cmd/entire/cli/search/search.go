package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	ulid "github.com/oklog/ulid/v2"

	"github.com/entireio/cli/cmd/entire/cli/api"
)

const apiTimeout = 30 * time.Second

// v4ServicePath is the per-repo v4 query-serve route exposed by the entire-api
// cell gateway. It takes repo=<ULID>. The BFF (entire.io /api/v1/search)
// forwards to this same path; the CLI dials the cell directly with the
// login JWT as bearer, skipping the BFF hop.
const v4ServicePath = "/api/v1/semantic-search/search/v1/search"

// ErrCellUnavailable reports that a cell's gateway does not expose the
// semantic-search route at all (HTTP 404 at the route level) — query-serve is
// not deployed in that cell yet. Callers fanning out across cells match it
// with errors.Is and skip the cell quietly instead of warning the user about
// a "failed" region.
var ErrCellUnavailable = errors.New("semantic search is not available in this cell")

// ErrRepoFilterUnmatched reports that query-serve answered (the route exists)
// but the explicit repo filter matched nothing the caller can search. The
// repository might not be indexed yet. A typo'd repo can't produce this from the CLI:
// the slug was already resolved against the control-plane index before any
// cell was contacted. Distinct from ErrCellUnavailable so fan-out callers
// don't misreport a repo-level miss as a region without query-serve.
var ErrRepoFilterUnmatched = errors.New("no requested repo was found in this cell")

// HTTPStatusError reports a non-OK search-service response. It preserves the
// long-standing message wording (asserted by callers and tests) while exposing
// the status code so outcome telemetry can classify server errors from the
// type rather than the message text (ENT-1938).
type HTTPStatusError struct {
	StatusCode int
	Message    string
}

func (e *HTTPStatusError) Error() string { return e.Message }

// MalformedResponseError reports a 200 whose body was not a usable search
// response: undecodable JSON, or a decoded body carrying an application-level
// error field. Typed for the same reason as HTTPStatusError — the service
// answered unusably, which outcome telemetry counts as a server failure, not
// an unclassified one. Message wording is preserved verbatim.
type MalformedResponseError struct {
	Message string
}

func (e *MalformedResponseError) Error() string { return e.Message }

// WildcardQuery is the query string used when only filters are provided (no search terms).
const WildcardQuery = "*"

// AllReposFilter is the inline repo filter value that disables repo scoping.
const AllReposFilter = "*"

// Result type constants.
const (
	TypeCheckpoint = "checkpoint"
	TypeCommit     = "commit"
	TypeSession    = "session"
	// TypeRepo and TypePR are returned by the backend but have no typed struct
	// (decoded via rawData). They're named so the cross-cell v4 merge can bucket
	// and tally them without string literals.
	TypeRepo = "repo"
	TypePR   = "pr"
	// TypeTrail is a Trail result: the matched Changes of one parent Trail on
	// the page, or one Change with no parent. Returned only when types names
	// trails and the server has trail search on.
	TypeTrail = "trail"
)

// DefaultLimit is the default number of results to fetch per request, matching the UI.
const DefaultLimit = 100

// MatchTypeExact is the matchType of a known-item row: a pasted Trail or
// Change id, commit SHA or checkpoint id the search service looked up
// exactly. Such rows carry no relevance score.
const MatchTypeExact = "exact"

// Meta contains search ranking metadata for a result.
type Meta struct {
	MatchType string  `json:"matchType"`
	Score     float64 `json:"score"`
	Tier      *int    `json:"tier,omitempty"`
	Snippet   string  `json:"snippet,omitempty"`
	Summary   string  `json:"summary,omitempty"`
	// RerankScore is query-serve's cross-encoder (Cohere) relevance judgement,
	// present only on results that went through reranking. Where present it is
	// the signal the final ordering was built from and the only score
	// comparable across repos — Score is per-namespace retrieval strength, so
	// sorting by it undoes reranking. The cross-cell merge orders tier 0 and
	// tier 1 by this field, matching the BFF (ENT-1425/ENT-1431).
	RerankScore *float64 `json:"rerankScore,omitempty"`
	BM25Score   *float64 `json:"bm25Score,omitempty"`
	ANNScore    *float64 `json:"annScore,omitempty"`
}

// CheckpointResult represents a checkpoint returned by the search service.
type CheckpointResult struct {
	ID             string   `json:"id"`
	Prompt         string   `json:"prompt"`
	CommitMessage  *string  `json:"commitMessage"`
	CommitSubject  *string  `json:"commitSubject"`
	CommitSHA      *string  `json:"commitSha"`
	Branch         string   `json:"branch"`
	Org            string   `json:"org"`
	Repo           string   `json:"repo"`
	Author         string   `json:"author"`
	AuthorUsername *string  `json:"authorUsername"`
	CreatedAt      string   `json:"createdAt"`
	FilesTouched   []string `json:"filesTouched"`
}

// CommitResult represents a commit returned by the search service.
type CommitResult struct {
	ID             string  `json:"id"`
	CommitSHA      string  `json:"commitSha"`
	CommitMessage  string  `json:"commitMessage"`
	CommitSubject  string  `json:"commitSubject"`
	Branch         string  `json:"branch"`
	Org            string  `json:"org"`
	Repo           string  `json:"repo"`
	Author         string  `json:"author"`
	AuthorUsername *string `json:"authorUsername"`
	CreatedAt      string  `json:"createdAt"`
	Additions      int     `json:"additions"`
	Deletions      int     `json:"deletions"`
	FilesChanged   int     `json:"filesChanged"`
	HTMLUrl        *string `json:"htmlUrl"`
}

// SessionResult represents a session returned by the search service.
type SessionResult struct {
	SessionID string `json:"sessionId"`
	// MatchedCheckpointID is the carrier checkpoint the search service anchors a
	// session row to — present on every session row. For a server-folded legacy
	// session (ENT-1595) the sessionId is empty and this IS the row's identity
	// (the checkpoint predates the sessionId attribute), so ResultID and the
	// cross-cell dedupe (DedupID) fall back to it, repo-qualified, and a mirrored
	// repo reports the row once instead of twice. Drill-down is
	// `entire checkpoint explain <id>`, not `entire session info`.
	MatchedCheckpointID string  `json:"matchedCheckpointId,omitempty"`
	DisplayName         string  `json:"displayName"`
	Prompt              *string `json:"prompt"`
	Agent               *string `json:"agent"`
	Model               *string `json:"model"`
	StepCount           int     `json:"stepCount"`
	Org                 string  `json:"org"`
	Repo                string  `json:"repo"`
	Branch              *string `json:"branch"`
	AuthorUsername      *string `json:"authorUsername"`
	CreatedAt           string  `json:"createdAt"`
}

// TrailRef is a Trail result's parent project Trail.
type TrailRef struct {
	ID     string `json:"id"`
	Number int    `json:"number"`
	// Status is the Trail's own status, open or closed; see TrailStatuses.
	Status string `json:"status,omitempty"`
	Title  string `json:"title"`
	// Intent is the Trail's narrative, named intent as on every other Trail
	// surface. The search service sends it as body and bodyTruncated;
	// UnmarshalJSON reads either name.
	Intent          string `json:"intent"`
	IntentTruncated bool   `json:"intentTruncated"`
}

// UnmarshalJSON reads the narrative from intent/intentTruncated or from the
// search service's body/bodyTruncated.
func (t *TrailRef) UnmarshalJSON(b []byte) error {
	type plain TrailRef
	var w struct {
		plain

		Body          *string `json:"body"`
		BodyTruncated *bool   `json:"bodyTruncated"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return fmt.Errorf("decoding trail: %w", err)
	}
	*t = TrailRef(w.plain)
	if t.Intent == "" && w.Body != nil {
		t.Intent = *w.Body
	}
	if !t.IntentTruncated && w.BodyTruncated != nil {
		t.IntentTruncated = *w.BodyTruncated
	}
	return nil
}

// TrailAuthor is a Change's author.
type TrailAuthor struct {
	AccountID string `json:"accountId"`
	Login     string `json:"login"`
}

// TrailMatchedSection is one section of a Change that matched the query.
type TrailMatchedSection struct {
	Section string  `json:"section"`
	Snippet string  `json:"snippet"`
	Score   float64 `json:"score"`
}

// TrailChange is one matched Change of a Trail result. CommitShas and
// CheckpointIDs are references: those commits and checkpoints are separate
// top-level results, never nested here.
type TrailChange struct {
	ID                   string                `json:"id"`
	Number               int                   `json:"number"`
	Title                string                `json:"title"`
	HTMLURL              string                `json:"htmlUrl"`
	Status               string                `json:"status"`
	Branch               string                `json:"branch"`
	Base                 string                `json:"base"`
	HeadSha              string                `json:"headSha"`
	MergedAt             *string               `json:"mergedAt"`
	Author               TrailAuthor           `json:"author"`
	Org                  string                `json:"org"`
	Repo                 string                `json:"repo"`
	Provider             string                `json:"provider"`
	RepoID               string                `json:"repoId"`
	CreatedAt            string                `json:"createdAt"`
	FilesTouched         []string              `json:"filesTouched"`
	FilesTouchedComplete bool                  `json:"filesTouchedComplete"`
	CommitShas           []string              `json:"commitShas"`
	CheckpointIDs        []string              `json:"checkpointIds"`
	LinksComplete        bool                  `json:"linksComplete"`
	MatchedSections      []TrailMatchedSection `json:"matchedSections"`
	SearchMeta           Meta                  `json:"searchMeta"`
}

// TrailResult is the payload of a TypeTrail result, grouped by parent Trail
// within the returned page: ProjectTrail is nil for a Change with no parent,
// and Changes lists only the matched Changes, best first.
type TrailResult struct {
	ProjectTrail    *TrailRef     `json:"projectTrail"`
	Changes         []TrailChange `json:"changes"`
	ChangesComplete bool          `json:"changesComplete"`
}

// lead returns the best-matched Change, or nil when the row carries none.
func (t *TrailResult) lead() *TrailChange {
	if t == nil || len(t.Changes) == 0 {
		return nil
	}
	return &t.Changes[0]
}

// Result wraps a search result with its type and ranking metadata.
// Exactly one of Checkpoint, Commit, Session, or Trail is non-nil based on
// Type.
type Result struct {
	Type       string            `json:"-"`
	Meta       Meta              `json:"-"`
	Checkpoint *CheckpointResult `json:"-"`
	Commit     *CommitResult     `json:"-"`
	Session    *SessionResult    `json:"-"`
	Trail      *TrailResult      `json:"-"`

	// rawData preserves the original JSON for unknown types (repo, pr).
	rawData json.RawMessage
	// rawFields is rawData decoded once at unmarshal time, and only for types
	// without a typed struct (repo, pr) — accessors never read raw fields for
	// typed rows, so a backend field addition cannot change what they return.
	rawFields map[string]json.RawMessage
}

// resultJSON is the wire format for JSON marshaling/unmarshaling.
type resultJSON struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
	Meta Meta            `json:"searchMeta"`
}

// MarshalJSON implements custom JSON marshaling to produce the API wire format.
func (r *Result) MarshalJSON() ([]byte, error) {
	var data any
	switch r.Type {
	case TypeCheckpoint:
		data = r.Checkpoint
	case TypeCommit:
		data = r.Commit
	case TypeSession:
		data = r.Session
	case TypeTrail:
		data = r.Trail
	default:
		data = r.rawData
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("marshaling result data: %w", err)
	}
	out, err := json.Marshal(resultJSON{
		Type: r.Type,
		Data: raw,
		Meta: r.Meta,
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling result: %w", err)
	}
	return out, nil
}

// UnmarshalJSON implements custom JSON unmarshaling to parse typed data.
func (r *Result) UnmarshalJSON(b []byte) error {
	var raw resultJSON
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("unmarshaling result: %w", err)
	}
	r.Type = raw.Type
	r.Meta = raw.Meta
	r.rawData = raw.Data
	// Clear any previously-decoded payloads so a reused Result keeps the
	// "exactly one typed pointer is non-nil" invariant.
	r.Checkpoint, r.Commit, r.Session, r.Trail = nil, nil, nil, nil
	r.rawFields = nil

	switch raw.Type {
	case TypeCheckpoint:
		var d CheckpointResult
		if err := json.Unmarshal(raw.Data, &d); err != nil {
			return fmt.Errorf("unmarshaling checkpoint data: %w", err)
		}
		r.Checkpoint = &d
	case TypeCommit:
		var d CommitResult
		if err := json.Unmarshal(raw.Data, &d); err != nil {
			return fmt.Errorf("unmarshaling commit data: %w", err)
		}
		r.Commit = &d
	case TypeSession:
		var d SessionResult
		if err := json.Unmarshal(raw.Data, &d); err != nil {
			return fmt.Errorf("unmarshaling session data: %w", err)
		}
		r.Session = &d
	case TypeTrail:
		var d TrailResult
		if err := json.Unmarshal(raw.Data, &d); err != nil {
			return fmt.Errorf("unmarshaling trail data: %w", err)
		}
		r.Trail = &d
	default:
		// Unknown types (repo, pr): decode the payload once so accessors can
		// read identifying fields without re-parsing per call (the TUI calls
		// them per row per render).
		_ = json.Unmarshal(raw.Data, &r.rawFields) //nolint:errcheck // best-effort; accessors return "" when nil
	}
	return nil
}

// resultField dispatches to the accessor matching the result's type, guarding
// against a nil payload (returns "" for nil or unknown types like repo/pr).
func resultField(r *Result, fromCheckpoint func(*CheckpointResult) string, fromCommit func(*CommitResult) string, fromSession func(*SessionResult) string) string {
	switch r.Type {
	case TypeCheckpoint:
		if r.Checkpoint != nil {
			return fromCheckpoint(r.Checkpoint)
		}
	case TypeCommit:
		if r.Commit != nil {
			return fromCommit(r.Commit)
		}
	case TypeSession:
		if r.Session != nil {
			return fromSession(r.Session)
		}
	}
	return ""
}

// trailField reads a field of a trail result's best-matched Change, or "" for
// any other type or a trail row without Changes.
func (r *Result) trailField(get func(*TrailChange) string) string {
	if r.Type != TypeTrail {
		return ""
	}
	if c := r.Trail.lead(); c != nil {
		return get(c)
	}
	return ""
}

// rawString returns the first non-empty string value among the given keys in
// the raw payload of a result without a typed struct (repo, pr). Returns ""
// for typed results — rawFields is only populated for unknown types — or when
// no key matches.
func (r *Result) rawString(keys ...string) string {
	for _, k := range keys {
		var s string
		if err := json.Unmarshal(r.rawFields[k], &s); err == nil && s != "" {
			return s
		}
	}
	return ""
}

// ResultOrg returns the org for any result type. Repo/PR raw payloads may
// only carry an owner-qualified "fullName"; its owner segment is the org.
func (r *Result) ResultOrg() string {
	if v := resultField(r,
		func(c *CheckpointResult) string { return c.Org },
		func(c *CommitResult) string { return c.Org },
		func(s *SessionResult) string { return s.Org }); v != "" {
		return v
	}
	if v := r.trailField(func(c *TrailChange) string { return c.Org }); v != "" {
		return v
	}
	if v := r.rawString("org"); v != "" {
		return v
	}
	owner, _ := splitFullName(r.rawString("fullName"))
	return owner
}

// ResultRepo returns the bare repo name (no owner) for any result type, so
// callers can join it with ResultOrg without doubling the owner. Repo/PR raw
// payloads carry it under "repo" or "name", or qualified inside "fullName".
func (r *Result) ResultRepo() string {
	if v := resultField(r,
		func(c *CheckpointResult) string { return c.Repo },
		func(c *CommitResult) string { return c.Repo },
		func(s *SessionResult) string { return s.Repo }); v != "" {
		return v
	}
	if v := r.trailField(func(c *TrailChange) string { return c.Repo }); v != "" {
		return v
	}
	if v := r.rawString("repo", "name"); v != "" {
		return v
	}
	_, name := splitFullName(r.rawString("fullName"))
	return name
}

// splitFullName splits an "owner/repo" full name; without a slash the whole
// value is the repo name.
func splitFullName(fullName string) (owner, name string) {
	if i := strings.IndexByte(fullName, '/'); i >= 0 {
		return fullName[:i], fullName[i+1:]
	}
	return "", fullName
}

// ResultBranch returns the branch for any result type. PR raw payloads carry
// the head branch under "headBranch" (searcher.PRResult).
func (r *Result) ResultBranch() string {
	if v := resultField(r,
		func(c *CheckpointResult) string { return c.Branch },
		func(c *CommitResult) string { return c.Branch },
		func(s *SessionResult) string {
			if s.Branch != nil {
				return *s.Branch
			}
			return ""
		}); v != "" {
		return v
	}
	if v := r.trailField(func(c *TrailChange) string { return c.Branch }); v != "" {
		return v
	}
	return r.rawString("headBranch")
}

// ResultCreatedAt returns the createdAt for any result type.
func (r *Result) ResultCreatedAt() string {
	if v := resultField(r,
		func(c *CheckpointResult) string { return c.CreatedAt },
		func(c *CommitResult) string { return c.CreatedAt },
		func(s *SessionResult) string { return s.CreatedAt }); v != "" {
		return v
	}
	if v := r.trailField(func(c *TrailChange) string { return c.CreatedAt }); v != "" {
		return v
	}
	return r.rawString("createdAt")
}

// ResultAuthor returns the display author for any result type. PR raw payloads
// carry the author login under "userLogin" (searcher.PRResult).
func (r *Result) ResultAuthor() string {
	if v := resultField(r,
		func(c *CheckpointResult) string {
			if c.AuthorUsername != nil && *c.AuthorUsername != "" {
				return *c.AuthorUsername
			}
			return c.Author
		},
		func(c *CommitResult) string {
			if c.AuthorUsername != nil && *c.AuthorUsername != "" {
				return *c.AuthorUsername
			}
			return c.Author
		},
		func(s *SessionResult) string {
			if s.AuthorUsername != nil {
				return *s.AuthorUsername
			}
			return ""
		}); v != "" {
		return v
	}
	if v := r.trailField(func(c *TrailChange) string { return c.Author.Login }); v != "" {
		return v
	}
	return r.rawString("userLogin")
}

// ResultID returns the primary ID for any result type. Types without a typed
// struct (repo, pr) fall back to the "id" field of the raw payload; for a repo
// row that is the placement ULID query-serve keys the namespace on (ENT-1912,
// entire-search#198), the same identifier the repo index and the `repo` filter
// use.
func (r *Result) ResultID() string {
	if id := resultField(r,
		func(c *CheckpointResult) string { return c.ID },
		func(c *CommitResult) string { return c.CommitSHA },
		func(s *SessionResult) string {
			if s.SessionID != "" {
				return s.SessionID
			}
			return s.MatchedCheckpointID // server-folded legacy session (ENT-1595)
		}); id != "" {
		return id
	}
	if r.Type == TypeTrail && r.Trail != nil && r.Trail.ProjectTrail != nil && r.Trail.ProjectTrail.ID != "" {
		return r.Trail.ProjectTrail.ID
	}
	if id := r.trailField(func(c *TrailChange) string { return c.ID }); id != "" {
		return id
	}
	return r.rawString("id")
}

// DedupID is the identity used to collapse cross-cell duplicates. It matches
// ResultID except for the id types that can REPEAT across repos, which it
// repo-qualifies so two repos' rows sharing an id don't collide in the deduper
// and drop a valid result:
//   - a raw checkpoint id, and the checkpoint id a server-folded legacy session
//     (ENT-1595) falls back to — checkpoint ids are a mixed space (legacy 12-hex
//     ids repeat across repos; newer ULIDs are global), so qualifying by repo is
//     safe for both and necessary for the legacy half;
//   - a commit SHA — globally unique as a content address, but the SAME commit
//     legitimately lives in many repos (a fork and its upstream), so a bare SHA
//     would drop one repo's hit for every shared commit.
//
// Repo ULIDs and real session ids are globally unique, so they pass through.
// Mirrors of the SAME repo still carry the same org/repo and collapse correctly.
// ResultID stays the raw, machine-lookup id for display.
func (r *Result) DedupID() string {
	switch r.Type {
	case TypeCheckpoint:
		if r.Checkpoint != nil && r.Checkpoint.ID != "" {
			return repoQualifiedKey(r.Checkpoint.Org, r.Checkpoint.Repo, r.Checkpoint.ID)
		}
	case TypeCommit:
		if r.Commit != nil && r.Commit.CommitSHA != "" {
			return repoQualifiedKey(r.Commit.Org, r.Commit.Repo, r.Commit.CommitSHA)
		}
	case TypeSession:
		if r.Session != nil && r.Session.SessionID == "" && r.Session.MatchedCheckpointID != "" {
			return repoQualifiedKey(r.Session.Org, r.Session.Repo, r.Session.MatchedCheckpointID)
		}
	}
	return r.ResultID()
}

// repoQualifiedKey namespaces a repo-scoped (or repo-shared) id by its repo.
// org/repo are lowercased because the same repo can reach different cells under
// different casing (git remote entireio/CLI vs repo index entireio/cli — see
// resolveRepoFilters), and a casing skew would otherwise leak a duplicate.
func repoQualifiedKey(org, repo, id string) string {
	return strings.ToLower(org) + "\x00" + strings.ToLower(repo) + "\x00" + id
}

// ResultTitle returns the primary display text for any result type. Repo/PR
// raw payloads identify themselves via "title", "name", or "fullName".
func (r *Result) ResultTitle() string {
	if v := resultField(r,
		func(c *CheckpointResult) string {
			// Prefer the commit title over the prompt; fall back to the prompt
			// for uncommitted checkpoints. The full prompt remains in the detail view.
			if c.CommitSubject != nil && *c.CommitSubject != "" {
				return *c.CommitSubject
			}
			if c.CommitMessage != nil && *c.CommitMessage != "" {
				return *c.CommitMessage
			}
			return c.Prompt
		},
		func(c *CommitResult) string {
			if c.CommitSubject != "" {
				return c.CommitSubject
			}
			return c.CommitMessage
		},
		func(s *SessionResult) string { return s.DisplayName }); v != "" {
		return v
	}
	// A Trail row is titled by its parent Trail; a Change with no parent (or
	// whose parent title was withheld) by the Change itself.
	if r.Type == TypeTrail && r.Trail != nil && r.Trail.ProjectTrail != nil && r.Trail.ProjectTrail.Title != "" {
		return r.Trail.ProjectTrail.Title
	}
	if v := r.trailField(func(c *TrailChange) string { return c.Title }); v != "" {
		return v
	}
	return r.rawString("title", "name", "fullName")
}

// ResultCheckpointCount returns the indexed checkpoint count for raw-payload
// repo rows (searcher.RepoResult), 0 elsewhere.
func (r *Result) ResultCheckpointCount() int {
	var n int
	if err := json.Unmarshal(r.rawFields["checkpointCount"], &n); err != nil {
		return 0
	}
	return n
}

// TypeCounts holds per-type result counts.
type TypeCounts struct {
	Repos       int `json:"repos"`
	Checkpoints int `json:"checkpoints"`
	Commits     int `json:"commits"`
	PRs         int `json:"prs"`
	Sessions    int `json:"sessions"`
	// Trails is present only when trails were requested and served, so
	// responses without trails keep their shape.
	Trails *int `json:"trails,omitempty"`
}

// Timing holds search performance timing data.
type Timing struct {
	TotalMs            *float64 `json:"total_ms"`
	KeywordMs          *float64 `json:"keyword_ms"`
	EmbeddingMs        *float64 `json:"embedding_ms"`
	VectorMs           *float64 `json:"vector_ms"`
	RerankMs           *float64 `json:"rerank_ms"`
	FanoutMs           *float64 `json:"fanout_ms"`
	SessionHydrationMs *float64 `json:"session_hydration_ms"`
}

// Response is the search service response.
type Response struct {
	Results  []Result    `json:"results"`
	Total    int         `json:"total"`
	Page     int         `json:"page"`
	Error    string      `json:"error,omitempty"`
	Timing   *Timing     `json:"timing,omitempty"`
	Reranked *bool       `json:"reranked,omitempty"`
	Counts   *TypeCounts `json:"counts,omitempty"`

	// Completeness metadata, same names and semantics as the BFF's merged
	// response (entire.io api/src/routes/search.ts mergeCellResponses) so web
	// and CLI surface identical signals (ENT-1777). Parsed from each cell and
	// re-synthesized by the CLI's own merge.
	Partial            bool            `json:"partial,omitempty"`
	Truncated          bool            `json:"truncated,omitempty"`
	CoverageIncomplete bool            `json:"coverage_incomplete,omitempty"`
	TruncatedTypes     map[string]bool `json:"truncated_types,omitempty"`
	CountsLowerBound   map[string]bool `json:"counts_lower_bound,omitempty"`

	// Grouping is "page" when trail results were served: a Trail's matched
	// Changes are grouped under it within the returned page only. Empty when
	// trails were not requested or the server has trail search off.
	Grouping string `json:"grouping,omitempty"`

	// TrailsUnavailable marks a 200 from a server that dropped a requested
	// trails type because it has trail search off. Never on the wire.
	TrailsUnavailable bool `json:"-"`

	// Warnings are client-side completeness notes (e.g. a truncated repo
	// index or a failed region in a cross-cell fan-out) surfaced to the user
	// on stderr. Never part of the wire format.
	Warnings []string `json:"-"`
}

// Config holds the configuration for a search request.
type Config struct {
	// Forge, Owner, and Repo name the current repository for the default
	// (single-repo) scope. Forge is the entire:// path token ("gh", "et");
	// empty means the origin's forge is unknown and the bare pair is used.
	Forge    string
	Owner    string
	Repo     string
	Repos    []string
	AllRepos bool // When true, search all accessible repos (no repo scoping)
	Query    string
	Limit    int
	Author   string // Filter by author name
	Date     string // Filter by time period: "week" or "month"
	Branch   string // Filter by branch name
	Page     int    // 1-based page number (0 means omit, API defaults to 1)

	// Types limits the result types (repos, checkpoints, commits, prs,
	// sessions, trails); empty asks for every type, trails included (see
	// requestTypes).
	Types []string
	// TrailStatuses is a trail-only filter on the parent Trail's status (open,
	// closed); the server refuses it unless the types sent include trails.
	TrailStatuses []string
}

// requestTypes is the types list sent to the search service: the caller's
// list, or every type including trails. The service's own default leaves
// trails out.
func (c Config) requestTypes() []string {
	if len(c.Types) > 0 {
		return c.Types
	}
	return searchTypes
}

// WantsTrails reports whether the caller named trails in Types. Only then is a
// server with trail search off reported: a default search that also gets
// trails says nothing when that server leaves them out.
func (c Config) WantsTrails() bool {
	return slices.Contains(c.Types, TypesTrails)
}

// hasTrailFilters reports whether any trail-only filter is set.
func (c Config) hasTrailFilters() bool {
	return len(c.TrailStatuses) > 0
}

// ScopeSlugs resolves the repo scope of a search: the explicit repo filters
// (an explicit owner/name filter always scopes the search, even when
// --all-repos is also set — the more specific filter wins), else allRepos for
// an unfiltered repo:* / --all-repos search, else the current-repo default.
// slugs empty with allRepos false means no scope could be determined.
func (c Config) ScopeSlugs() (slugs []string, allRepos bool) {
	for _, repo := range c.Repos {
		if repo != AllReposFilter {
			slugs = append(slugs, repo)
		}
	}
	if len(slugs) > 0 {
		return slugs, false
	}
	if c.AllRepos || (len(c.Repos) == 1 && c.Repos[0] == AllReposFilter) {
		return nil, true
	}
	if c.Owner != "" && c.Repo != "" {
		// Keep the forge on the default slug: the control plane reads a bare
		// owner/repo as "either forge", so a native repo and a same-named
		// GitHub mirror would otherwise both match.
		slug := c.Owner + "/" + c.Repo
		if c.Forge != "" {
			slug = c.Forge + "/" + slug
		}
		return []string{slug}, false
	}
	return nil, false
}

// HasFilters reports whether any filter fields are set on the config.
func (c Config) HasFilters() bool {
	return c.Author != "" || c.Date != "" || c.Branch != "" || len(c.Repos) > 0 || c.AllRepos || c.hasTrailFilters()
}

// ParsedInput holds the parsed query and optional filters extracted from search input.
type ParsedInput struct {
	Query  string
	Author string
	Date   string
	Branch string
	Repos  []string
}

// ParseSearchInput extracts filter prefixes from raw input.
// Supports quoted values for single-value filters, for example: author:"alice smith".
// Remaining tokens become the query.
func ParseSearchInput(raw string) ParsedInput {
	var p ParsedInput
	var queryParts []string

	tokens := tokenizeInput(raw)
	for _, tok := range tokens {
		switch {
		case strings.HasPrefix(tok, "author:"):
			p.Author = strings.Trim(tok[len("author:"):], "\"")
		case strings.HasPrefix(tok, "date:"):
			p.Date = strings.Trim(tok[len("date:"):], "\"")
		case strings.HasPrefix(tok, "branch:"):
			p.Branch = strings.Trim(tok[len("branch:"):], "\"")
		case strings.HasPrefix(tok, "repo:"):
			p.Repos = AppendUnique(p.Repos, parseListFilter(strings.TrimPrefix(tok, "repo:"))...)
		default:
			queryParts = append(queryParts, tok)
		}
	}

	p.Query = strings.Join(queryParts, " ")
	return p
}

// tokenizeInput splits input on whitespace but respects quoted values after filter prefixes.
// Example: `author:"alice smith" fix bug` → ["author:\"alice smith\"", "fix", "bug"]
func tokenizeInput(s string) []string {
	var tokens []string
	i := 0
	s = strings.TrimSpace(s)
	for i < len(s) {
		// Skip whitespace
		for i < len(s) && s[i] == ' ' {
			i++
		}
		if i >= len(s) {
			break
		}

		start := i

		// Look ahead: is this a prefix:"quoted" token?
		if colonIdx := strings.Index(s[i:], ":\""); colonIdx >= 0 && !strings.Contains(s[i:i+colonIdx], " ") {
			// Found prefix:" — scan to closing quote
			quoteStart := i + colonIdx + 2
			endQuote := strings.IndexByte(s[quoteStart:], '"')
			if endQuote >= 0 {
				i = quoteStart + endQuote + 1
				tokens = append(tokens, s[start:i])
				continue
			}
		}

		// Regular token: advance to next space
		for i < len(s) && s[i] != ' ' {
			i++
		}
		tokens = append(tokens, s[start:i])
	}
	return tokens
}

func parseListFilter(raw string) []string {
	if raw == "" {
		return nil
	}

	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		value := strings.Trim(strings.TrimSpace(part), "\"")
		if value == "" {
			continue
		}
		values = append(values, value)
	}

	return values
}

// ValidateRepoFilters ensures each repo filter matches backend semantics.
// Multiple explicit repo filters are accepted: the v4 query-serve path resolves
// each and fans out across the cells hosting them, mirroring code search.
func ValidateRepoFilters(repos []string) error {
	for _, repo := range repos {
		if !isValidRepoFilter(repo) {
			return fmt.Errorf(
				"invalid repo filter %q: expected owner/name, gh/owner/repo, a repo ULID, or *; if you meant all repos, quote the asterisk: --repo '*'",
				repo,
			)
		}
	}
	return nil
}

// isValidRepoFilter reports whether repo is a filter shape the search backends
// can resolve. It accepts every form the CLI help advertises and that the
// resolvers handle downstream — a bare owner/name slug, a prefixed path
// (gh/owner/repo, et/proj/repo, git/owner/repo), a raw repo ULID, or the
// all-repos wildcard — so validation never rejects a filter the semantic v4
// lookup (lookupFilter) or code-search resolver (resolveRepoFilters) would
// otherwise resolve. It still rejects obvious mistakes like a bare filename.
func isValidRepoFilter(repo string) bool {
	if repo == AllReposFilter {
		return true
	}
	if repo == "" || strings.Contains(repo, " ") {
		return false
	}
	// Raw repo ULID: the v4 route keys on ULIDs and lookupFilter matches a
	// prefix-less token against repo IDs.
	if _, err := ulid.Parse(repo); err == nil {
		return true
	}
	// A slug or prefixed path: owner/name or <prefix>/owner/repo. Every
	// path segment must be non-empty.
	parts := strings.Split(repo, "/")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
	}
	return true
}

// AppendUnique appends values to existing, skipping any already present, and
// returns the result. Order is preserved (first occurrence wins).
func AppendUnique(existing []string, values ...string) []string {
	if len(values) == 0 {
		return existing
	}

	seen := make(map[string]struct{}, len(existing)+len(values))
	for _, value := range existing {
		seen[value] = struct{}{}
	}
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		existing = append(existing, value)
	}

	return existing
}

// CellV4 performs a v4 query-serve search against a single entire-api
// cell, via the pre-authenticated client (bearer = jurisdictional identity
// token; host = the cell). repoIDs are repo ULIDs to scope to (the v4 route is
// per-repo and keys on ULIDs, not owner/name slugs); an empty repoIDs means
// "every repo the caller can access in this cell" — query-serve fans out across
// those namespaces itself. The cross-cell fan-out and merge live in the cli
// layer (mirroring code search), so this is the single-cell primitive it calls.
func CellV4(ctx context.Context, client *api.Client, cfg Config, repoIDs []string) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()

	q := url.Values{}
	q.Set("q", cfg.Query)
	filtered := false
	for _, id := range repoIDs {
		if id != "" {
			q.Add("repo", id)
			filtered = true
		}
	}
	addCommonSearchParams(q, cfg)

	status, body, err := getWithBackoff(ctx, client, v4ServicePath+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		// Two distinct 404s share this status. A JSON error body is
		// query-serve answering through the gateway: the route exists but the
		// repo filter matched nothing because query-serve has not indexed it.
		// A plain "404 page not found" is the
		// gateway itself: no semantic-search route, query-serve not deployed
		// in this cell. Deployed cells answer unfiltered searches of unknown
		// repos with an empty 200, so the split is unambiguous. The
		// repo-filter-miss reading only holds when a filter was actually sent
		// — an unfiltered call named no repo to blame, so its JSON 404
		// (whatever produced it) degrades to the ErrCellUnavailable fail-safe.
		var errResp struct {
			Error string `json:"error"`
		}
		if filtered && json.Unmarshal(body, &errResp) == nil && errResp.Error != "" {
			// Wrap rather than return the bare sentinel so the server's own
			// message survives into debug logs; errors.Is still matches.
			return nil, fmt.Errorf("%w: %s", ErrRepoFilterUnmatched, errResp.Error)
		}
		return nil, ErrCellUnavailable
	}
	resp, err := parseSearchResponse(status, body)
	if cfg.WantsTrails() {
		return classifyTrailsOff(resp, err)
	}
	return resp, err
}

// ErrTrailSearchUnavailable reports that a cell's search service does not
// know the trails type (trail search is off there). Only returned when the
// request named trails.
var ErrTrailSearchUnavailable = errors.New("trail search is not enabled on the search service")

// classifyTrailsOff recognises the two answers a server with trail search off
// gives a request naming trails: a 400 refusing the types list when trails
// was its only known entry (the cli validated every other entry, so an
// "invalid types" refusal can only mean trails is unknown), and a 200 that
// silently dropped trails, which is told apart by the missing grouping a
// trail-serving response always carries.
func classifyTrailsOff(resp *Response, err error) (*Response, error) {
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(statusErr.Message, "invalid types") {
		return nil, fmt.Errorf("%w: %s", ErrTrailSearchUnavailable, statusErr.Message)
	}
	if err == nil && resp.Grouping == "" {
		resp.TrailsUnavailable = true
	}
	return resp, err
}

// Shed-retry policy for a 429 from query-serve's admission gate (entire-search
// trail 208). The gate sheds a search only when the pod's in-flight budget has
// stayed full past its own two-second wait, or the caller already holds its
// per-account share — the shape of an agent's parallel fan-out, which is what
// this client is to the server. A couple of short, bounded retries ride out
// the burst; anything longer belongs to the caller. The cell gateway forwards
// the 429 and its Retry-After verbatim.
const (
	shedMaxRetries      = 2
	shedRetryAfterLimit = 5 // seconds; larger server hints are capped, not obeyed
)

// shedBackoffUnit is one second of Retry-After; tests shrink it.
var shedBackoffUnit = time.Second

// getWithBackoff issues the GET, retrying a 429 up to shedMaxRetries times
// after sleeping for the server's Retry-After (capped) or one backoff unit,
// within ctx. It returns the final status and the body read in full (bounded)
// so the caller can classify any status. Statuses other than 429 are returned
// on the first attempt.
func getWithBackoff(ctx context.Context, client *api.Client, path string) (status int, body []byte, err error) {
	for attempt := 0; ; attempt++ {
		resp, err := client.Get(ctx, path)
		if err != nil {
			return 0, nil, fmt.Errorf("calling search service: %w", err)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if err != nil {
			return 0, nil, fmt.Errorf("reading response: %w", err)
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= shedMaxRetries {
			return resp.StatusCode, body, nil
		}
		timer := time.NewTimer(jitter(shedBackoff(resp.Header.Get("Retry-After"))))
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, nil, fmt.Errorf("calling search service: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

// shedBackoff turns a Retry-After header (seconds; the only form query-serve
// sends) into a wait, defaulting when absent or unparsable and capping a
// server hint so a misconfigured gate cannot park the CLI for a minute.
func shedBackoff(retryAfter string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(retryAfter))
	if err != nil || secs < 1 {
		return shedBackoffUnit
	}
	if secs > shedRetryAfterLimit {
		secs = shedRetryAfterLimit
	}
	return time.Duration(secs) * shedBackoffUnit
}

// jitter spreads d uniformly over [d/2, 3d/2): an agent's parallel fan-out is
// shed in one burst, and identical waits would bring every retry back in one
// burst too.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return d/2 + rand.N(d) //nolint:gosec // jitter, not security-sensitive
}

// addCommonSearchParams sets the query params other than the repo scoping
// (repo IDs are added by CellV4's caller). types is always sent: the
// caller's list, or every type including trails (requestTypes).
func addCommonSearchParams(q url.Values, cfg Config) {
	if cfg.Limit > 0 {
		q.Set("limit", strconv.Itoa(cfg.Limit))
	}
	if cfg.Author != "" {
		q.Set("author", cfg.Author)
	}
	if cfg.Date != "" {
		q.Set("date", cfg.Date)
	}
	if cfg.Branch != "" {
		q.Set("branch", cfg.Branch)
	}
	if cfg.Page > 0 {
		q.Set("page", strconv.Itoa(cfg.Page))
	}
	q.Set("types", strings.Join(cfg.requestTypes(), ","))
	for _, st := range cfg.TrailStatuses {
		q.Add("trail_status", st)
	}
}

// parseSearchResponse decodes a search response body, preserving the
// long-standing error wording so callers (and error-message assertions) are
// unchanged.
func parseSearchResponse(statusCode int, body []byte) (*Response, error) {
	if statusCode != http.StatusOK {
		var errResp struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errResp) == nil && errResp.Error != "" {
			return nil, &HTTPStatusError{StatusCode: statusCode, Message: fmt.Sprintf("search service error (%d): %s", statusCode, errResp.Error)}
		}
		return nil, &HTTPStatusError{StatusCode: statusCode, Message: fmt.Sprintf("search service returned %d: %s", statusCode, string(body))}
	}

	var result Response
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, &MalformedResponseError{Message: "unexpected response from search service: " + string(body)}
	}

	if result.Error != "" {
		return nil, &MalformedResponseError{Message: "search service error: " + result.Error}
	}

	return &result, nil
}
