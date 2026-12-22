package remote

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/backend"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const scopeTestToken = "dummy-token"

func basicAuth(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// authServer is a TLS git server that records the Authorization headers it gets.
type authServer struct {
	URL string
	Dir string // served root; repositories live at <Dir>/org/<name>.git

	mu sync.Mutex // guards the fields below
	// redirect returns the Location for a request, or "" to serve it.
	redirect func(r *http.Request) string
	// requireAuth answers requests without credentials with a Basic challenge,
	// after any redirect (as GitLab does) unless challengeFirst is set.
	requireAuth    bool
	challengeFirst bool

	requests [][]string // Authorization header values per request
}

func newAuthServer(t *testing.T) *authServer {
	t.Helper()
	s := &authServer{Dir: t.TempDir()}
	git := backend.New(transport.NewFilesystemLoader(osfs.New(s.Dir), false))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Values("Authorization")
		s.mu.Lock()
		s.requests = append(s.requests, auth)
		redirect, requireAuth, challengeFirst := s.redirect, s.requireAuth, s.challengeFirst
		s.mu.Unlock()

		var location string
		if redirect != nil {
			location = redirect(r)
		}
		challenge := requireAuth && len(auth) == 0
		switch {
		case challenge && (location == "" || challengeFirst):
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		case location != "":
			http.Redirect(w, r, location, http.StatusMovedPermanently)
			return
		}
		git.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

func (s *authServer) setRequireAuth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requireAuth = true
}

func (s *authServer) setChallengeFirst() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requireAuth, s.challengeFirst = true, true
}

func (s *authServer) setRedirect(redirect func(r *http.Request) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redirect = redirect
}

func (s *authServer) bareRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(s.Dir, "org", name+".git")
	testutil.RunGit(t, "", "init", "--bare", "--initial-branch=main", dir)
	return dir
}

// seen returns the number of requests and the distinct Authorization values.
func (s *authServer) seen() (requests int, auth []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	distinct := map[string]bool{}
	for _, values := range s.requests {
		joined := strings.Join(values, " | ")
		if joined != "" && !distinct[joined] {
			distinct[joined] = true
			auth = append(auth, joined)
		}
	}
	return len(s.requests), auth
}

func (s *authServer) assertGotToken(t *testing.T) {
	t.Helper()
	_, auth := s.seen()
	assert.Equal(t, []string{basicAuth("x-access-token", scopeTestToken)}, auth)
}

func (s *authServer) assertContactedWithoutToken(t *testing.T) {
	t.Helper()
	requests, auth := s.seen()
	assert.Positive(t, requests, "server should have been contacted")
	assert.Empty(t, auth, "no Authorization header should reach this host")
}

// setupAuthScopeTest sets the token and returns a repository with one commit on
// main. Callers cannot be parallel: it uses t.Setenv
// and t.Chdir.
func setupAuthScopeTest(t *testing.T) string {
	t.Helper()
	testutil.IsolateGitConfigEnv(t)
	t.Setenv("HOME", t.TempDir()) // no .netrc
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	t.Setenv(CheckpointTokenEnvVar, scopeTestToken)

	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	t.Chdir(dir) // settings are read from the working directory
	return dir
}

func fetchMain(dir, remote string) error {
	_, err := Fetch(context.Background(), FetchOptions{
		Remote:   remote,
		RefSpecs: []string{"+refs/heads/main:refs/remotes/test/main"},
		NoFilter: true,
		Dir:      dir,
	})
	return err
}

func pushMain(dir, remote string) error {
	_, err := PushWithOptions(context.Background(), PushOptions{
		Remote:   remote,
		RefSpecs: []string{"HEAD:refs/heads/main"},
		Dir:      dir,
	})
	return err
}

func seedMain(t *testing.T, dir, bareDir string) {
	t.Helper()
	testutil.RunGit(t, dir, "push", bareDir, "HEAD:refs/heads/main")
}

