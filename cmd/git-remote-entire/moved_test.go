package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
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

	const raw = "entire://aws-eu-central-1.entire.io/gh/EntireHQ/entire-web.git"
	var loaded string
	state := func(_ context.Context, name string) repoState {
		loaded = name
		return repoState{fetchURLs: []string{raw}, born: true}
	}

	msg, ok := movedAddressMessage(t.Context(), clusterNotFound(), mustURL(t, raw), raw, "origin", coreLookup(srv), state)
	require.True(t, ok)
	require.Equal(t, movedSummary+"\nTo point origin at it:\n  git remote set-url origin entire://aws-us-east-2.entire.io/et/entirehq/entire-web", msg)
	require.Equal(t, "origin", loaded)
	require.Equal(t, url.Values{"provider": {"github"}, "owner": {"entirehq"}, "repo": {"entire-web"}}, query)
}

// git passes the URL as the remote name when none was named; that is not a
// name a command can be built from.
func TestMovedAddressMessage_NoRemoteName(t *testing.T) {
	t.Parallel()
	srv := serveCore(t, http.StatusNotFound, movedDetail, nil)
	const raw = "entire://aws-eu-central-1.entire.io/gh/entirehq/entire-web"

	state := func(context.Context, string) repoState {
		t.Error("a URL is not a remote name to read config for")
		return repoState{}
	}

	msg, ok := movedAddressMessage(t.Context(), clusterNotFound(), mustURL(t, raw), raw, raw, coreLookup(srv), state)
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
			state := func(context.Context, string) repoState { return repoState{fetchURLs: []string{tc.remote}, born: true} }
			msg, ok := movedAddressMessage(t.Context(), tc.err, mustURL(t, tc.remote), tc.remote, "origin", tc.lookup(t), state)
			require.False(t, ok)
			require.Empty(t, msg)
		})
	}
}

// The hint names the URL slot the failing URL fills: a remote may push
// somewhere else than it fetches from, and the helper runs for both.
func TestUpdateHint(t *testing.T) {
	t.Parallel()
	const (
		oldURL = "entire://aws-eu-central-1.entire.io/gh/entirehq/entire-web"
		other  = "git@github.com:entirehq/entire-web.git"
		newURL = "entire://aws-us-east-2.entire.io/et/entirehq/entire-web"
	)
	for _, tc := range []struct {
		name string
		st   repoState
		want string
	}{
		{name: "fetch URL", st: repoState{fetchURLs: []string{oldURL}, born: true}, want: "To point origin at it:\n  git remote set-url origin " + newURL},
		{name: "push URL only", st: repoState{fetchURLs: []string{other}, pushURLs: []string{oldURL}, born: true}, want: "To point origin at it:\n  git remote set-url --push origin " + newURL},
		{name: "both", st: repoState{fetchURLs: []string{oldURL}, pushURLs: []string{oldURL}, born: true}, want: "To point origin at it:\n  git remote set-url origin " + newURL + "\n  git remote set-url --push origin " + newURL},
		// git clone: the repository is deleted when the fetch fails.
		{name: "no commit yet", st: repoState{fetchURLs: []string{oldURL}}, want: "It is served at " + newURL},
		// set-url refuses a key with several values, so the URL is named exactly.
		{name: "second push URL", st: repoState{fetchURLs: []string{other}, pushURLs: []string{other, oldURL}, born: true}, want: "To point origin at it:\n  git config --fixed-value remote.origin.pushurl " + newURL + " " + oldURL},
		{name: "second fetch URL", st: repoState{fetchURLs: []string{other, oldURL}, born: true}, want: "To point origin at it:\n  git config --fixed-value remote.origin.url " + newURL + " " + oldURL},
		// A URL the remote does not hold (insteadOf, a URL on the command line).
		{name: "URL in no slot", st: repoState{fetchURLs: []string{other}, born: true}, want: "It is served at " + newURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, updateHint("origin", oldURL, newURL, tc.st))
		})
	}
	require.Equal(t, "To point origin at it:\n  git remote set-url origin 'entire://[::1]:8080/et/entirehq/entire-web'",
		updateHint("origin", oldURL, "entire://[::1]:8080/et/entirehq/entire-web", repoState{fetchURLs: []string{oldURL}, born: true}),
		"an IPv6 host is quoted: its brackets are a glob in POSIX shells")
}

