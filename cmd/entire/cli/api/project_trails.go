package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// TrailParentReference is navigation returned by repository Change reads.
// Absence can mean inaccessible or unresolved, not necessarily parentless.
// Path is relative to the PROJECT cell, never the repository's cell.
type TrailParentReference struct {
	ID                    string `json:"id"`
	Number                int    `json:"number"`
	ProjectID             string `json:"project_id"`
	Host                  string `json:"host"`
	Project               string `json:"project"`
	Path                  string `json:"path"`
	Jurisdiction          string `json:"jurisdiction"`
	PrimaryProcessingCell string `json:"primary_processing_cell"`
	URL                   string `json:"url,omitempty"`
}

// ProjectTrail is project intent, separate from branch-backed TrailResource.
// Changes is absent from list responses. A detail is potentially access-filtered;
// neither its changes nor its repoIds are an authoritative complete inventory.
type ProjectTrail struct {
	Project   *TrailProject `json:"project,omitempty"`
	GroupKey  string        `json:"groupKey,omitempty"`
	ID        string        `json:"id"`
	ProjectID string        `json:"projectId"`
	Number    int           `json:"number"`
	URL       string        `json:"url,omitempty"`
	Title     string        `json:"title"`
	Body      string        `json:"body"` // Trail intent; keep the CLI JSON key stable.
	Status    string        `json:"status"`
	// Phase is derived by the server on read (planning, building, complete,
	// closed); it complements Status rather than replacing it.
	Phase              string          `json:"phase,omitempty"`
	Metadata           map[string]any  `json:"metadata"`
	Type               string          `json:"type"`
	Priority           string          `json:"priority"`
	Assignees          []string        `json:"assignees"`
	AssigneeAccountIDs []*string       `json:"assigneeAccountIds"`
	RepositoryIDs      []string        `json:"repoIds"`
	AuthorAccountID    string          `json:"authorAccountId"`
	CreatedAt          time.Time       `json:"createdAt"`
	LastActivityAt     time.Time       `json:"lastActivityAt,omitzero"`
	ClosedAt           *time.Time      `json:"closedAt"`
	Changes            []ChangeSummary `json:"changes,omitempty"`
	IsPossiblyPartial  bool            `json:"isPossiblyPartial,omitempty"`
}

// UnmarshalJSON accepts intent from newer cells without changing the CLI's
// JSON output. An explicit empty intent wins over a stale legacy body.
func (t *ProjectTrail) UnmarshalJSON(data []byte) error {
	type fields ProjectTrail
	wire := struct {
		*fields

		Intent *string `json:"intent"`
	}{fields: (*fields)(t)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("decode project trail fields: %w", err)
	}
	t.Body = ProjectTrailIntentText(wire.Intent, t.Body)
	return nil
}

// ProjectTrailIntentText picks the canonical narrative from a cell response.
// A nil intent means the cell did not supply it; an empty string is intentional.
func ProjectTrailIntentText(intent *string, body string) string {
	if intent != nil {
		return *intent
	}
	return body
}