func TestTokenScope_DirectTarget(t *testing.T) {
	dir := setupAuthScopeTest(t)
	srv := newAuthServer(t)
	srv.setRequireAuth()
	srv.bareRepo(t, "repo")
	target := srv.URL + "/org/repo.git"

	require.NoError(t, pushMain(dir, target))
	require.NoError(t, fetchMain(dir, target))
	_, err := LsRemoteInDir(context.Background(), dir, target)
	require.NoError(t, err)
	srv.assertGotToken(t)
}

func TestTokenScope_ReplacesConfiguredHelper(t *testing.T) {
	dir := setupAuthScopeTest(t)
	srv := newAuthServer(t)
	srv.setRequireAuth()
	srv.bareRepo(t, "repo")
	calls := filepath.ToSlash(filepath.Join(t.TempDir(), "calls"))
	testutil.RunGit(t, dir, "config", "credential.helper",
		`!f() { echo "$1" >> "`+calls+`"; printf 'username=user\npassword=stored\n'; }; f`)

	require.NoError(t, pushMain(dir, srv.URL+"/org/repo.git"))
	srv.assertGotToken(t)
	assert.NoFileExists(t, calls, "the configured helper should be neither asked nor given the token")
}

func TestTokenScope_URLCredentials(t *testing.T) {
	setup := func(t *testing.T) (dir string, srv *authServer, target string) {
		t.Helper()
		dir = setupAuthScopeTest(t)
		srv = newAuthServer(t)
		srv.setRequireAuth()
		srv.bareRepo(t, "repo")
		return dir, srv, strings.Replace(srv.URL, "https://", "https://user:password@", 1) + "/org/repo.git"
	}

	t.Run("replaced in a URL target", func(t *testing.T) {
		dir, srv, target := setup(t)
		require.NoError(t, pushMain(dir, target))
		srv.assertGotToken(t)
	})

	t.Run("kept in a remote", func(t *testing.T) {
		dir, srv, target := setup(t)
		testutil.RunGit(t, dir, "remote", "add", "origin", target)
		require.NoError(t, pushMain(dir, "origin"))
		_, auth := srv.seen()
		assert.Equal(t, []string{basicAuth("user", "password")}, auth)
	})
}

func TestTokenScope_KeepsConfiguredAuthHeader(t *testing.T) {
	dir := setupAuthScopeTest(t)
	srv := newAuthServer(t)
	srv.setRequireAuth()
	srv.bareRepo(t, "repo")
	testutil.RunGit(t, dir, "config", "http."+srv.URL+"/.extraheader", "AUTHORIZATION: basic configured")

	require.NoError(t, pushMain(dir, srv.URL+"/org/repo.git"))
	_, auth := srv.seen()
	assert.Equal(t, []string{"basic configured"}, auth)
}

func TestTokenScope_SubmoduleOnOtherHost(t *testing.T) {
	setup := func(t *testing.T) (dir string, main, sub *authServer) {
		t.Helper()
		subSource := setupAuthScopeTest(t)
		main, sub = newAuthServer(t), newAuthServer(t)
		main.setRequireAuth()
		sub.setRequireAuth()
		mainBare, subBare := main.bareRepo(t, "repo"), sub.bareRepo(t, "sub")
		seedMain(t, subSource, subBare)

		source := t.TempDir()
		testutil.InitRepo(t, source)
		testutil.RunGit(t, source, "-c", "protocol.file.allow=always", "submodule", "add", subBare, "sub")
		testutil.RunGit(t, source, "commit", "-m", "add submodule")
		seedMain(t, source, mainBare)

		dir = filepath.Join(t.TempDir(), "clone")
		testutil.RunGit(t, "", "-c", "protocol.file.allow=always", "clone", "--recurse-submodules", mainBare, dir)
		testutil.RunGit(t, dir, "remote", "set-url", "origin", main.URL+"/org/repo.git")
		testutil.RunGit(t, filepath.Join(dir, "sub"), "remote", "set-url", "origin", sub.URL+"/org/sub.git")

		// A new submodule commit, referenced by a new superproject commit.
		testutil.WriteFile(t, subSource, "f.txt", "next")
		testutil.RunGit(t, subSource, "commit", "-am", "next")
		seedMain(t, subSource, subBare)
		testutil.RunGit(t, filepath.Join(source, "sub"), "-c", "protocol.file.allow=always", "pull", "origin", "main")
		testutil.RunGit(t, source, "commit", "-am", "bump submodule")
		seedMain(t, source, mainBare)
		return dir, main, sub
	}

	t.Run("recursing", func(t *testing.T) {
		dir, main, sub := setup(t)
		_, err := Fetch(context.Background(), FetchOptions{
			Remote:            "origin",
			RefSpecs:          []string{"+refs/heads/main:refs/remotes/origin/main"},
			NoFilter:          true,
			RecurseSubmodules: true,
			Dir:               dir,
		})
		require.Error(t, err, "the submodule host needs credentials of its own")
		main.assertGotToken(t)
		sub.assertContactedWithoutToken(t)
	})

	t.Run("not recursing by default", func(t *testing.T) {
		dir, main, sub := setup(t)
		require.NoError(t, fetchMain(dir, "origin"))
		main.assertGotToken(t)
		requests, _ := sub.seen()
		assert.Zero(t, requests)
	})
}

