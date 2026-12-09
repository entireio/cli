package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/internal/entireclient/httpclient"
	"github.com/entireio/cli/internal/remotehelper/transport"
)

// movedDetail is core's answer today for gh/entirehq/entire-web after a
// detach into et/entirehq/entire-web.
const movedDetail = "gh/entirehq/entire-web moved to et/entirehq/entire-web. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/entirehq/entire-web"

const movedSummary = "gh/entirehq/entire-web was detached: it is now et/entirehq/entire-web, an Entire repo that no longer mirrors GitHub."

// serveCore answers the placement lookup with status and, for an error, a
// problem carrying detail. It records the query it was asked.
func serveCore(t *testing.T, status int, detail string, query *url.Values) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/mirrors/placements", r.URL.Path)
		assert.Equal(t, "Bearer login-jwt", r.Header.Get("Authorization"))
		if query != nil {
			*query = r.URL.Query()
		}
		if status == http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"placements": []any{}}))
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": status, "title": http.StatusText(status), "detail": detail}))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// coreLookup is corePlacementsLookup's request against srv, without the
// login-context resolution in front of it.
func coreLookup(srv *httptest.Server) placementsLookup {
	return func(ctx context.Context, owner, repo string) error {
		return resolvePlacementsOn(ctx, srv.URL, "login-jwt", owner, repo)
	}
}

func clusterNotFound() error {
	return fmt.Errorf("stateless-connect: %w", &transport.HTTPStatusError{StatusCode: http.StatusNotFound, ServerMsg: "Repository not found"})
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

// The cluster's 404 cannot say where a detached repo went; core can, so a
// failed fetch on the old address names the new one and the command that
// repoints the remote git named.
func TestMovedAddressMessage_NamesTheNativeRepo(t *testing.T) {
	t.Parallel()
	var query url.Values
	srv := serveCore(t, http.StatusNotFound, movedDetail, &query)

	msg, ok := movedAddressMessage(t.Context(), clusterNotFound(), mustURL(t, "entire://aws-eu-central-1.entire.io/gh/EntireHQ/entire-web.git"), "origin", coreLookup(srv))
	require.True(t, ok)
	require.Equal(t, movedSummary+"\nTo point origin at it:\n  git remote set-url origin entire://aws-us-east-2.entire.io/et/entirehq/entire-web", msg)
	require.Equal(t, url.Values{"provider": {"github"}, "owner": {"entirehq"}, "repo": {"entire-web"}}, query)
}

// git passes the URL as the remote name when none was named; that is not a
// name a command can be built from.
func TestMovedAddressMessage_NoRemoteName(t *testing.T) {
	t.Parallel()
	srv := serveCore(t, http.StatusNotFound, movedDetail, nil)
	const raw = "entire://aws-eu-central-1.entire.io/gh/entirehq/entire-web"

	msg, ok := movedAddressMessage(t.Context(), clusterNotFound(), mustURL(t, raw), raw, coreLookup(srv))
	require.True(t, ok)
	require.Equal(t, movedSummary+"\nIt is served at entire://aws-us-east-2.entire.io/et/entirehq/entire-web", msg)
}

// Every other outcome keeps the usual message, and only a cluster 404 on a
// gh/ URL asks core at all.
func TestMovedAddressMessage_KeepsTheUsualMessage(t *testing.T) {
	t.Parallel()
	const ghURL = "entire://aws-eu-central-1.entire.io/gh/entirehq/entire-web"
	notCalled := func(context.Context, string, string) error {
		t.Error("core must not be asked")
		return errors.New("core must not be asked")
	}
	for _, tc := range []struct {
		name   string
		err    error
		remote string
		lookup func(t *testing.T) placementsLookup
	}{
		{name: "cluster 403", err: &transport.HTTPStatusError{StatusCode: http.StatusForbidden}, remote: ghURL, lookup: func(*testing.T) placementsLookup { return notCalled }},
		{name: "unreachable", err: transport.ErrUnreachable, remote: ghURL, lookup: func(*testing.T) placementsLookup { return notCalled }},
		{name: "request policy", err: errors.Join(httpclient.ErrRequestPolicy, clusterNotFound()), remote: ghURL, lookup: func(*testing.T) placementsLookup { return notCalled }},
		{name: "native repo", err: clusterNotFound(), remote: "entire://aws-us-east-2.entire.io/et/entirehq/entire-web", lookup: func(*testing.T) placementsLookup { return notCalled }},
		{name: "core lists placements", err: clusterNotFound(), remote: ghURL, lookup: func(t *testing.T) placementsLookup {
			return coreLookup(serveCore(t, http.StatusOK, "", nil))
		}},
		{name: "core 404 that is not a moved answer", err: clusterNotFound(), remote: ghURL, lookup: func(t *testing.T) placementsLookup {
			return coreLookup(serveCore(t, http.StatusNotFound, "not mirrored", nil))
		}},
		{name: "core refuses the login", err: clusterNotFound(), remote: ghURL, lookup: func(t *testing.T) placementsLookup {
			return coreLookup(serveCore(t, http.StatusUnauthorized, movedDetail, nil))
		}},
		{name: "no core to ask", err: clusterNotFound(), remote: ghURL, lookup: func(*testing.T) placementsLookup {
			return func(context.Context, string, string) error { return errors.New("no login context") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg, ok := movedAddressMessage(t.Context(), tc.err, mustURL(t, tc.remote), "origin", tc.lookup(t))
			require.False(t, ok)
			require.Empty(t, msg)
		})
	}
}
