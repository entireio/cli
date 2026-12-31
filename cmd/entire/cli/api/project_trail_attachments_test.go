package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectTrailAttachmentURL(t *testing.T) {
	t.Parallel()
	const signed = "https://storage.example/object?signature=private"
	// url.Parse rejects the escape, so net/http fails before any redirect policy.
	const malformed = "https://storage.example/%zz?signature=private"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/see-other":
			// http.Redirect repeats the target in the response body.
			http.Redirect(w, r, signed, http.StatusSeeOther)
		case "/temporary":
			http.Redirect(w, r, signed, http.StatusTemporaryRedirect)
		case "/dir/relative":
			w.Header().Set("Location", "object?signature=private")
			w.WriteHeader(http.StatusFound)
		case "/malformed":
			w.Header().Set("Location", malformed)
			w.WriteHeader(http.StatusFound)
		case "/malformed-unfollowed":
			// net/http does not treat 300 as a redirect, so it leaves Location unparsed.
			w.Header().Set("Location", malformed)
			w.WriteHeader(http.StatusMultipleChoices)
		case "/no-location":
			w.WriteHeader(http.StatusMultipleChoices)
			_, err := w.Write([]byte(signed))
			assert.NoError(t, err)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := newTestClient("secret-token", server)

	for path, want := range map[string]string{
		"/see-other":    signed,
		"/temporary":    signed,
		"/dir/relative": server.URL + "/dir/object?signature=private",
	} {
		got, err := client.ProjectTrailAttachmentURL(t.Context(), path)
		require.NoError(t, err, path)
		assert.Equal(t, want, got, path)
	}

	// Only the attachment handler interprets Location on a 300 response.
	resp, err := client.Get(t.Context(), "/malformed-unfollowed")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusMultipleChoices, resp.StatusCode)

	for _, path := range []string{"/malformed", "/malformed-unfollowed", "/no-location"} {
		_, err := client.ProjectTrailAttachmentURL(t.Context(), path)
		require.Error(t, err, path)
		assert.NotContains(t, err.Error(), "private", path)
		assert.NotContains(t, err.Error(), "storage.example", path)
	}

	_, err = client.ProjectTrailAttachmentURL(t.Context(), "/missing")
	assert.True(t, IsHTTPErrorStatus(err, http.StatusNotFound))
}

func TestClient_RedactsUnparsableLocation(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://storage.example/%zz?signature=private")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	resp, err := newTestClient("secret-token", server).Get(t.Context(), "/start")
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.ErrorContains(t, err, "invalid redirect location")
	assert.NotContains(t, err.Error(), "storage.example")
}

func TestClient_KeepsRequestURLInTransportErrors(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.NotFoundHandler())
	client := newTestClient("secret-token", server)
	server.Close()

	resp, err := client.Get(t.Context(), "/start?page=2")
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.ErrorContains(t, err, server.URL+"/start?page=2")
}
