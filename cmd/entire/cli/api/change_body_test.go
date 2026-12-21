package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A repository's public ID names its group; reads route by the bare
// placement, a different ULID.
const (
	testPublicRepoID = "repo_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	testPlacementID  = "01JF0P1ACEMENT0000000000AA"
)

func TestChangeBodyPath(t *testing.T) {
	t.Parallel()
	path, err := ChangeBodyPath(" repo_01ARZ3NDEKTSV4RRFFQ69G5FAV ", 12)
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/repos/repo_01ARZ3NDEKTSV4RRFFQ69G5FAV/changes/12/body", path)

	for _, id := range []string{
		"",
		"01ARZ3NDEKTSV4RRFFQ69G5FAV",      // a bare placement ULID
		"repo-id",                         // not a ULID
		"repo_x",                          // too short
		"repo_01ARZ3NDEKTSV4RRFFQ69G5FAI", // I is not Crockford
		"repo_91ARZ3NDEKTSV4RRFFQ69G5FAV", // past the ULID range
		"gh_01ARZ3NDEKTSV4RRFFQ69G5FAV",   // wrong prefix
	} {
		_, err = ChangeBodyPath(id, 12)
		require.ErrorContains(t, err, "public ID (repo_<group ULID>)", "id %q", id)
	}
	_, err = ChangeBodyPath(testPublicRepoID, 0)
	require.ErrorContains(t, err, "positive change number")
}

func TestPutChangeBody_SendsMarkdownAndPreconditions(t *testing.T) {
	t.Parallel()
	var gotIfMatch, gotContentType string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/repos/"+testPublicRepoID+"/changes/3/body", r.URL.Path)
		gotIfMatch, gotContentType = r.Header.Get("If-Match"), r.Header.Get("Content-Type")
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("ETag", `W/"header"`)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"text_snapshot": "", "etag": `W/"body"`}))
	}))
	t.Cleanup(server.Close)
	client := NewClientWithBaseURL("token", server.URL)

	doc, err := client.PutChangeBody(context.Background(), testPublicRepoID, 3, ChangeBodyPutRequest{Markdown: ""}, ` W/"x" `)
	require.NoError(t, err)
	assert.Equal(t, `W/"x"`, gotIfMatch)
	assert.Equal(t, "application/json", gotContentType)
	assert.Equal(t, map[string]any{"markdown": ""}, gotBody, "empty markdown is sent to clear")
	assert.Equal(t, `W/"header"`, doc.ETag, "the response header wins")

	_, err = client.PutChangeBody(context.Background(), testPublicRepoID, 3, ChangeBodyPutRequest{Markdown: "m", Overwrite: true}, "")
	require.NoError(t, err)
	assert.Empty(t, gotIfMatch)
	assert.Equal(t, map[string]any{"markdown": "m", "overwrite": true}, gotBody)
}

func TestPutChangeBody_ReportsRefusalStatus(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"detail":"document not empty"}`)) //nolint:errcheck // test server
	}))
	t.Cleanup(server.Close)
	_, err := NewClientWithBaseURL("token", server.URL).PutChangeBody(context.Background(), testPublicRepoID, 3, ChangeBodyPutRequest{Markdown: "m"}, "")
	require.Error(t, err)
	assert.True(t, IsHTTPErrorStatus(err, http.StatusConflict))
}

func TestChangeBody_ReadsTheDetailDocument(t *testing.T) {
	t.Parallel()
	var body atomic.Value
	body.Store(`{"number":3,"body_document":{"text_snapshot":"Hi","etag":"W/\"e\"","content_json":{"type":"doc"}}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/repos/"+testPlacementID+"/changes/3", r.URL.Path)
		text, _ := body.Load().(string) //nolint:errcheck // always a string
		_, _ = w.Write([]byte(text))    //nolint:errcheck // test server
	}))
	t.Cleanup(server.Close)
	client := NewClientWithBaseURL("token", server.URL)
	doc, err := client.ChangeBody(context.Background(), testPlacementID, 3)
	require.NoError(t, err)
	assert.Equal(t, "Hi", doc.TextSnapshot)
	assert.Equal(t, `W/"e"`, doc.ETag)

	body.Store(`{"number":4}`)
	_, err = client.ChangeBody(context.Background(), testPlacementID, 3)
	require.ErrorContains(t, err, "names change 4, not 3")

	body.Store(`{"number":3}`)
	doc, err = client.ChangeBody(context.Background(), testPlacementID, 3)
	require.NoError(t, err)
	assert.Empty(t, doc.TextSnapshot)
}

func TestPutChangeBody_RefusesAPlacementWithoutSending(t *testing.T) {
	t.Parallel()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	t.Cleanup(server.Close)
	client := NewClientWithBaseURL("token", server.URL)
	for _, id := range []string{testPlacementID, "repo_" + testPlacementID[:25]} {
		_, err := client.PutChangeBody(context.Background(), id, 3, ChangeBodyPutRequest{Markdown: "m"}, "")
		require.ErrorContains(t, err, "public ID (repo_<group ULID>)")
	}
	assert.Zero(t, calls)
}
