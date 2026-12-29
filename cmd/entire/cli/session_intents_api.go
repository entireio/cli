package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
)

// entire-api's session intent routes (its docs/session-intents.md). One row
// per (repo, agent, agent session ID) lives in the repo's processing cell; the
// agent is the registry name (such as claude-code) and the session ID is the
// agent's own.
//
//	POST /api/v0/repos/{repo_id}/session-intents/{agent}/{session_id}
//	GET  /api/v0/repos/{repo_id}/session-intents
//
// A POST keeps every field it leaves out, so an empty body is a "still here".
// Every POST carries an Idempotency-Key: a retry resends the same key and the
// same body and changes nothing, while the same key with another body is a 409.
const sessionIntentsAPIPrefix = "/api/v0/repos/"

// sessionIntentMaxRunes is entire-api's limit on an intent, in characters.
const sessionIntentMaxRunes = 200

// sessionIntentListMaxPages bounds how many pages one list reads, so a server
// that keeps returning a cursor cannot keep the command running.
const sessionIntentListMaxPages = 50

// errSessionIntentsUnsupported is a 404 from the list route: the cell does not
// serve session intents yet.
var errSessionIntentsUnsupported = errors.New("this Entire server does not support session intents yet")

// sessionIntentSet is the POST body. Branch goes only with an intent, which
// entire-api saves it with.
type sessionIntentSet struct {
	Intent   string     `json:"intent,omitempty"`
	IntentAt *time.Time `json:"intent_at,omitempty"`
	Branch   string     `json:"branch,omitempty"`
	EndedAt  *time.Time `json:"ended_at,omitempty"`
}

// sessionIntentRow is one row of the list.
type sessionIntentRow struct {
	Agent      string              `json:"agent"`
	SessionID  string              `json:"session_id"`
	Owner      *sessionIntentOwner `json:"owner,omitempty"`
	Intent     string              `json:"intent,omitempty"`
	IntentAt   time.Time           `json:"intent_at"`
	Branch     string              `json:"branch,omitempty"`
	LastSeenAt time.Time           `json:"last_seen_at"`
	// Status is "active" (seen within the hour) or "idle"; an older server
	// sends none. Only --json shows it.
	Status string `json:"status,omitempty"`
}

// sessionIntentOwner is the part of entire-api's contributor identity the
// list shows. AccountID is the sub claim of the token that first wrote the
// session; --json leaves it out. Username is the Entire username, set once the
// account claims one.
type sessionIntentOwner struct {
	AccountID   string                     `json:"account_id,omitempty"`
	Username    string                     `json:"username,omitempty"`
	DisplayName string                     `json:"display_name,omitempty"`
	Handles     []sessionIntentOwnerHandle `json:"handles,omitempty"`
}

type sessionIntentOwnerHandle struct {
	Provider  string `json:"provider"`
	Handle    string `json:"handle"`
	IsPrimary bool   `json:"is_primary"`
}

// MarshalJSON leaves the handles out of --json: an SSO account's handle is
// its email address.
func (o *sessionIntentOwner) MarshalJSON() ([]byte, error) {
	data, err := json.Marshal(struct {
		Username    string `json:"username,omitempty"`
		DisplayName string `json:"display_name,omitempty"`
	}{o.Username, o.DisplayName})
	if err != nil {
		return nil, fmt.Errorf("marshal session intent owner: %w", err)
	}
	return data, nil
}

// name follows the web console: the display name, then an @handle that is
// the Entire username or else the GitHub login. Other providers' handles are
// never shown: Google's is a made-up ID and an SSO account's is an email.
func (o *sessionIntentOwner) name() string {
	if o == nil {
		return ""
	}
	handle := o.Username
	if handle == "" {
		handle = o.githubLogin()
	}
	switch {
	case handle == "":
		return o.DisplayName
	case o.DisplayName == "" || strings.EqualFold(o.DisplayName, handle):
		return "@" + handle
	default:
		return o.DisplayName + " (@" + handle + ")"
	}
}

