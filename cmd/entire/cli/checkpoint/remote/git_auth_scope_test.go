package remote

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	// rejectStatus answers requests with credentials, if set.
	rejectStatus int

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
		redirect, requireAuth, challengeFirst, rejectStatus := s.redirect, s.requireAuth, s.challengeFirst, s.rejectStatus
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
		case rejectStatus != 0 && len(auth) > 0:
			w.WriteHeader(rejectStatus)
			return
		case location != "":
			http.Redirect(w, r, location, http.StatusMovedPermanently)
			return
		}
		if len(auth) == 0 {
			r.Header.Set("Authorization", "anonymous") // the backend refuses pushes without one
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

func (s *authServer) setRejectStatus(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectStatus = status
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

// "git -c credential.helper=... push" reaches the pre-push hook as
// GIT_CONFIG_PARAMETERS.
func TestTokenScope_CommandLineHelper(t *testing.T) {
	const other = `'credential.helper'='!f() { echo "$1" >>"$HELPER_CALLS"; echo username=user; echo password=stored; }; f'`
	for _, tc := range []struct{ name, params string }{
		{"cleared", `'credential.helper='`},
		{"cleared for the host", `'credential.%s.helper='`},
		{"another helper", other},
		{"replaced by another helper", `'credential.helper=' ` + other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupAuthScopeTest(t)
			srv := newAuthServer(t)
			srv.setRequireAuth()
			srv.bareRepo(t, "repo")
			calls := filepath.Join(t.TempDir(), "calls")
			t.Setenv("HELPER_CALLS", filepath.ToSlash(calls))
			t.Setenv("GIT_CONFIG_PARAMETERS", strings.Replace(tc.params, "%s", srv.URL, 1))

			require.NoError(t, pushMain(dir, srv.URL+"/org/repo.git"))
			require.NoError(t, fetchMain(dir, srv.URL+"/org/repo.git"))
			srv.assertGotToken(t)
			assert.NoFileExists(t, calls, "the other helper should be neither asked nor given the token")
		})
	}
}

func TestTokenScope_URLCredentials(t *testing.T) {
	setup := func(t *testing.T) (dir string, srv *authServer, plain, withCredentials string) {
		t.Helper()
		dir = setupAuthScopeTest(t)
		srv = newAuthServer(t)
		srv.setRequireAuth()
		seedMain(t, dir, srv.bareRepo(t, "repo"))
		return dir, srv, srv.URL + "/", strings.Replace(srv.URL, "https://", "https://user:password@", 1) + "/"
	}
	const repo = "org/repo.git"
	assertTokenWins := func(t *testing.T, dir string, srv *authServer, target string) {
		t.Helper()
		require.NoError(t, pushMain(dir, target))
		require.NoError(t, fetchMain(dir, target))
		_, err := LsRemoteInDir(context.Background(), dir, target)
		require.NoError(t, err)
		srv.assertGotToken(t)
	}

	t.Run("URL target", func(t *testing.T) {
		dir, srv, _, withCredentials := setup(t)
		assertTokenWins(t, dir, srv, withCredentials+repo)
	})

	t.Run("URL target with insteadOf", func(t *testing.T) {
		dir, srv, plain, withCredentials := setup(t)
		testutil.RunGit(t, dir, "config", "url."+withCredentials+".insteadOf", plain)
		assertTokenWins(t, dir, srv, plain+repo)
	})

	t.Run("remote", func(t *testing.T) {
		dir, srv, _, withCredentials := setup(t)
		testutil.RunGit(t, dir, "remote", "add", "origin", withCredentials+repo)
		assertTokenWins(t, dir, srv, "origin")
		testutil.RunGit(t, dir, "rev-parse", "--verify", "refs/remotes/origin/main")
	})

	t.Run("remote with insteadOf", func(t *testing.T) {
		dir, srv, plain, withCredentials := setup(t)
		testutil.RunGit(t, dir, "config", "url."+withCredentials+".insteadOf", plain)
		testutil.RunGit(t, dir, "remote", "add", "origin", plain+repo)
		assertTokenWins(t, dir, srv, "origin")
	})

	t.Run("remote with pushInsteadOf", func(t *testing.T) {
		dir, srv, plain, withCredentials := setup(t)
		testutil.RunGit(t, dir, "config", "url."+withCredentials+".pushInsteadOf", plain)
		testutil.RunGit(t, dir, "remote", "add", "origin", plain+repo)
		assertTokenWins(t, dir, srv, "origin")
	})

	t.Run("push URL", func(t *testing.T) {
		dir, srv, plain, withCredentials := setup(t)
		testutil.RunGit(t, dir, "remote", "add", "origin", plain+repo)
		testutil.RunGit(t, dir, "remote", "set-url", "--push", "origin", withCredentials+repo)
		assertTokenWins(t, dir, srv, "origin")
	})

	t.Run("bare repository named by GitDir", func(t *testing.T) {
		dir, srv, plain, withCredentials := setup(t)
		store := filepath.Join(t.TempDir(), "store.git")
		testutil.RunGit(t, "", "clone", "--bare", dir, store)
		testutil.RunGit(t, "", "--git-dir", store, "config", "url."+withCredentials+".insteadOf", plain)
		t.Setenv("GIT_CONFIG_COUNT", "1") // git reads safe.* only from outside the repository
		t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
		t.Setenv("GIT_CONFIG_VALUE_0", "explicit")

		_, err := PushWithOptions(context.Background(), PushOptions{
			Remote: plain + repo, RefSpecs: []string{"HEAD:refs/heads/main"}, Dir: store, GitDir: store,
		})
		require.NoError(t, err)
		srv.assertGotToken(t)
	})

	t.Run("not in the arguments", func(t *testing.T) {
		dir, _, _, withCredentials := setup(t)
		testutil.RunGit(t, dir, "remote", "add", "origin", withCredentials+repo)
		args := strings.Join(newCommand(context.Background(), dir, "push", "origin", "main").Args, " ")
		assert.NotContains(t, args, "password@")
		assert.NotContains(t, args, scopeTestToken)
	})

	t.Run("kept without a token", func(t *testing.T) {
		dir, srv, _, withCredentials := setup(t)
		t.Setenv(CheckpointTokenEnvVar, "")
		testutil.RunGit(t, dir, "remote", "add", "origin", withCredentials+repo)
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

func TestTokenScope_PushLeavesSubmodulesAlone(t *testing.T) {
	subSource := setupAuthScopeTest(t)
	main, sub := newAuthServer(t), newAuthServer(t)
	subBare := sub.bareRepo(t, "sub")
	main.bareRepo(t, "repo")
	seedMain(t, subSource, subBare)

	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "commit", "--allow-empty", "-m", "base") // git skips submodules in a root commit
	testutil.RunGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", subBare, "sub")
	subDir := filepath.Join(dir, "sub")
	testutil.RunGit(t, subDir, "remote", "set-url", "origin", sub.URL+"/org/sub.git")
	testutil.RunGit(t, subDir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-m", "not pushed")
	testutil.RunGit(t, dir, "add", "sub")
	testutil.RunGit(t, dir, "commit", "-m", "add submodule")
	testutil.RunGit(t, dir, "remote", "add", "origin", main.URL+"/org/repo.git")
	testutil.RunGit(t, dir, "config", "push.recurseSubmodules", "on-demand")
	t.Chdir(dir)

	require.NoError(t, pushMain(dir, "origin"))
	requests, _ := sub.seen()
	assert.Zero(t, requests)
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

	require.NoError(t, pushMain(dir, first.URL+"/org/repo.git"))
	second.assertContactedWithoutToken(t)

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

// localSSH makes git's ssh run the remote command locally below root, and returns
// the file it logs its arguments to.
func localSSH(t *testing.T, root string) string {
	t.Helper()
	log := filepath.ToSlash(filepath.Join(t.TempDir(), "ssh.log"))
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("GIT_SSH_COMMAND", `f() { echo "$*" >>"`+log+`"; for a; do :; done; cd "`+filepath.ToSlash(root)+`" && eval "$a"; }; f`)
	return log
}

func TestTokenScope_SSHPushURL(t *testing.T) {
	const sshURL = "git@push.invalid:org/ssh.git"
	setup := func(t *testing.T) (dir string, srv *authServer, sshLog string) {
		t.Helper()
		dir = setupAuthScopeTest(t)
		srv = newAuthServer(t)
		srv.setRequireAuth()
		srv.bareRepo(t, "repo")
		srv.bareRepo(t, "ssh")
		testutil.RunGit(t, dir, "remote", "add", "origin", srv.URL+"/org/repo.git")
		return dir, srv, localSSH(t, srv.Dir)
	}
	addPushURL := func(t *testing.T, dir, url string) {
		t.Helper()
		testutil.RunGit(t, dir, "config", "--add", "remote.origin.pushurl", url)
	}

	t.Run("HTTPS fetch URL", func(t *testing.T) {
		dir, srv, sshLog := setup(t)
		addPushURL(t, dir, sshURL)

		require.NoError(t, pushMain(dir, "origin"))
		assert.FileExists(t, sshLog)
		requests, _ := srv.seen()
		assert.Zero(t, requests)
		testutil.RunGit(t, dir, "rev-parse", "--verify", "refs/remotes/origin/main")
	})

	t.Run("with an HTTPS push URL", func(t *testing.T) {
		dir, srv, sshLog := setup(t)
		addPushURL(t, dir, sshURL)
		addPushURL(t, dir, srv.URL+"/org/repo.git")

		_, err := PushWithOptions(WithNonInteractiveSSH(context.Background()), PushOptions{
			Remote: "origin", RefSpecs: []string{"HEAD:refs/heads/main"}, Dir: dir,
		})
		require.NoError(t, err)
		srv.assertGotToken(t)
		logged, err := os.ReadFile(sshLog)
		require.NoError(t, err)
		assert.Contains(t, string(logged), "BatchMode=yes")
		testutil.RunGit(t, dir, "rev-parse", "--verify", "refs/remotes/origin/main")
	})

	t.Run("SSH fetch URL", func(t *testing.T) {
		dir, _, _ := setup(t)
		testutil.RunGit(t, dir, "remote", "set-url", "origin", "git@fetch.invalid:org/repo.git")
		addPushURL(t, dir, sshURL)

		assertRemoteURL(t, dir, "https://push.invalid/org/ssh.git", "push", "--push")
	})

	t.Run("SSH remote", func(t *testing.T) {
		dir, _, _ := setup(t)
		testutil.RunGit(t, dir, "remote", "set-url", "origin", "git@fetch.invalid:org/repo.git")

		assertRemoteURL(t, dir, "https://fetch.invalid/org/repo.git", "push", "--push")
		assertRemoteURL(t, dir, "https://fetch.invalid/org/repo.git", "fetch")
	})

	t.Run("several with an SSH fetch URL", func(t *testing.T) {
		dir, srv, sshLog := setup(t)
		testutil.RunGit(t, dir, "remote", "set-url", "origin", "git@fetch.invalid:org/repo.git")
		addPushURL(t, dir, srv.URL+"/org/repo.git")
		addPushURL(t, dir, sshURL)

		require.ErrorContains(t, pushMain(dir, "origin"), "https://push.invalid/org/ssh.git")
		srv.assertGotToken(t)
		assert.NoFileExists(t, sshLog)
	})
}

// assertRemoteURL checks that newCommand passes origin by name, so git updates its
// tracking refs, and that git resolves it to want.
func assertRemoteURL(t *testing.T, dir, want, subcommand string, getURLFlags ...string) {
	t.Helper()
	cmd := newCommand(context.Background(), dir, subcommand, "origin", "main")
	assert.Equal(t, []string{subcommand, "origin", "main"}, cmd.Args[len(cmd.Args)-3:])

	getURL := exec.CommandContext(context.Background(), "git", append(append([]string{"remote", "get-url"}, getURLFlags...), "origin")...)
	getURL.Dir, getURL.Env = dir, cmd.Env
	out, err := getURL.Output()
	require.NoError(t, err)
	assert.Equal(t, want, strings.TrimSpace(string(out)))
}

// The name selects this test for the Windows CI job, where git runs the helper
// with its bundled sh.
func TestCheckpointTokenHelper_WindowsAndUnix(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	t.Setenv(CheckpointTokenEnvVar, scopeTestToken)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")

	args := append(checkpointTokenArgs([]string{"https://git.invalid:8443"}), "credential", "fill")
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = t.TempDir()
	cmd.Stdin = strings.NewReader("protocol=https\nhost=git.invalid:8443\n\n")
	out, err := cmd.Output()
	require.NoError(t, err)
	lines := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
	assert.Contains(t, lines, "username=x-access-token")
	assert.Contains(t, lines, "password="+scopeTestToken)
}

func TestTokenOrigins(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{
		"https://git.example.com", "https://git.example.com:8443", "https://my_git-1.internal", "https://127.0.0.1:8443", "https://[::1]:8443",
	} {
		assert.Equal(t, []string{valid}, tokenOrigins([]string{valid + "/org/repo.git"}))
	}
	for _, host := range []string{
		"git.example.com.helper=x", "*.example.com", "git!example.com", "git;example.com", "git$example.com", "git'example.com", "git(example.com",
	} {
		assert.Empty(t, tokenOrigins([]string{"https://" + host + "/org/repo.git"}), host)
	}
}

// Git splits a "-c" option at its first "=", so a host with one could set the
// helper of another host.
func TestTokenScope_HostWithConfigSyntax(t *testing.T) {
	for _, target := range []string{
		"https://git.invalid.helper=!id>ran;x/org/repo.git",
		"git@git.invalid.helper=!id>ran;x:org/repo.git",
	} {
		t.Run(target, func(t *testing.T) {
			dir := setupAuthScopeTest(t)
			t.Setenv("GIT_TERMINAL_PROMPT", "0")
			cmd := newCommand(context.Background(), dir, "push", target, "main")

			// Ask for git.invalid's credentials with the options of that push.
			options := cmd.Args[1:slices.Index(cmd.Args, "push")]
			fill := exec.CommandContext(context.Background(), "git", append(slices.Clone(options), "credential", "fill")...)
			fill.Dir, fill.Env = dir, cmd.Env
			fill.Stdin = strings.NewReader("protocol=https\nhost=git.invalid\n\n")
			require.Error(t, fill.Run(), "no helper should answer")
			assert.NoFileExists(t, filepath.Join(dir, "ran"))
			assert.Empty(t, options)
		})
	}
}

func TestTokenAuthFailureNamesNetrc(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			dir := setupAuthScopeTest(t)
			srv := newAuthServer(t)
			srv.setRequireAuth()
			srv.setRejectStatus(status)
			target := srv.URL + "/org/repo.git"

			_, lsRemoteErr := LsRemoteInDir(context.Background(), dir, target)
			for _, err := range []error{pushMain(dir, target), fetchMain(dir, target), lsRemoteErr} {
				require.ErrorContains(t, err, ".netrc")
				require.ErrorContains(t, err, "persist-credentials")
				assert.NotContains(t, err.Error(), scopeTestToken)
			}

			t.Setenv(CheckpointTokenEnvVar, "")
			err := pushMain(dir, strings.Replace(target, "https://", "https://user:password@", 1))
			require.ErrorContains(t, err, "exit status")
			assert.Regexp(t, tokenAuthFailureRe, err.Error())
			assert.NotContains(t, err.Error(), ".netrc")
		})
	}
}