type ChangeSummary struct {
	ID           string `json:"id"`
	RepositoryID string `json:"repositoryId"`
	Repository   string `json:"repository"`
	Branch       string `json:"branch"`
	// Base is the branch the change merges into; empty from a server that
	// does not report it.
	Base           string    `json:"base,omitempty"`
	Number         int       `json:"number"`
	Title          string    `json:"title"`
	Status         string    `json:"status"`
	HasCodeChanges bool      `json:"hasCodeChanges"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// TrailProject is project navigation returned by detail reads. List items
// need not carry it: the collection is already addressed by projectId.
type TrailProject struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	Jurisdiction string `json:"jurisdiction"`
	Reference    struct {
		Forge   string `json:"forge"`
		Project string `json:"project"`
	} `json:"reference"`
	Capabilities struct {
		CanManageTrails bool `json:"canManageTrails"`
	} `json:"capabilities"`
}

type ProjectTrailGroupTotal struct {
	Rank       int    `json:"rank"`
	Key        string `json:"key"`
	Label      string `json:"label"`
	TotalCount int    `json:"totalCount"`
}

type ProjectTrailPageGroup struct {
	ProjectTrailGroupTotal

	ItemCount int `json:"itemCount"`
}

// ProjectTrailListResponse is the single-project GET /api/v1/trails response.
// Preserve server counts and the opaque project/filter-bound continuation token.
type ProjectTrailListResponse struct {
	Items         []ProjectTrail           `json:"items"`
	NextPageToken *string                  `json:"nextPageToken"`
	Groups        []ProjectTrailPageGroup  `json:"groups,omitempty"`
	GroupTotals   []ProjectTrailGroupTotal `json:"groupTotals,omitempty"`
	GroupBy       string                   `json:"groupBy,omitempty"`
	Jurisdiction  string                   `json:"jurisdiction,omitempty"`
	Capabilities  map[string]bool          `json:"capabilities,omitempty"`
}

// ProjectTrailCreateRequest sends intent as body so older cells can still
// accept it. ProjectTrailUpdateRequest uses the same wire key.
type ProjectTrailCreateRequest struct {
	Title         string                `json:"title"`
	Body          string                `json:"body,omitempty"`
	Status        string                `json:"status,omitempty"`
	Type          string                `json:"type,omitempty"`
	Priority      string                `json:"priority,omitempty"`
	Assignees     []string              `json:"assignees,omitempty"`
	RepositoryIDs []string              `json:"repoIds,omitempty"`
	Changes       []ChangeCreateRequest `json:"changes,omitempty"`
}

// ChangeCreateRequest places a branch: its title is the branch name, and the
// intent, type, priority, and assignees belong to the project trail.
type ChangeCreateRequest struct {
	RepositoryID string `json:"repositoryId"`
	Title        string `json:"title"`
	BranchName   string `json:"branchName,omitempty"`
	BranchAction string `json:"branchAction,omitempty"`
	Base         string `json:"base,omitempty"`
	Status       string `json:"status,omitempty"`
}

type ChangeCreateResponse struct {
	ID           string `json:"id"`
	TrailID      string `json:"trailId"`
	RepositoryID string `json:"repositoryId"`
}

// ChangeResource is a repository Change read through its owning project trail:
// the branch-backed TrailResource plus the containment that route asserts.
type ChangeResource struct {
	TrailResource

	TrailID      string `json:"trailId"`
	RepositoryID string `json:"repositoryId"`
}

// ProjectTrailUpdateRequest can update intent and metadata atomically.
// Pointers preserve explicit clears, unlike omitempty on a plain string/slice.
type ProjectTrailUpdateRequest struct {
	Title     *string   `json:"title,omitempty"`
	Body      *string   `json:"body,omitempty"`
	Status    *string   `json:"status,omitempty"`
	Type      *string   `json:"type,omitempty"`
	Priority  *string   `json:"priority,omitempty"`
	Assignees *[]string `json:"assignees,omitempty"`
}

// ProjectTrailRequest decodes the unwrapped project API response and preserves
// the HTTP ETag (timestamp text in the body loses precision). It never retries
// writes or downgrades a failed conditional write to an unconditional one.
func (c *Client) ProjectTrailRequest(ctx context.Context, method, path string, body any, headers http.Header, out any) (string, error) {
	// A nil reader, not an empty one: the client declares a JSON Content-Type
	// for any non-nil body, which a bodyless GET or DELETE must not carry.
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return "", fmt.Errorf("encode project trail request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	resp, err := c.Request(ctx, method, path, headers, reader)
	if err != nil {
		return "", fmt.Errorf("project trail request: %w", err)
	}
	defer resp.Body.Close()
	if err := CheckResponse(resp); err != nil {
		if IsHTTPErrorStatus(err, http.StatusPreconditionFailed) {
			return "", errors.New("project trail changed since it was read; read it again before retrying")
		}
		return "", fmt.Errorf("project trail request: %w", err)
	}
	if out != nil {
		if err := DecodeJSON(resp, out); err != nil {
			return "", fmt.Errorf("decode project trail: %w", err)
		}
	}
	return resp.Header.Get("ETag"), nil
}