func (o *sessionIntentOwner) githubLogin() string {
	login := ""
	for _, h := range o.Handles {
		if h.Provider != providerGitHub || h.Handle == "" {
			continue
		}
		if h.IsPrimary {
			return h.Handle
		}
		if login == "" {
			login = h.Handle
		}
	}
	return login
}

type sessionIntentList struct {
	SessionIntents []sessionIntentRow `json:"session_intents"`
	NextCursor     string             `json:"next_cursor,omitempty"`
}

func sessionIntentsPath(repoID string) string {
	return sessionIntentsAPIPrefix + url.PathEscape(strings.TrimSpace(repoID)) + "/session-intents"
}

func sessionIntentPath(repoID, agentName, sessionID string) string {
	return sessionIntentsPath(repoID) + "/" + url.PathEscape(agentName) + "/" + url.PathEscape(sessionID)
}

// postSessionIntent sends body and returns the response status. An error means
// no status was received.
func postSessionIntent(ctx context.Context, client *api.Client, repoID, agentName, sessionID, key string, body sessionIntentSet) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("marshal session intent: %w", err)
	}
	headers := http.Header{"Idempotency-Key": []string{key}}
	resp, err := client.Request(ctx, http.MethodPost, sessionIntentPath(repoID, agentName, sessionID), headers, bytes.NewReader(data))
	if err != nil {
		return 0, fmt.Errorf("send session intent: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) //nolint:errcheck // drained so the connection can be reused
	return resp.StatusCode, nil
}

// listSessionIntents reads every page of the repo's active session intents.
//
// A refused cursor (400) on a later page means the listing changed under it:
// the caller's access changed, or the cursor predates the server. The list
// then starts over, once. A session that said "still here" between pages can
// move up into a page already read, so each session is kept once.
func listSessionIntents(ctx context.Context, client *api.Client, repoID string) ([]sessionIntentRow, error) {
	restarted := false
	for {
		rows, err := listSessionIntentsOnce(ctx, client, repoID)
		if !restarted && errors.Is(err, errSessionIntentsCursorRefused) {
			restarted = true
			continue
		}
		return rows, err
	}
}

// errSessionIntentsCursorRefused marks a 400 on a page read with a cursor.
var errSessionIntentsCursorRefused = errors.New("session intents cursor refused")

func listSessionIntentsOnce(ctx context.Context, client *api.Client, repoID string) ([]sessionIntentRow, error) {
	var rows []sessionIntentRow
	seen := map[[2]string]bool{}
	cursor := ""
	for range sessionIntentListMaxPages {
		page, err := listSessionIntentsPage(ctx, client, repoID, cursor)
		if err != nil {
			var httpErr *api.HTTPError
			if cursor != "" && errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest {
				return nil, fmt.Errorf("%w: %w", errSessionIntentsCursorRefused, err)
			}
			return nil, err
		}
		for _, row := range page.SessionIntents {
			key := [2]string{row.Agent, row.SessionID}
			if !seen[key] {
				seen[key] = true
				rows = append(rows, row)
			}
		}
		if page.NextCursor == "" {
			return rows, nil
		}
		cursor = page.NextCursor
	}
	return rows, nil
}

func listSessionIntentsPage(ctx context.Context, client *api.Client, repoID, cursor string) (*sessionIntentList, error) {
	path := sessionIntentsPath(repoID) + "?per_page=100"
	if cursor != "" {
		path += "&cursor=" + url.QueryEscape(cursor)
	}
	resp, err := client.Get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("list session intents: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errSessionIntentsUnsupported
	}
	if err := api.CheckResponse(resp); err != nil {
		return nil, fmt.Errorf("list session intents: %w", err)
	}
	var page sessionIntentList
	if err := api.DecodeJSON(resp, &page); err != nil {
		return nil, fmt.Errorf("list session intents: %w", err)
	}
	return &page, nil
}
