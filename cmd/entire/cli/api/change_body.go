package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// ChangeDescriptionMaxBytes is the largest Markdown description entire-api
// accepts on a Change's body route. The server converts it to its editor
// document and checks that size too, so this is only the first refusal.
const ChangeDescriptionMaxBytes = 100_000

// ChangeBodyPutRequest replaces a Change's own description. It is the
// Change's editor document, not the parent Trail's intent. Markdown is always
// sent, so an empty string clears the description.
type ChangeBodyPutRequest struct {
	Markdown string `json:"markdown"`
	// Overwrite replaces a non-empty description without If-Match.
	Overwrite bool `json:"overwrite,omitempty"`
}

// ChangeBodyDocument is a Change's description document as the repository
// Change routes serve it: the detail read's body_document and the body PUT's
// response.
type ChangeBodyDocument struct {
	ID            string          `json:"id,omitempty"`
	DocumentKey   string          `json:"document_key,omitempty"`
	SchemaVersion int             `json:"schema_version,omitempty"`
	ContentJSON   json.RawMessage `json:"content_json,omitempty"`
	TextSnapshot  string          `json:"text_snapshot"`
	UpdatedAt     string          `json:"updated_at,omitempty"`
	// ETag is what the body route's If-Match compares. Empty when the
	// Change has no description document yet.
	ETag string `json:"etag,omitempty"`
}

// changeDetailBody is the part of the repository Change detail read that
// carries its description.
type changeDetailBody struct {
	Number       int                 `json:"number"`
	BodyDocument *ChangeBodyDocument `json:"body_document"`
}

// ChangeBodyPath is the description route of a Change on the repository-ID
// route: /api/v1/repos/{repo_id}/changes/{number}/body. repo_id is the
// repository's public ID (repo_<group ULID>). The route rejects a bare
// placement ID, and repo_<placement ULID> would name another repository, so
// anything else is refused before a request is sent.
func ChangeBodyPath(repoID string, number int) (string, error) {
	repoID = strings.TrimSpace(repoID)
	if !IsPublicRepoID(repoID) {
		return "", fmt.Errorf("change description needs the repository's public ID (repo_<group ULID>), not %q; resolve the placement's repoGroupId through Core", repoID)
	}
	path, err := changeNumberPath(repoID, number)
	if err != nil {
		return "", err
	}
	return path + "/body", nil
}

// IsPublicRepoID reports whether id is a public repository ID: repo_
// followed by a 26-character Crockford ULID. A bare placement ULID is not.
func IsPublicRepoID(id string) bool {
	group, ok := strings.CutPrefix(id, "repo_")
	if !ok || len(group) != 26 || group[0] < '0' || group[0] > '7' {
		return false
	}
	for _, r := range strings.ToUpper(group) {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'A' && r <= 'Z' && r != 'I' && r != 'L' && r != 'O' && r != 'U':
		default:
			return false
		}
	}
	return true
}

// changeNumberPath is one Change on the repository-ID route.
func changeNumberPath(repoID string, number int) (string, error) {
	base, err := RepoChangesPath(repoID)
	if err != nil {
		return "", err
	}
	if number <= 0 {
		return "", errors.New("a positive change number is required")
	}
	return base + "/" + strconv.Itoa(number), nil
}

// ChangeBody reads a Change's description from its repository detail route.
// A Change without a description document returns an empty document.
func (c *Client) ChangeBody(ctx context.Context, repoID string, number int) (*ChangeBodyDocument, error) {
	path, err := changeNumberPath(repoID, number)
	if err != nil {
		return nil, err
	}
	resp, err := c.Get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("read change description: %w", err)
	}
	defer resp.Body.Close()
	if err := CheckResponse(resp); err != nil {
		return nil, fmt.Errorf("read change description: %w", err)
	}
	var detail changeDetailBody
	if err := DecodeJSON(resp, &detail); err != nil {
		return nil, fmt.Errorf("read change description: %w", err)
	}
	if detail.Number != number {
		return nil, fmt.Errorf("read change description: response names change %d, not %d", detail.Number, number)
	}
	if detail.BodyDocument == nil {
		return &ChangeBodyDocument{}, nil
	}
	return detail.BodyDocument, nil
}

// PutChangeBody replaces a Change's description. ifMatch, when set, makes the
// write conditional on the document's current ETag. It returns the saved
// document; its ETag prefers the response header, which is what a later
// If-Match compares. A refusal wraps *HTTPError: 409 when the description is
// not empty and neither ifMatch nor Overwrite was given, 412 when ifMatch no
// longer matches.
func (c *Client) PutChangeBody(ctx context.Context, repoID string, number int, req ChangeBodyPutRequest, ifMatch string) (*ChangeBodyDocument, error) {
	path, err := ChangeBodyPath(repoID, number)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal change description: %w", err)
	}
	headers := http.Header{}
	if ifMatch = strings.TrimSpace(ifMatch); ifMatch != "" {
		headers.Set("If-Match", ifMatch)
	}
	resp, err := c.do(ctx, http.MethodPut, path, bytes.NewReader(data), headers)
	if err != nil {
		return nil, fmt.Errorf("set change description: %w", err)
	}
	defer resp.Body.Close()
	if err := CheckResponse(resp); err != nil {
		return nil, fmt.Errorf("set change description: %w", err)
	}
	var doc ChangeBodyDocument
	if err := DecodeJSON(resp, &doc); err != nil {
		return nil, fmt.Errorf("set change description: %w", err)
	}
	if tag := strings.TrimSpace(resp.Header.Get("ETag")); tag != "" {
		doc.ETag = tag
	}
	return &doc, nil
}