func TestTokenScope_CrossHostRedirect(t *testing.T) {
	dir := setupAuthScopeTest(t)
	first, second := newAuthServer(t), newAuthServer(t)
	first.setRedirect(func(r *http.Request) string { return second.URL + r.URL.String() })
	seedMain(t, dir, second.bareRepo(t, "repo"))

	require.NoError(t, fetchMain(dir, first.URL+"/org/repo.git"))
	second.assertContactedWithoutToken(t)

	second.setRequireAuth()
	require.Error(t, fetchMain(dir, first.URL+"/org/repo.git"))
	second.assertContactedWithoutToken(t)
}

// Git does not adopt a redirect it gets after answering a challenge, so the
// fetch fails; the token must not follow it either way.
func TestTokenScope_CrossHostRedirectAfterChallenge(t *testing.T) {
	dir := setupAuthScopeTest(t)
	first, second := newAuthServer(t), newAuthServer(t)
	first.setChallengeFirst()
	first.setRedirect(func(r *http.Request) string { return second.URL + r.URL.String() })
	seedMain(t, dir, second.bareRepo(t, "repo"))

	_ = fetchMain(dir, first.URL+"/org/repo.git") //nolint:errcheck // depends on the git version
	first.assertGotToken(t)
	second.assertContactedWithoutToken(t)
}

func TestTokenScope_CrossHostRedirectPush(t *testing.T) {
	dir := setupAuthScopeTest(t)
	first, second := newAuthServer(t), newAuthServer(t)
	first.setRedirect(func(r *http.Request) string { return second.URL + r.URL.String() })
	second.bareRepo(t, "repo")
	second.setRequireAuth()

	require.Error(t, pushMain(dir, first.URL+"/org/repo.git"))
	second.assertContactedWithoutToken(t)
}

// GitLab redirects a URL without ".git" like this.
func TestTokenScope_SameHostRedirect(t *testing.T) {
	dir := setupAuthScopeTest(t)
	srv := newAuthServer(t)
	srv.setRequireAuth()
	srv.setRedirect(func(r *http.Request) string {
		if strings.HasPrefix(r.URL.Path, "/org/repo/") {
			return strings.Replace(r.URL.String(), "/org/repo/", "/org/repo.git/", 1)
		}
		return ""
	})
	srv.bareRepo(t, "repo")
	target := srv.URL + "/org/repo"

	require.NoError(t, pushMain(dir, target))
	require.NoError(t, fetchMain(dir, target))
	out, err := LsRemoteInDir(context.Background(), dir, target)
	require.NoError(t, err)
	assert.Contains(t, string(out), "refs/heads/main")
	srv.assertGotToken(t)
}

