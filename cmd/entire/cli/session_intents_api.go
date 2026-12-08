package cli

import (
	"context"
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
// A POST keeps every field it leaves out, and any POST marks the session
// seen, so an empty body is a "still here".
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
}

// sessionIntentOwner is the part of entire-api's contributor identity the
// list shows.
type sessionIntentOwner struct {
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

func (o *sessionIntentOwner) name() string {
	switch {
	case o == nil:
		return ""
	case o.Username != "":
		return o.Username
	default:
		return o.DisplayName
	}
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
func postSessionIntent(ctx context.Context, client *api.Client, repoID, agentName, sessionID string, body sessionIntentSet) (int, error) {
	resp, err := client.Post(ctx, sessionIntentPath(repoID, agentName, sessionID), body)
	if err != nil {
		return 0, fmt.Errorf("send session intent: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) //nolint:errcheck // drained so the connection can be reused
	return resp.StatusCode, nil
}

// listSessionIntents reads every page of the repo's active session intents.
func listSessionIntents(ctx context.Context, client *api.Client, repoID string) ([]sessionIntentRow, error) {
	var rows []sessionIntentRow
	cursor := ""
	for range sessionIntentListMaxPages {
		page, err := listSessionIntentsPage(ctx, client, repoID, cursor)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page.SessionIntents...)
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