// loadRepoState reads the remote's slots and whether HEAD exists from git.
func TestLoadRepoState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gitenv.Run(t, dir, "init", "-q")
	gitenv.Run(t, dir, "remote", "add", "origin", "entire://a.example/gh/o/r")
	gitenv.Run(t, dir, "remote", "set-url", "--push", "origin", "entire://b.example/gh/o/r")

	load := loadRepoState(dir)
	require.Equal(t, repoState{fetchURLs: []string{"entire://a.example/gh/o/r"}, pushURLs: []string{"entire://b.example/gh/o/r"}}, load(t.Context(), "origin"))

	gitenv.Run(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first")
	require.True(t, load(t.Context(), "origin").born)
	require.Equal(t, repoState{born: true}, load(t.Context(), "missing"))
}

// The printed commands do what the hint says when run: each replaces the
// failing URL and leaves the remote's other URLs alone.
func TestUpdateHint_CommandsRunInGit(t *testing.T) {
	t.Parallel()
	const (
		oldURL = "entire://a.example/gh/o/r"
		other  = "entire://b.example/gh/o/r"
		newURL = "entire://c.example/et/o/r"
	)
	for _, tc := range []struct {
		name         string
		setup        [][]string
		wantFetch    []string
		wantPush     []string
		wantCommands int
	}{
		{
			name:      "first push URL",
			setup:     [][]string{{"remote", "add", "origin", other}, {"config", "--add", "remote.origin.pushurl", oldURL}, {"config", "--add", "remote.origin.pushurl", other}},
			wantFetch: []string{other}, wantPush: []string{newURL, other}, wantCommands: 1,
		},
		{
			name:      "second push URL",
			setup:     [][]string{{"remote", "add", "origin", other}, {"config", "--add", "remote.origin.pushurl", other}, {"config", "--add", "remote.origin.pushurl", oldURL}},
			wantFetch: []string{other}, wantPush: []string{other, newURL}, wantCommands: 1,
		},
		{
			name:      "second fetch URL",
			setup:     [][]string{{"remote", "add", "origin", other}, {"config", "--add", "remote.origin.url", oldURL}},
			wantFetch: []string{other, newURL}, wantCommands: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gitenv.Run(t, dir, "init", "-q")
			for _, args := range tc.setup {
				gitenv.Run(t, dir, args...)
			}
			gitenv.Run(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first")
			load := loadRepoState(dir)

			hint := updateHint("origin", oldURL, newURL, load(t.Context(), "origin"))
			lines := strings.Split(hint, "\n  ")[1:]
			require.Len(t, lines, tc.wantCommands, hint)
			for _, line := range lines {
				// The URLs here are shell-safe, so the words split on spaces.
				words := strings.Fields(line)
				require.Equal(t, "git", words[0], line)
				gitenv.Run(t, dir, words[1:]...)
			}
			got := load(t.Context(), "origin")
			require.Equal(t, tc.wantFetch, got.fetchURLs)
			require.Equal(t, tc.wantPush, got.pushURLs)
		})
	}
}

// A service account secret's session has no core to ask (resolveCreds gives
// it none), so no lookup is made and no bearer is requested.
func TestCorePlacementsLookup_NoCore(t *testing.T) {
	t.Parallel()
	creds := func(context.Context) (string, error) {
		t.Error("bearer requested without a core to send it to")
		return "", errors.New("unexpected")
	}
	require.Error(t, corePlacementsLookup("", creds)(t.Context(), "o", "r"))
}