func TestTokenScope_InsteadOf(t *testing.T) {
	t.Run("URL target rewritten to another host", func(t *testing.T) {
		dir := setupAuthScopeTest(t)
		first, second := newAuthServer(t), newAuthServer(t)
		second.setRequireAuth()
		seedMain(t, dir, second.bareRepo(t, "repo"))
		testutil.RunGit(t, dir, "config", "url."+second.URL+"/.insteadOf", first.URL+"/")

		require.Error(t, fetchMain(dir, first.URL+"/org/repo.git"))
		second.assertContactedWithoutToken(t)
	})

	t.Run("remote name resolves to the rewritten host", func(t *testing.T) {
		dir := setupAuthScopeTest(t)
		srv := newAuthServer(t)
		srv.setRequireAuth()
		seedMain(t, dir, srv.bareRepo(t, "repo"))
		testutil.RunGit(t, dir, "config", "url."+srv.URL+"/.insteadOf", "alias:")
		testutil.RunGit(t, dir, "remote", "add", "origin", "alias:org/repo.git")

		require.NoError(t, fetchMain(dir, "origin"))
		srv.assertGotToken(t)
	})
}

func TestTokenScope_PushURL(t *testing.T) {
	t.Run("on another host", func(t *testing.T) {
		dir := setupAuthScopeTest(t)
		fetch, push := newAuthServer(t), newAuthServer(t)
		push.setRequireAuth()
		push.bareRepo(t, "repo")
		testutil.RunGit(t, dir, "remote", "add", "origin", fetch.URL+"/org/repo.git")
		testutil.RunGit(t, dir, "remote", "set-url", "--push", "origin", push.URL+"/org/repo.git")

		require.NoError(t, pushMain(dir, "origin"))
		push.assertGotToken(t)
		requests, _ := fetch.seen()
		assert.Zero(t, requests)
	})

	t.Run("SSH fetch URL", func(t *testing.T) {
		dir := setupAuthScopeTest(t)
		push := newAuthServer(t)
		push.setRequireAuth()
		push.bareRepo(t, "repo")
		testutil.RunGit(t, dir, "remote", "add", "origin", "git@fetch.invalid:org/repo.git")
		testutil.RunGit(t, dir, "remote", "set-url", "--push", "origin", push.URL+"/org/repo.git")

		require.NoError(t, pushMain(dir, "origin"))
		push.assertGotToken(t)
	})

	t.Run("several", func(t *testing.T) {
		dir := setupAuthScopeTest(t)
		first, second := newAuthServer(t), newAuthServer(t)
		testutil.RunGit(t, dir, "remote", "add", "origin", "https://fetch.invalid/org/repo.git")
		for _, srv := range []*authServer{first, second} {
			srv.setRequireAuth()
			srv.bareRepo(t, "repo")
			testutil.RunGit(t, dir, "config", "--add", "remote.origin.pushurl", srv.URL+"/org/repo.git")
		}

		require.NoError(t, pushMain(dir, "origin"))
		first.assertGotToken(t)
		second.assertGotToken(t)
	})
}

func TestSplitPushTargetForTokenAuth(t *testing.T) {
	const httpsURL, sshURL = "https://a.example.com/org/repo.git", "git@b.example.com:org/repo.git"
	for _, tc := range []struct {
		name     string
		token    string
		pushURLs []string
		want     []string
	}{
		{"single SSH", "tok", []string{sshURL}, []string{"origin"}},
		{"several HTTPS", "tok", []string{httpsURL, httpsURL}, []string{"origin"}},
		{"mixed", "tok", []string{httpsURL, sshURL}, []string{httpsURL, sshURL}},
		{"mixed without token", "", []string{httpsURL, sshURL}, []string{"origin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupAuthScopeTest(t)
			t.Setenv(CheckpointTokenEnvVar, tc.token)
			testutil.RunGit(t, dir, "remote", "add", "origin", httpsURL)
			for _, u := range tc.pushURLs {
				testutil.RunGit(t, dir, "config", "--add", "remote.origin.pushurl", u)
			}
			assert.Equal(t, tc.want, splitPushTargetForTokenAuth(context.Background(), dir, "origin"))
		})
	}
}
