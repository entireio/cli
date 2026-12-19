package remote

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/entireio/cli/cmd/entire/cli/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractRemoteFromArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want string
	}{
		{"fetch with URL", []string{"fetch", "--no-auto-gc", "https://github.com/org/repo.git", "refs/heads/main"}, "https://github.com/org/repo.git"},
		{"push with flags", []string{"push", "--no-verify", "--porcelain", "origin", "main"}, "origin"},
		{"ls-remote", []string{"ls-remote", "origin", "refs/heads/*"}, "origin"},
		{"fetch with filter", []string{"fetch", "--no-auto-gc", "--no-tags", "--filter=blob:none", "https://host/r.git", "+refs/heads/main:refs/tmp"}, "https://host/r.git"},
		{"empty args", []string{}, ""},
		{"subcommand only", []string{"fetch"}, ""},
		{"only flags", []string{"fetch", "--no-tags"}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, extractRemoteFromArgs(tt.args))
		})
	}
}

func TestResolveTargetForTokenAuth(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("HTTPS URL passes through as HTTPS", func(t *testing.T) {
		t.Parallel()
		got, proto := resolveTargetForTokenAuth(ctx, "https://github.com/org/repo.git")
		assert.Equal(t, "https://github.com/org/repo.git", got)
		assert.Equal(t, ProtocolHTTPS, proto)
	})

	t.Run("SSH SCP URL rewrites to HTTPS", func(t *testing.T) {
		t.Parallel()
		got, proto := resolveTargetForTokenAuth(ctx, "git@github.com:org/repo.git")
		assert.Equal(t, "https://github.com/org/repo.git", got)
		assert.Equal(t, ProtocolHTTPS, proto)
	})

	t.Run("SSH protocol URL rewrites to HTTPS without port", func(t *testing.T) {
		t.Parallel()
		got, proto := resolveTargetForTokenAuth(ctx, "ssh://git@git.example.com:2222/org/repo.git")
		assert.Equal(t, "https://git.example.com/org/repo.git", got)
		assert.Equal(t, ProtocolHTTPS, proto)
	})

	t.Run("git+ssh alias URL rewrites to HTTPS", func(t *testing.T) {
		t.Parallel()
		// This call site reaches deriveTokenOriginURL only through its own
		// ProtocolSSH check, so an alias admitted in that helper's allow-list
		// alone would still reach newCommand's default branch: no token, and
		// not even the SSH path's warning.
		got, proto := resolveTargetForTokenAuth(ctx, "git+ssh://git@github.com/org/repo.git")
		assert.Equal(t, "https://github.com/org/repo.git", got)
		assert.Equal(t, ProtocolHTTPS, proto)
	})

	t.Run("local path returns empty protocol", func(t *testing.T) {
		t.Parallel()
		got, proto := resolveTargetForTokenAuth(ctx, "/tmp/some-bare-repo")
		assert.Equal(t, "/tmp/some-bare-repo", got)
		assert.Empty(t, proto)
	})

	t.Run("nonexistent remote name returns empty protocol", func(t *testing.T) {
		t.Parallel()
		got, proto := resolveTargetForTokenAuth(ctx, "nonexistent-remote")
		assert.Equal(t, "nonexistent-remote", got)
		assert.Empty(t, proto)
	})
}

// Not parallel: uses t.Chdir()
func TestResolveTargetForTokenAuth_RemoteName_HTTPS(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")

	testutil.RunGit(t, tmpDir, "remote", "add", "origin", "https://github.com/org/repo.git")

	t.Chdir(tmpDir)

	got, proto := resolveTargetForTokenAuth(ctx, "origin")
	assert.Equal(t, "origin", got, "HTTPS remote names pass through unchanged")
	assert.Equal(t, ProtocolHTTPS, proto)
}

// Not parallel: uses t.Chdir()
func TestResolveTargetForTokenAuth_RemoteName_SSH_RewritesToHTTPS(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")

	testutil.RunGit(t, tmpDir, "remote", "add", "origin", "git@github.com:org/repo.git")

	t.Chdir(tmpDir)

	got, proto := resolveTargetForTokenAuth(ctx, "origin")
	assert.Equal(t, "https://github.com/org/repo.git", got)
	assert.Equal(t, ProtocolHTTPS, proto)
}

// Not parallel: uses t.Chdir()
func TestResolvePushCommandTarget(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name         string
		originURL    string
		settingsJSON string
		token        string
		target       string
		want         string
	}{
		{
			// Without checkpoint_remote configured the push should use the
			// remote name so git updates refs/remotes/origin/<branch> and
			// subsequent hasUnpushedBranchRef checks can short-circuit.
			name:         "no checkpoint remote keeps remote name",
			originURL:    "git@github.com:acme/app.git",
			settingsJSON: `{"enabled":true}`,
			target:       "origin",
			want:         "origin",
		},
		{
			// With token set but no checkpoint_remote, PushURL still returns
			// the coerced HTTPS URL but enabled=false. resolvePushCommandTarget
			// should still return the name — newCommand handles token coercion.
			name:         "no checkpoint remote with token keeps remote name",
			originURL:    "git@github.com:acme/app.git",
			settingsJSON: `{"enabled":true}`,
			token:        "push-token",
			target:       "origin",
			want:         "origin",
		},
		{
			// With checkpoint_remote configured, use the derived URL so the
			// push actually goes to the separate checkpoint repo.
			name:         "checkpoint remote routes to checkpoint URL",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			target:       "origin",
			want:         "https://github.com/acme/checkpoints.git",
		},
		{
			name:         "local path target stays unchanged",
			settingsJSON: `{"enabled":true}`,
			target:       "/tmp/bare-repo",
			want:         "/tmp/bare-repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			testutil.InitRepo(t, tmpDir)
			testutil.WriteFile(t, tmpDir, "f.txt", "init")
			testutil.GitAdd(t, tmpDir, "f.txt")
			testutil.GitCommit(t, tmpDir, "init")
			if tt.originURL != "" {
				testutil.RunGit(t, tmpDir, "remote", "add", "origin", tt.originURL)
			}
			if tt.settingsJSON != "" {
				testutil.WriteFile(t, tmpDir, ".entire/settings.json", tt.settingsJSON)
			}
			t.Chdir(tmpDir)
			if tt.token != "" {
				t.Setenv(CheckpointTokenEnvVar, tt.token)
			}

			got, err := resolvePushCommandTarget(ctx, tt.target)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Not parallel: uses t.Chdir()
func TestResolveFetchTarget(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")

	testutil.RunGit(t, tmpDir, "remote", "add", "origin", "https://github.com/org/repo.git")

	t.Chdir(tmpDir)

	t.Run("disabled returns remote name", func(t *testing.T) {
		target, err := ResolveFetchTarget(ctx, "origin")
		require.NoError(t, err)
		assert.Equal(t, "origin", target)
	})

	t.Run("enabled resolves remote to URL", func(t *testing.T) {
		testutil.WriteFile(
			t,
			tmpDir,
			".entire/settings.json",
			`{"enabled": true, "strategy_options": {"filtered_fetches": true}}`,
		)

		target, err := ResolveFetchTarget(ctx, "origin")
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/org/repo.git", target)
	})

	t.Run("URL target stays unchanged", func(t *testing.T) {
		target, err := ResolveFetchTarget(ctx, "https://github.com/org/repo.git")
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/org/repo.git", target)
	})

	t.Run("local path target stays unchanged", func(t *testing.T) {
		target, err := ResolveFetchTarget(ctx, "../repo.git")
		require.NoError(t, err)
		assert.Equal(t, "../repo.git", target)
	})
}

func TestFetch_Unshallow(t *testing.T) {
	t.Parallel()

	t.Run("Unshallow=true deepens a shallow repo", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		bareDir, cloneDir := setupShallowClone(t)
		require.True(t, isShallowRepository(ctx, cloneDir), "test setup should produce a shallow repo")

		out, err := Fetch(ctx, FetchOptions{
			Remote:    "file://" + bareDir,
			RefSpecs:  []string{"+refs/heads/main:refs/remotes/origin/main"},
			NoTags:    true,
			Unshallow: true,
			Dir:       cloneDir,
		})
		require.NoError(t, err, "fetch output: %s", out)

		assert.False(t, isShallowRepository(ctx, cloneDir),
			"Unshallow=true should remove shallow state when the repo is shallow")
	})

	t.Run("Unshallow=false leaves shallow state alone", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		bareDir, cloneDir := setupShallowClone(t)
		require.True(t, isShallowRepository(ctx, cloneDir))

		out, err := Fetch(ctx, FetchOptions{
			Remote:   "file://" + bareDir,
			RefSpecs: []string{"+refs/heads/main:refs/remotes/origin/main"},
			NoTags:   true,
			Dir:      cloneDir,
		})
		require.NoError(t, err, "fetch output: %s", out)

		assert.True(t, isShallowRepository(ctx, cloneDir),
			"a fetch without Unshallow must not silently convert a shallow repo to a full one")
	})
}

func TestFetch_Shallow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bareDir, _ := setupShallowClone(t)
	// Make a fresh non-shallow clone, then fetch with Shallow=true and check
	// .git/shallow appears.
	cloneDir := t.TempDir()
	runIsolatedGit(t, "", "clone", "--branch", "main", "file://"+bareDir, cloneDir)
	require.False(t, isShallowRepository(ctx, cloneDir), "fresh clone should not be shallow")

	out, err := Fetch(ctx, FetchOptions{
		Remote:   "file://" + bareDir,
		RefSpecs: []string{"+refs/heads/main:refs/remotes/origin/main"},
		NoTags:   true,
		Shallow:  true,
		Dir:      cloneDir,
	})
	require.NoError(t, err, "fetch output: %s", out)

	assert.True(t, isShallowRepository(ctx, cloneDir),
		"Shallow=true should request --depth=1 and leave the repo shallow")
}

// git pull fetches, then reads FETCH_HEAD to find what to merge. Entire's
// fetches run concurrently (hooks, background explain), so one that rewrites
// FETCH_HEAD in that window makes the user's pull fail with "no such ref was
// fetched" (#3399).
func TestFetch_LeavesFetchHeadAlone(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	bareDir := filepath.Join(tmpDir, "checkpoints.git")
	seedDir := filepath.Join(tmpDir, "seed")
	workDir := filepath.Join(tmpDir, "work")
	runIsolatedGit(t, "", "init", "--bare", bareDir)
	testutil.InitRepo(t, seedDir)
	testutil.WriteFile(t, seedDir, "f.txt", "cp")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "cp")
	runIsolatedGit(t, seedDir, "push", "--quiet", bareDir, "HEAD:refs/heads/entire/checkpoints/v1")
	testutil.InitRepo(t, workDir)

	fetchHead := filepath.Join(workDir, ".git", "FETCH_HEAD")
	const pullInFlight = "1111111111111111111111111111111111111111\t\tbranch 'main' of https://example.invalid/repo\n"
	require.NoError(t, os.WriteFile(fetchHead, []byte(pullInFlight), 0o600))

	out, err := Fetch(t.Context(), FetchOptions{
		Remote:   "file://" + bareDir,
		RefSpecs: []string{"+refs/heads/entire/checkpoints/v1:refs/entire-fetch-tmp/entire/checkpoints/v1"},
		NoTags:   true,
		NoFilter: true,
		Dir:      workDir,
	})
	require.NoError(t, err, "fetch output: %s", out)

	got, err := os.ReadFile(fetchHead)
	require.NoError(t, err)
	assert.Equal(t, pullInFlight, string(got), "an internal fetch must not rewrite the user's FETCH_HEAD")
}

// TestFetch_Depth verifies that Depth is ref-scoped: it fully fetches (heals)
// the named branch while leaving an independently-shallow branch shallow —
// unlike Unshallow, which is repo-global.
func TestFetch_Depth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmpDir := t.TempDir()
	bareDir := filepath.Join(tmpDir, "bare.git")
	seedDir := filepath.Join(tmpDir, "seed")
	runIsolatedGit(t, "", "init", "--bare", bareDir)

	testutil.InitRepo(t, seedDir)
	runIsolatedGit(t, seedDir, "remote", "add", "origin", bareDir)
	for _, c := range []string{"m1", "m2", "m3"} { // main: 3 commits
		testutil.WriteFile(t, seedDir, "f.txt", c)
		testutil.GitAdd(t, seedDir, "f.txt")
		testutil.GitCommit(t, seedDir, c)
	}
	runIsolatedGit(t, seedDir, "push", "origin", "HEAD:refs/heads/main")
	runIsolatedGit(t, seedDir, "checkout", "--orphan", "meta")
	runIsolatedGit(t, seedDir, "rm", "-rf", ".")
	for _, c := range []string{"c1", "c2"} { // meta: 2 commits
		testutil.WriteFile(t, seedDir, "g.txt", c)
		testutil.GitAdd(t, seedDir, "g.txt")
		testutil.GitCommit(t, seedDir, c)
	}
	runIsolatedGit(t, seedDir, "push", "origin", "HEAD:refs/heads/meta")

	// Shallow clone of main + shallow fetch of meta → both branches shallow.
	cloneDir := filepath.Join(tmpDir, "clone")
	runIsolatedGit(t, "", "clone", "--depth=1", "--single-branch", "--branch", "main", "file://"+bareDir, cloneDir)
	runIsolatedGit(t, cloneDir, "fetch", "--depth=1", "origin", "+refs/heads/meta:refs/remotes/origin/meta")
	require.True(t, isShallowRepository(ctx, cloneDir))
	require.Equal(t, 1, revListCount(t, cloneDir, "refs/remotes/origin/meta"))
	require.Equal(t, 1, revListCount(t, cloneDir, "refs/remotes/origin/main"))

	out, err := Fetch(ctx, FetchOptions{
		Remote:   "file://" + bareDir,
		RefSpecs: []string{"+refs/heads/meta:refs/remotes/origin/meta"},
		NoTags:   true,
		Depth:    1_000_000_000,
		Dir:      cloneDir,
	})
	require.NoError(t, err, "fetch output: %s", out)

	assert.Equal(t, 2, revListCount(t, cloneDir, "refs/remotes/origin/meta"),
		"Depth should fully fetch (heal) the named branch")
	assert.Equal(t, 1, revListCount(t, cloneDir, "refs/remotes/origin/main"),
		"Depth is ref-scoped: an independently-shallow branch must stay shallow")
	assert.True(t, isShallowRepository(ctx, cloneDir),
		"repo stays shallow because main is still bounded")
}

func revListCount(t *testing.T, dir, ref string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimSpace(testutil.RunGit(t, dir, "rev-list", "--count", ref)))
	require.NoError(t, err)
	return n
}

// setupShallowClone creates a bare origin, a seed repo with one commit pushed
// to it, a shallow (--depth=1) clone, and then advances origin by one more
// commit so that a subsequent fetch into the clone has work to do. Returns the
// bare origin path and the shallow clone path.
func setupShallowClone(t *testing.T) (bareDir, cloneDir string) {
	t.Helper()
	tmpDir := t.TempDir()
	bareDir = filepath.Join(tmpDir, "bare.git")
	seedDir := filepath.Join(tmpDir, "seed")
	cloneDir = filepath.Join(tmpDir, "clone")

	testutil.InitRepo(t, seedDir)
	testutil.WriteFile(t, seedDir, "f.txt", "init")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "init")

	runIsolatedGit(t, "", "init", "--bare", bareDir)
	runIsolatedGit(t, seedDir, "remote", "add", "origin", bareDir)
	runIsolatedGit(t, seedDir, "push", "origin", "HEAD:refs/heads/main")
	runIsolatedGit(t, "", "clone", "--depth=1", "--branch", "main", "file://"+bareDir, cloneDir)

	testutil.WriteFile(t, seedDir, "f.txt", "init\nnext\n")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "next")
	runIsolatedGit(t, seedDir, "push", "origin", "HEAD:refs/heads/main")

	return bareDir, cloneDir
}

func runIsolatedGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	testutil.RunGit(t, dir, args...)
}

func TestAppendCheckpointTokenEnv(t *testing.T) {
	t.Parallel()

	t.Run("adds token env vars", func(t *testing.T) {
		t.Parallel()
		env := appendCheckpointTokenEnv([]string{"PATH=/usr/bin", "HOME=/home/user"}, "my-secret-token")
		assert.Contains(t, env, "PATH=/usr/bin")
		assert.Contains(t, env, "HOME=/home/user")
		assert.Contains(t, env, "GIT_CONFIG_COUNT=1")
		assert.Contains(t, env, "GIT_CONFIG_KEY_0=http.extraHeader")
		wantAuth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:my-secret-token"))
		assert.Contains(t, env, "GIT_CONFIG_VALUE_0="+wantAuth)
	})

	t.Run("preserves existing GIT_CONFIG entries and appends at next index", func(t *testing.T) {
		t.Parallel()
		env := appendCheckpointTokenEnv([]string{
			"PATH=/usr/bin",
			"GIT_CONFIG_COUNT=2",
			"GIT_CONFIG_KEY_0=some.key",
			"GIT_CONFIG_VALUE_0=some-value",
			"GIT_CONFIG_KEY_1=other.key",
			"GIT_CONFIG_VALUE_1=other-value",
		}, "new-token")

		for _, e := range env {
			if e == "GIT_CONFIG_COUNT=2" {
				t.Error("old GIT_CONFIG_COUNT should have been replaced")
			}
		}

		assert.Contains(t, env, "GIT_CONFIG_COUNT=3")
		assert.Contains(t, env, "GIT_CONFIG_KEY_0=some.key")
		assert.Contains(t, env, "GIT_CONFIG_VALUE_0=some-value")
		assert.Contains(t, env, "GIT_CONFIG_KEY_1=other.key")
		assert.Contains(t, env, "GIT_CONFIG_VALUE_1=other-value")
		assert.Contains(t, env, "GIT_CONFIG_KEY_2=http.extraHeader")
		wantAuth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:new-token"))
		assert.Contains(t, env, "GIT_CONFIG_VALUE_2="+wantAuth)
	})

	t.Run("invalid GIT_CONFIG_COUNT falls back to zero", func(t *testing.T) {
		t.Parallel()
		env := appendCheckpointTokenEnv([]string{
			"PATH=/usr/bin",
			"GIT_CONFIG_COUNT=not-a-number",
		}, "tok")

		assert.Contains(t, env, "GIT_CONFIG_COUNT=1")
		assert.Contains(t, env, "GIT_CONFIG_KEY_0=http.extraHeader")
	})
}

func TestIsValidToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		token string
		valid bool
	}{
		{"normal token", "ghp_abc123XYZ", true},
		{"with hyphen and underscore", "token-with_special.chars", true},
		{"contains CR", "token\rinjection", false},
		{"contains LF", "token\ninjection", false},
		{"contains CRLF", "token\r\ninjection", false},
		{"contains null byte", "token\x00injection", false},
		{"contains tab", "token\tvalue", false},
		{"contains DEL", "token\x7Fvalue", false},
		{"contains bell", "token\x07value", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.valid, isValidToken(tt.token))
		})
	}
}

// Not parallel: uses t.Setenv()
func TestNewCommand_ControlCharsInToken(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "token\r\nEvil: injected-header")

	cmd := newCommand(context.Background(), "fetch", "https://github.com/org/repo.git")
	assert.Nil(t, cmd.Env, "env should not be set when token contains control characters")
}

// Not parallel: uses t.Setenv()
func TestNewCommand_NoToken(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "")

	cmd := newCommand(context.Background(), "fetch", "https://github.com/org/repo.git")
	assert.Nil(t, cmd.Stdin, "stdin should be nil")
	assert.Nil(t, cmd.Env, "env should not be set when token is empty")
}

// Not parallel: uses t.Setenv()
func TestNewCommand_WhitespaceToken(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "   ")

	cmd := newCommand(context.Background(), "fetch", "https://github.com/org/repo.git")
	assert.Nil(t, cmd.Env, "env should not be set when token is only whitespace")
}

// Not parallel: uses t.Setenv()
func TestNewCommand_HTTPS_InjectsToken(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "ghp_test123")

	cmd := newCommand(context.Background(), "fetch", "https://github.com/org/repo.git")
	require.NotNil(t, cmd.Env, "env should be set for HTTPS with token")

	envMap := envToMap(cmd.Env)
	assert.Equal(t, "1", envMap["GIT_CONFIG_COUNT"])
	assert.Equal(t, "http.extraHeader", envMap["GIT_CONFIG_KEY_0"])
	wantAuth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_test123"))
	assert.Equal(t, wantAuth, envMap["GIT_CONFIG_VALUE_0"])
}

// Not parallel: uses t.Setenv()
func TestNewCommand_SSH_URL_RewritesToHTTPSAndInjectsToken(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "ghp_test123")

	cmd := newCommand(context.Background(), "push", "git@github.com:org/repo.git", "main")

	assert.Contains(t, cmd.Args, "https://github.com/org/repo.git",
		"SSH target should be rewritten to HTTPS in args")
	assert.NotContains(t, cmd.Args, "git@github.com:org/repo.git",
		"original SSH target should be gone after rewrite")

	require.NotNil(t, cmd.Env, "env should be set after rewriting SSH to HTTPS")
	envMap := envToMap(cmd.Env)
	assert.Equal(t, "1", envMap["GIT_CONFIG_COUNT"])
	wantAuth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_test123"))
	assert.Equal(t, wantAuth, envMap["GIT_CONFIG_VALUE_0"])
}

// Not parallel: uses t.Setenv() and os.Stderr
// When rewrite can't produce a usable HTTPS URL (e.g. missing owner/repo), we
// fall back to the original SSH target and emit the one-shot warning.
func TestNewCommand_SSH_Unparseable_WarnsAndSkips(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "ghp_test123")

	sshTokenWarningOnce = sync.Once{}
	t.Cleanup(func() { sshTokenWarningOnce = sync.Once{} })

	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { os.Stderr = oldStderr })
	os.Stderr = w

	// ssh://host/ has no owner/repo — ParseURL fails, rewrite can't succeed,
	// but newCommand will still detect protocol as "" and skip without SSH warning.
	// Use an SSH SCP target with empty repo path instead: parses as SSH with
	// Host but owner/repo empty, so rewrite fails and protocol stays SSH.
	cmd := newCommand(context.Background(), "push", "ssh://git@host/", "main")

	w.Close()
	os.Stderr = oldStderr

	var buf [4096]byte
	n, _ := r.Read(buf[:]) //nolint:errcheck // test helper, EOF is expected
	_ = string(buf[:n])
	r.Close()

	// No HTTPS rewrite happened (URL couldn't be parsed into owner/repo), so
	// env is not set. Protocol is "" (ParseURL failed), so SSH warning doesn't
	// fire either — that's acceptable: the command runs against the original
	// SSH URL and will fail loudly via git itself.
	assert.Nil(t, cmd.Env, "env should NOT be set when SSH rewrite isn't possible")
	assert.Contains(t, cmd.Args, "ssh://git@host/", "original target unchanged when rewrite fails")
}

// Not parallel: uses t.Setenv()
func TestNewCommand_LocalPath_NoToken(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "ghp_test123")

	cmd := newCommand(context.Background(), "push", "/tmp/bare-repo", "main")
	assert.Nil(t, cmd.Env, "env should NOT be set for local path targets")
}

// newTLSTestServer creates an HTTPS test server that captures the Authorization header.
// Returns the server and a function to read the captured auth header and request count.
func newTLSTestServer(t *testing.T) (*httptest.Server, func() (auth string, count int)) {
	t.Helper()

	var (
		mu           sync.Mutex
		capturedAuth string
		requestCount int
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedAuth = r.Header.Get("Authorization")
		requestCount++
		mu.Unlock()

		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintln(w, "forbidden")
	}))
	t.Cleanup(srv.Close)

	return srv, func() (string, int) {
		mu.Lock()
		defer mu.Unlock()
		return capturedAuth, requestCount
	}
}

func setupTokenTestRepo(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")
	t.Chdir(tmpDir)
	return tmpDir
}

// Not parallel: uses t.Chdir()
func TestCheckpointToken_HTTPSServer_SendsAuthHeader(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "test-token-abc123")

	srv, getCapture := newTLSTestServer(t)
	tmpDir := setupTokenTestRepo(t)

	target := srv.URL + "/org/repo.git"
	cmd := newCommand(context.Background(),
		"fetch", target, "+refs/heads/main:refs/remotes/origin/main")
	cmd.Dir = tmpDir
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_SSL_NO_VERIFY=1")
	_ = cmd.Run() //nolint:errcheck // expected to fail against test server

	auth, count := getCapture()
	require.Positive(t, count, "server should have received at least one request")
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:test-token-abc123"))
	assert.Equal(t, wantAuth, auth,
		"git should send the token as a Basic Authorization header")
}

// Not parallel: uses t.Chdir()
func TestCheckpointToken_HTTPSServer_NoTokenNoHeader(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "")

	srv, getCapture := newTLSTestServer(t)
	tmpDir := setupTokenTestRepo(t)

	target := srv.URL + "/org/repo.git"
	cmd := newCommand(context.Background(),
		"fetch", target, "+refs/heads/main:refs/remotes/origin/main")
	cmd.Dir = tmpDir
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_SSL_NO_VERIFY=1")

	_ = cmd.Run() //nolint:errcheck // expected to fail against test server

	auth, count := getCapture()
	require.Positive(t, count, "server should have received at least one request")
	assert.Empty(t, auth, "no Authorization header should be sent without token")
}

// Not parallel: uses t.Chdir()
func TestCheckpointToken_HTTPSServer_LsRemoteSendsAuthHeader(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "push-token-xyz789")

	srv, getCapture := newTLSTestServer(t)
	tmpDir := setupTokenTestRepo(t)

	target := srv.URL + "/org/repo.git"
	cmd := newCommand(context.Background(),
		"ls-remote", target)
	cmd.Dir = tmpDir
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_SSL_NO_VERIFY=1")

	_ = cmd.Run() //nolint:errcheck // expected to fail against test server

	auth, count := getCapture()
	require.Positive(t, count, "server should have received at least one request")
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:push-token-xyz789"))
	assert.Equal(t, wantAuth, auth,
		"git ls-remote should send the token as a Basic Authorization header")
}

// Not parallel: uses t.Setenv()
func TestNewCommand_GIT_TERMINAL_PROMPT_Coexistence(t *testing.T) {
	t.Setenv(CheckpointTokenEnvVar, "coexist-token")

	cmd := newCommand(context.Background(),
		"fetch", "--no-auto-gc", "--no-tags", "--filter=blob:none", "https://github.com/org/repo.git", "refs/heads/main")
	require.NotNil(t, cmd.Env)

	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")

	envMap := envToMap(cmd.Env)
	assert.Equal(t, "1", envMap["GIT_CONFIG_COUNT"])
	wantAuth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:coexist-token"))
	assert.Equal(t, wantAuth, envMap["GIT_CONFIG_VALUE_0"])
	assert.Equal(t, "0", envMap["GIT_TERMINAL_PROMPT"])
}

func TestIsURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		val  string
		want bool
	}{
		{"remote name", "origin", false},
		{"SSH SCP", "git@github.com:org/repo.git", true},
		{"HTTPS", "https://github.com/org/repo.git", true},
		{"SSH protocol", "ssh://git@github.com/org/repo.git", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsURL(tt.val))
		})
	}
}

func TestIsLocalPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		val  string
		want bool
	}{
		{"remote name", "origin", false},
		{"absolute path", "/tmp/repo.git", true},
		{"current dir relative", "./repo.git", true},
		{"parent relative", "../repo.git", true},
		{"https", "https://github.com/org/repo.git", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, isLocalPath(tt.val))
		})
	}
}

// envToMap converts an env slice to a map for easy assertions.
// For duplicate keys, the last value wins.
func envToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, e := range env {
		k, v, ok := strings.Cut(e, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

// gitConfigBool reads a local git config key and reports whether it is set to a
// true value. Missing keys and read errors report false.
func gitConfigBool(ctx context.Context, dir, key string) bool {
	cmd := exec.CommandContext(ctx, "git", "config", "--local", "--get", "--type=bool", key)
	cmd.Env = testutil.GitIsolatedEnv()
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// TestFetch_FilteredURLFetchMarksNewRemoteSkipped verifies that when a filtered
// fetch from a URL creates a new URL-keyed remote section, that section is
// excluded from `git fetch --all` / `git remote update` — otherwise every
// checkpoint URL ever fetched from lingers as a phantom remote that bulk
// fetches keep dialing.
func TestFetch_FilteredURLFetchMarksNewRemoteSkipped(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	originBare := filepath.Join(tmpDir, "origin.git")
	checkpointBare := filepath.Join(tmpDir, "checkpoints.git")
	seedDir := filepath.Join(tmpDir, "seed")
	cloneDir := filepath.Join(tmpDir, "clone")

	testutil.InitRepo(t, seedDir)
	testutil.WriteFile(t, seedDir, "f.txt", "init")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "init")

	// Separate origin and checkpoint repos, mirroring the real setup where
	// checkpoints are fetched by URL from a repo that is not origin.
	runIsolatedGit(t, "", "init", "--bare", originBare)
	runIsolatedGit(t, "", "init", "--bare", checkpointBare)
	runIsolatedGit(t, checkpointBare, "config", "uploadpack.allowFilter", "true")
	runIsolatedGit(t, seedDir, "push", originBare, "HEAD:refs/heads/main")
	runIsolatedGit(t, "", "clone", "--branch", "main", "file://"+originBare, cloneDir)

	// A commit only in the checkpoint repo so the filtered fetch has
	// something to transfer.
	testutil.WriteFile(t, seedDir, "f.txt", "init\nnext\n")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "next")
	runIsolatedGit(t, seedDir, "push", checkpointBare, "HEAD:refs/heads/main")

	// Filtered fetches read .entire settings from the CWD repo.
	testutil.WriteFile(
		t,
		cloneDir,
		".entire/settings.json",
		`{"enabled": true, "strategy_options": {"filtered_fetches": true}}`,
	)
	t.Chdir(cloneDir)

	fetchURL := "file://" + checkpointBare
	out, err := Fetch(ctx, FetchOptions{
		Remote:   fetchURL,
		RefSpecs: []string{"+refs/heads/main:refs/entire-fetch-tmp/main"},
		NoTags:   true,
		Dir:      cloneDir,
	})
	require.NoError(t, err, "fetch output: %s", out)

	// Sanity: git recorded the URL-keyed promisor entry for the filtered fetch.
	require.True(t, gitConfigBool(ctx, cloneDir, "remote."+fetchURL+".promisor"),
		"expected git to record a promisor entry for the filtered URL fetch")

	assert.True(t, gitConfigBool(ctx, cloneDir, "remote."+fetchURL+".skipFetchAll"),
		"URL-keyed promisor entry should be excluded from git fetch --all")

	// git fetch --all must no longer dial the phantom entry: with the
	// checkpoint repo gone, --all only succeeds if the URL-keyed entry is
	// skipped (origin is still reachable).
	require.NoError(t, os.RemoveAll(checkpointBare))
	runIsolatedGit(t, cloneDir, "fetch", "--all", "--no-auto-gc")
}

// TestFetch_FailedFilteredFetchStillStampsNewRemote guards the resume
// regression: git writes remote.<url>.promisor eagerly during connection
// setup, so a filtered fetch that then fails (e.g. a missing ref) still leaves
// the phantom remote behind. The stamp must land anyway — otherwise the section
// exists on the next attempt, never looks new again, and lingers unstamped.
func TestFetch_FailedFilteredFetchStillStampsNewRemote(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	originBare := filepath.Join(tmpDir, "origin.git")
	checkpointBare := filepath.Join(tmpDir, "checkpoints.git")
	seedDir := filepath.Join(tmpDir, "seed")
	cloneDir := filepath.Join(tmpDir, "clone")

	testutil.InitRepo(t, seedDir)
	testutil.WriteFile(t, seedDir, "f.txt", "init")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "init")

	runIsolatedGit(t, "", "init", "--bare", originBare)
	runIsolatedGit(t, "", "init", "--bare", checkpointBare)
	runIsolatedGit(t, checkpointBare, "config", "uploadpack.allowFilter", "true")
	runIsolatedGit(t, seedDir, "push", originBare, "HEAD:refs/heads/main")
	runIsolatedGit(t, "", "clone", "--branch", "main", "file://"+originBare, cloneDir)

	testutil.WriteFile(
		t,
		cloneDir,
		".entire/settings.json",
		`{"enabled": true, "strategy_options": {"filtered_fetches": true}}`,
	)
	t.Chdir(cloneDir)

	fetchURL := "file://" + checkpointBare
	// Fetch a ref that does not exist on the checkpoint remote: the command
	// fails, but git has already recorded the URL-keyed promisor section.
	_, err := Fetch(ctx, FetchOptions{
		Remote:   fetchURL,
		RefSpecs: []string{"+refs/heads/does-not-exist:refs/entire-fetch-tmp/x"},
		NoTags:   true,
		Dir:      cloneDir,
	})
	require.Error(t, err, "fetch of a missing ref should fail")

	require.True(t, gitConfigBool(ctx, cloneDir, "remote."+fetchURL+".promisor"),
		"git records the promisor section even when the fetch fails")
	assert.True(t, gitConfigBool(ctx, cloneDir, "remote."+fetchURL+".skipFetchAll"),
		"a phantom remote left by a failed fetch must still be stamped")
}

// TestFetch_UnfilteredFetchDoesNotCreateConfigSection verifies the stamp is
// gated on a filtered fetch: a plain (unfiltered) URL fetch records no
// URL-keyed section, so we must not invent a remote.<url> config section.
func TestFetch_UnfilteredFetchDoesNotCreateConfigSection(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	bareDir := filepath.Join(tmpDir, "bare.git")
	seedDir := filepath.Join(tmpDir, "seed")
	cloneDir := filepath.Join(tmpDir, "clone")

	testutil.InitRepo(t, seedDir)
	testutil.WriteFile(t, seedDir, "f.txt", "init")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "init")

	runIsolatedGit(t, "", "init", "--bare", bareDir)
	runIsolatedGit(t, seedDir, "remote", "add", "origin", bareDir)
	runIsolatedGit(t, seedDir, "push", "origin", "HEAD:refs/heads/main")
	runIsolatedGit(t, "", "clone", "--branch", "main", "file://"+bareDir, cloneDir)

	testutil.WriteFile(
		t,
		cloneDir,
		".entire/settings.json",
		`{"enabled": true, "strategy_options": {"filtered_fetches": true}}`,
	)
	t.Chdir(cloneDir)

	fetchURL := "file://" + bareDir
	out, err := Fetch(ctx, FetchOptions{
		Remote:   fetchURL,
		RefSpecs: []string{"+refs/heads/main:refs/remotes/origin/main"},
		NoTags:   true,
		NoFilter: true,
		Dir:      cloneDir,
	})
	require.NoError(t, err, "fetch output: %s", out)

	assert.False(t, gitConfigBool(ctx, cloneDir, "remote."+fetchURL+".promisor"))
	assert.False(t, gitConfigBool(ctx, cloneDir, "remote."+fetchURL+".skipFetchAll"))
}

// TestFetch_ExistingURLRemoteNotReStamped verifies we only stamp remotes we
// create: a filtered fetch from a URL that already has a remote.<url> section
// must leave that section as-is rather than rewriting the user's git config.
func TestFetch_ExistingURLRemoteNotReStamped(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	originBare := filepath.Join(tmpDir, "origin.git")
	checkpointBare := filepath.Join(tmpDir, "checkpoints.git")
	seedDir := filepath.Join(tmpDir, "seed")
	cloneDir := filepath.Join(tmpDir, "clone")

	testutil.InitRepo(t, seedDir)
	testutil.WriteFile(t, seedDir, "f.txt", "init")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "init")

	runIsolatedGit(t, "", "init", "--bare", originBare)
	runIsolatedGit(t, "", "init", "--bare", checkpointBare)
	runIsolatedGit(t, checkpointBare, "config", "uploadpack.allowFilter", "true")
	runIsolatedGit(t, seedDir, "push", originBare, "HEAD:refs/heads/main")
	runIsolatedGit(t, "", "clone", "--branch", "main", "file://"+originBare, cloneDir)

	testutil.WriteFile(t, seedDir, "f.txt", "init\nnext\n")
	testutil.GitAdd(t, seedDir, "f.txt")
	testutil.GitCommit(t, seedDir, "next")
	runIsolatedGit(t, seedDir, "push", checkpointBare, "HEAD:refs/heads/main")

	testutil.WriteFile(
		t,
		cloneDir,
		".entire/settings.json",
		`{"enabled": true, "strategy_options": {"filtered_fetches": true}}`,
	)
	t.Chdir(cloneDir)

	fetchURL := "file://" + checkpointBare
	// Simulate a pre-existing URL-keyed remote (e.g. a phantom left by an older
	// CLI). Its presence means the section already exists before our fetch.
	runIsolatedGit(t, cloneDir, "config", "--local", "remote."+fetchURL+".promisor", "true")

	out, err := Fetch(ctx, FetchOptions{
		Remote:   fetchURL,
		RefSpecs: []string{"+refs/heads/main:refs/entire-fetch-tmp/main"},
		NoTags:   true,
		Dir:      cloneDir,
	})
	require.NoError(t, err, "fetch output: %s", out)

	assert.False(t, gitConfigBool(ctx, cloneDir, "remote."+fetchURL+".skipFetchAll"),
		"a remote that already existed must not be stamped")
}

// TestMarkRemoteSkipped_SetsSkipFetchAll verifies the helper stamps skipFetchAll.
func TestMarkRemoteSkipped_SetsSkipFetchAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)

	const url = "https://example.com/org/checkpoints.git"
	markRemoteSkipped(ctx, repoDir, url)

	assert.True(t, gitConfigBool(ctx, repoDir, "remote."+url+".skipFetchAll"))
}

// TestGitRemoteSectionExists reports true only once a remote.<url>.* key is set.
func TestGitRemoteSectionExists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)

	const url = "https://example.com/org/checkpoints.git"
	assert.False(t, gitRemoteSectionExists(ctx, repoDir, url))

	runIsolatedGit(t, repoDir, "config", "--local", "remote."+url+".promisor", "true")
	assert.True(t, gitRemoteSectionExists(ctx, repoDir, url))
}

// TestGitRemoteSectionExists_ExactSubsectionMatch verifies the check compares
// the whole URL subsection, not a prefix: a longer URL that shares a prefix
// (e.g. ".../repo.git") must not make a shorter one (".../repo") look present.
func TestGitRemoteSectionExists_ExactSubsectionMatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)

	const longURL = "https://example.com/org/repo.git"
	const shortURL = "https://example.com/org/repo"
	runIsolatedGit(t, repoDir, "config", "--local", "remote."+longURL+".promisor", "true")

	assert.True(t, gitRemoteSectionExists(ctx, repoDir, longURL),
		"the exact URL section is present")
	assert.False(t, gitRemoteSectionExists(ctx, repoDir, shortURL),
		"a prefix of an existing URL section must not count as present")
}

// TestStampNewlyCreatedRemote_StampsUnderCancelledContext guards the timed-out
// fetch case: git records the promisor section before the fetch times out, so
// the stamp must still land even though the fetch context is already cancelled.
func TestStampNewlyCreatedRemote_StampsUnderCancelledContext(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)

	const url = "https://example.com/org/checkpoints.git"
	// Simulate git having recorded the promisor section during a fetch that
	// then timed out.
	runIsolatedGit(t, repoDir, "config", "--local", "remote."+url+".promisor", "true")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // parent context already done, as after a timed-out fetch

	stampNewlyCreatedRemote(ctx, repoDir, url)

	assert.True(t, gitConfigBool(context.Background(), repoDir, "remote."+url+".skipFetchAll"),
		"stamp must land even though the parent context is cancelled")
}

// isolatedSSHEnv returns a hermetic env slice for withBatchModeSSH tests: a
// fresh HOME with no .gitconfig and system/global config lookups disabled, so
// the effective ssh command resolution isn't polluted by the host machine's
// real git config. extra entries (e.g. GIT_SSH_COMMAND, GIT_SSH, or a
// GIT_CONFIG_GLOBAL pointing at a fixture config) are appended on top.
func isolatedSSHEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
	}
	return append(env, extra...)
}

func TestWithBatchModeSSH(t *testing.T) {
	t.Parallel()

	// gitConfigFile writes a minimal gitconfig with core.sshCommand set and
	// returns a GIT_CONFIG_GLOBAL env entry pointing at it.
	gitConfigFile := func(t *testing.T, sshCommand string) string {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "gitconfig")
		content := fmt.Sprintf("[core]\n\tsshCommand = %s\n", sshCommand)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return "GIT_CONFIG_GLOBAL=" + path
	}

	tests := []struct {
		name string
		in   func(t *testing.T) []string
		want string
	}{
		{
			name: "no existing GIT_SSH_COMMAND or config defaults to ssh",
			in:   func(t *testing.T) []string { return isolatedSSHEnv(t) },
			want: "ssh -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "preserves and extends a custom ssh command",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=ssh -i /home/me/.ssh/id")
			},
			want: "ssh -i /home/me/.ssh/id -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "GIT_SSH_COMMAND with explicit BatchMode=yes is left untouched",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
			},
			want: "ssh -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "GIT_SSH_COMMAND with explicit BatchMode=no is respected, not overridden",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=ssh -o BatchMode=no")
			},
			want: "ssh -o BatchMode=no -o ConnectTimeout=60",
		},
		{
			name: "blank GIT_SSH_COMMAND falls back to ssh",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=   ")
			},
			want: "ssh -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "core.sshCommand git config is used as the base when env is unset",
			in: func(t *testing.T) []string {
				cfg := gitConfigFile(t, "ssh -i /home/me/.ssh/work_key")
				return isolatedSSHEnv(t, cfg)
			},
			want: "ssh -i /home/me/.ssh/work_key -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "GIT_SSH_COMMAND env takes precedence over core.sshCommand config",
			in: func(t *testing.T) []string {
				cfg := gitConfigFile(t, "ssh -i /home/me/.ssh/work_key")
				return isolatedSSHEnv(t, cfg, "GIT_SSH_COMMAND=ssh -i /home/me/.ssh/personal_key")
			},
			want: "ssh -i /home/me/.ssh/personal_key -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "GIT_SSH is used only when neither env GIT_SSH_COMMAND nor config are set",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH=/usr/local/bin/custom-ssh")
			},
			want: "/usr/local/bin/custom-ssh -o BatchMode=yes",
		},
		{
			name: "GIT_SSH path is quoted for the shell git runs GIT_SSH_COMMAND through",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, `GIT_SSH=C:\Program Files\it's\ssh.exe`)
			},
			want: `'C:\Program Files\it'\''s\ssh.exe' -o BatchMode=yes -o ConnectTimeout=60`,
		},
		{
			name: "unrelated substring containing BatchMode-like text does not count as explicit",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, `GIT_SSH_COMMAND=ssh -o ProxyCommand="connect -H proxy NoBatchModeHereEither"`)
			},
			want: `ssh -o ProxyCommand="connect -H proxy NoBatchModeHereEither" -o BatchMode=yes -o ConnectTimeout=60`,
		},
		{
			name: "explicit ConnectTimeout is left untouched",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=ssh -o ConnectTimeout=5")
			},
			want: "ssh -o ConnectTimeout=5 -o BatchMode=yes",
		},
		{
			name: "absolute OpenSSH path gets ConnectTimeout",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=/usr/bin/ssh -i key")
			},
			want: "/usr/bin/ssh -i key -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "plink that already runs -batch is left untouched",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=plink -batch")
			},
			want: "plink -batch",
		},
		{
			name: "plink gets -batch, not -o options it rejects",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=plink.exe -i key.ppk")
			},
			want: "plink.exe -i key.ppk -batch",
		},
		{
			name: "single-quoted plink path with spaces is recognized",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, `GIT_SSH_COMMAND='C:\Program Files\PuTTY\plink.exe'`)
			},
			want: `'C:\Program Files\PuTTY\plink.exe' -batch`,
		},
		{
			name: "GIT_SSH plink path with spaces is quoted as one word",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, `GIT_SSH=C:\Program Files\PuTTY\PLINK.EXE`)
			},
			want: `'C:\Program Files\PuTTY\PLINK.EXE' -batch`,
		},
		{
			name: "GIT_SSH TortoisePlink needs nothing: git passes -batch itself",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, `GIT_SSH=C:\TortoiseGit\bin\TortoisePlink.exe`)
			},
			want: "",
		},
		{
			name: "GIT_SSH_VARIANT=plink declares a wrapper as plink",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=my-wrapper", "GIT_SSH_VARIANT=plink")
			},
			want: "my-wrapper -batch",
		},
		{
			name: "GIT_SSH_VARIANT=ssh declares a wrapper as OpenSSH",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=my-wrapper", "GIT_SSH_VARIANT=ssh")
			},
			want: "my-wrapper -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "ssh.variant=simple config takes no options",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=my-wrapper", rawGitConfigFile(t, "[ssh]\n\tvariant = simple\n"))
			},
			want: "my-wrapper",
		},
		{
			name: "variant auto still detects plink from the program name",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, `GIT_SSH=C:\PuTTY\plink.exe`, rawGitConfigFile(t, "[ssh]\n\tvariant = auto\n"))
			},
			want: `'C:\PuTTY\plink.exe' -batch`,
		},
		{
			name: "GIT_SSH_VARIANT=auto still gives OpenSSH its timeout",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=ssh", "GIT_SSH_VARIANT=auto")
			},
			want: "ssh -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "unreadable git config leaves the user's ssh command alone",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, rawGitConfigFile(t, "[core\n\tsshCommand = my-ssh\n"))
			},
			want: "",
		},
		{
			name: "unreadable git config does not stop extending GIT_SSH_COMMAND",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=ssh", rawGitConfigFile(t, "[core\n\tsshCommand = my-ssh\n"))
			},
			want: "ssh -o BatchMode=yes -o ConnectTimeout=60",
		},
		{
			name: "unreadable git config leaves a GIT_SSH plink alone",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH=plink", rawGitConfigFile(t, "[core\n\tsshCommand = my-ssh\n"))
			},
			want: "",
		},
		{
			name: "plink flags are case-sensitive: -BATCH is not -batch",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=plink -BATCH")
			},
			want: "plink -BATCH -batch",
		},
		{
			name: "GIT_SSH_VARIANT env beats ssh.variant config",
			in: func(t *testing.T) []string {
				return isolatedSSHEnv(t, "GIT_SSH_COMMAND=my-wrapper", "GIT_SSH_VARIANT=plink",
					rawGitConfigFile(t, "[ssh]\n\tvariant = simple\n"))
			},
			want: "my-wrapper -batch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := tt.in(t)
			out := withBatchModeSSH(context.Background(), in)
			got, ok := envToMap(out)["GIT_SSH_COMMAND"]
			if tt.want == "" {
				assert.False(t, ok, "GIT_SSH_COMMAND should not be set")
				assert.Equal(t, in, out, "env should be returned unchanged")
				return
			}
			assert.True(t, ok, "GIT_SSH_COMMAND should be set")
			assert.Equal(t, tt.want, got)
		})
	}
}

// rawGitConfigFile writes content as a global gitconfig and returns the
// GIT_CONFIG_GLOBAL env entry pointing at it.
func rawGitConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return "GIT_CONFIG_GLOBAL=" + path
}

func TestUnreachableRemoteLine(t *testing.T) {
	t.Parallel()
	pushErr := func(output string) error {
		return fmt.Errorf("push 2 checkpoint refs: %w", &PushError{cause: errors.New("exit status 128"), detail: output, output: output})
	}
	tests := []struct {
		name string
		err  error
		want string
		ok   bool
	}{
		{
			name: "ssh connect refused",
			err: pushErr("ssh: connect to host github.com port 22: Connection refused\n" +
				"fatal: Could not read from remote repository."),
			want: "ssh: connect to host github.com port 22: Connection refused",
			ok:   true,
		},
		{
			name: "ssh unresolvable host",
			err:  pushErr("ssh: Could not resolve hostname github.invalid: nodename nor servname provided"),
			want: "ssh: Could not resolve hostname github.invalid: nodename nor servname provided",
			ok:   true,
		},
		{
			name: "https unresolvable host, credentials redacted",
			err:  pushErr("fatal: unable to access 'https://bob:hunter2@git.example.com/x.git/': Could not resolve host: git.example.com"),
			want: "unable to access 'https://git.example.com/x.git/': Could not resolve host: git.example.com",
			ok:   true,
		},
		{
			name: "https connect failure",
			err:  pushErr("fatal: unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443 after 75003 ms: Couldn't connect to server"),
			want: "unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443 after 75003 ms: Couldn't connect to server",
			ok:   true,
		},
		{
			name: "plain error without PushError",
			err:  errors.New("git push: exit status 128 (ssh: connect to host h port 22: Operation timed out)"),
			want: "git push: exit status 128 (ssh: connect to host h port 22: Operation timed out)",
			ok:   true,
		},
		{
			name: "remote's own hook failing to resolve a host means the remote was reached",
			err:  pushErr("remote: curl: (6) Could not resolve host: ci.internal\n ! [remote rejected] refs/x -> refs/x (pre-receive hook declined)"),
		},
		{
			name: "mid-upload curl timeout means the remote was reached",
			err:  pushErr("error: RPC failed; curl 28 Operation timed out after 300000 milliseconds with 0 bytes received\nsend-pack: unexpected disconnect while reading sideband packet"),
		},
		{
			name: "auth failure is not unreachability",
			err: pushErr("git@github.com: Permission denied (publickey).\n" +
				"fatal: Could not read from remote repository."),
		},
		{
			name: "non-fast-forward rejection",
			err:  pushErr(" ! [rejected]        refs/x -> refs/x (non-fast-forward)\nerror: failed to push some refs"),
		},
		{name: "nil", err: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := UnreachableRemoteLine(tt.err)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestWithBatchModeSSH_PreservesOtherVarsWithoutDuplicating(t *testing.T) {
	t.Parallel()

	env := isolatedSSHEnv(t, "GIT_SSH_COMMAND=ssh")
	env = append(env, "SOME_OTHER_VAR=value")
	out := withBatchModeSSH(context.Background(), env)

	count := 0
	for _, e := range out {
		if strings.HasPrefix(e, "GIT_SSH_COMMAND=") {
			count++
		}
	}
	assert.Equal(t, 1, count, "should not duplicate GIT_SSH_COMMAND")

	m := envToMap(out)
	assert.Equal(t, "value", m["SOME_OTHER_VAR"])
	assert.Equal(t, "ssh -o BatchMode=yes -o ConnectTimeout=60", m["GIT_SSH_COMMAND"])
}

// TestNewCommand_NonInteractiveSSH verifies that a checkpoint git command built
// under a non-interactive context carries GIT_SSH_COMMAND with BatchMode=yes, so
// an SSH push cannot hang on a passphrase prompt (issue #1523). Without the
// marker, the command is left untouched so foreground commands keep interactive
// prompting.
func TestNewCommand_NonInteractiveSSH(t *testing.T) {
	// Not parallel: manipulates the checkpoint token env var.
	t.Setenv(CheckpointTokenEnvVar, "") // ensure SSH/no-token path

	t.Run("marked context adds BatchMode", func(t *testing.T) {
		ctx := WithNonInteractiveSSH(context.Background())
		cmd := newCommand(ctx, "push", "--no-verify", "origin", "entire/checkpoints/v1")
		sshCmd, ok := envToMap(cmd.Env)["GIT_SSH_COMMAND"]
		assert.True(t, ok, "non-interactive command must set GIT_SSH_COMMAND")
		assert.Contains(t, sshCmd, "BatchMode=yes")
	})

	t.Run("unmarked context leaves env untouched", func(t *testing.T) {
		cmd := newCommand(context.Background(), "push", "--no-verify", "origin", "entire/checkpoints/v1")
		// No token and no marker: newCommand should not populate cmd.Env, so no
		// BatchMode is injected and the process inherits the parent environment.
		assert.Nil(t, cmd.Env, "unmarked command should not set a custom env")
	})
}

func TestLooksLikeSSHAuthFailure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want bool
	}{
		{"git push: Permission denied (publickey).", true},
		{"Permission denied (publickey,password).", true},
		{"ERROR: Permission denied (publickey).\r\nfatal: Could not read from remote repository.", true},
		{"fatal: Could not read from remote repository.", false}, // generic transport epilogue, not auth
		{"ssh: connect to host example.com port 22: Connection refused\nfatal: Could not read from remote repository.", false},
		{"enter passphrase for key '/home/me/.ssh/id_rsa':", false},
		{"non-fast-forward", false},
		{"Connection timed out", false},
		{"", false},
	}
	for _, tt := range cases {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, LooksLikeSSHAuthFailure(tt.in))
		})
	}
}

func TestIsNonInteractiveSSH(t *testing.T) {
	t.Parallel()
	assert.False(t, IsNonInteractiveSSH(context.Background()))
	assert.True(t, IsNonInteractiveSSH(WithNonInteractiveSSH(context.Background())))
}

func TestFormatGitCommandError_RedactsRemoteURL(t *testing.T) {
	t.Parallel()

	remote := "https://user:hunter2@github.com/org/repo.git"
	// Output() populates ExitError.Stderr (Run() does not).
	cmd := exec.CommandContext(context.Background(), "sh", "-c",
		fmt.Sprintf(`printf 'fatal: repository "%s" not found\n' >&2; exit 128`, remote))
	_, err := cmd.Output()
	require.Error(t, err)

	formatted := formatGitCommandError(context.Background(), err, remote)
	require.Error(t, formatted)
	msg := formatted.Error()
	assert.NotContains(t, msg, "hunter2")
	assert.NotContains(t, msg, "user:hunter2")
	assert.Contains(t, msg, RedactURL(remote))
}

// The rejection reason lives in the combined output, not ExitError.Stderr, so a
// bare "exit status 1" is all a caller used to get for a ref the remote refused.
func TestFormatGitPushError_SurfacesRemoteRejection(t *testing.T) {
	t.Parallel()

	const reason = "push declined due to repository rule violations"
	cmd := exec.CommandContext(context.Background(), "sh", "-c",
		fmt.Sprintf(`printf '! [remote rejected] refs/entire/checkpoints/W1/X -> refs/entire/checkpoints/W1/X (%s)\n' >&2; exit 1`, reason))
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	// Precondition: CombinedOutput leaves Stderr empty, which is why
	// formatGitCommandError cannot be reused here.
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Empty(t, exitErr.Stderr)

	formatted := formatGitPushError(context.Background(), err, output, "origin")
	require.Error(t, formatted)
	assert.Contains(t, formatted.Error(), reason)
	assert.ErrorIs(t, formatted, err)
}

func TestFormatGitPushError_RedactsRemoteURL(t *testing.T) {
	t.Parallel()

	remote := "https://user:hunter2@github.com/org/repo.git"
	output := []byte(fmt.Sprintf("fatal: could not read from '%s'\n", remote))
	err := &exec.ExitError{ProcessState: nil}

	formatted := formatGitPushError(context.Background(), err, output, remote)
	require.Error(t, formatted)
	msg := formatted.Error()
	assert.NotContains(t, msg, "hunter2")
	assert.Contains(t, msg, RedactURLOrPath(remote))
}

func TestFormatGitPushError_PreservesTerminalLayout(t *testing.T) {
	t.Parallel()

	const target = "https://user:password@github.com/example/checkpoints.git"
	const unblockURL = "https://github.com/example/checkpoints/security/secret-scanning/unblock-secret/2mQ8vR5xL9nT3bW7kP4sH6jY0cF1dZ"
	for _, longOutput := range []bool{false, true} {
		name := "short"
		if longOutput {
			name = "elided"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			output := "remote: GITHUB PUSH PROTECTION\nremote:   locations:\nremote:     path: 0/full.jsonl:85\n"
			if longOutput {
				output += strings.Repeat("remote: additional policy detail —\n", 200)
			}
			output += "remote: " + unblockURL + "\n! [remote rejected] (repository rule violations)\nTo " + target
			cause := errors.New("push exited")
			err := fmt.Errorf("caller: %w", formatGitPushError(t.Context(), cause, []byte(output), target))
			var pushErr *PushError
			require.ErrorAs(t, err, &pushErr)
			require.ErrorIs(t, err, cause)
			assert.NotContains(t, err.Error(), "\n", "logs remain single-line")
			assert.NotContains(t, err.Error(), "user:password")
			terminal := pushErr.Output()
			assert.NotContains(t, terminal, "user:password")
			assert.Contains(t, terminal, RedactURLOrPath(target))
			assert.Contains(t, terminal, unblockURL)
			assert.Contains(t, terminal, "\nremote:   locations:\nremote:     path:")
			assert.Contains(t, terminal, "repository rule violations")
			assert.LessOrEqual(t, len([]rune(terminal)), maxPushErrorDetail)
			assert.True(t, utf8.ValidString(terminal))
			if longOutput {
				assert.Contains(t, terminal, "[…]")
			} else {
				assert.Equal(t, strings.ReplaceAll(output, target, RedactURLOrPath(target)), terminal)
			}
		})
	}
}

// Multi-line git output has to stay usable as a single log attribute.
func TestFormatGitPushError_CollapsesAndCaps(t *testing.T) {
	t.Parallel()

	err := &exec.ExitError{ProcessState: nil}

	formatted := formatGitPushError(context.Background(), err, []byte("line one\n\nline  two\n"), "origin")
	require.Error(t, formatted)
	assert.Contains(t, formatted.Error(), "line one line two")
	assert.NotContains(t, formatted.Error(), "\n")

	long := formatGitPushError(context.Background(), err, []byte(strings.Repeat("x", maxPushErrorDetail*2)), "origin")
	require.Error(t, long)
	assert.Less(t, len([]rune(long.Error())), maxPushErrorDetail+100)
	assert.Contains(t, long.Error(), "[…]")
}

// git prints the remote's banner first and its own verdict last, so a long
// rejection must not lose its tail — that is where the reason is. This is the
// shape of a real GitHub push-protection refusal.
func TestFormatGitPushError_KeepsTailOfLongOutput(t *testing.T) {
	t.Parallel()

	const reason = "push declined due to repository rule violations"
	var b strings.Builder
	for range 40 {
		b.WriteString("remote: GITHUB PUSH PROTECTION blocked a secret; unblock at https://github.com/o/r/security/secret-scanning/unblock-secret/xxxxxxxxxxxxxxxxxxxx ")
	}
	b.WriteString("! [remote rejected] refs/entire/checkpoints/W1/X -> refs/entire/checkpoints/W1/X (" + reason + ")")
	require.Greater(t, b.Len(), maxPushErrorDetail, "precondition: output must exceed the cap")

	formatted := formatGitPushError(context.Background(), &exec.ExitError{ProcessState: nil}, []byte(b.String()), "origin")
	require.Error(t, formatted)
	msg := formatted.Error()
	assert.Contains(t, msg, reason, "the verdict at the tail must survive truncation")
	assert.Contains(t, msg, "remote rejected")
	assert.Contains(t, msg, "GITHUB PUSH PROTECTION", "the head should survive too")
	assert.Contains(t, msg, "[…]")
}

// A cut landing inside a multi-byte rune would put invalid UTF-8 into a log
// record. git's own output carries em dashes and ellipses.
func TestFormatGitPushError_TruncationIsRuneSafe(t *testing.T) {
	t.Parallel()

	output := strings.Repeat("—", maxPushErrorDetail*2)
	formatted := formatGitPushError(context.Background(), &exec.ExitError{ProcessState: nil}, []byte(output), "origin")
	require.Error(t, formatted)
	assert.True(t, utf8.ValidString(formatted.Error()), "truncated detail must remain valid UTF-8")
}

// Empty output leaves the original error untouched rather than adding "()".
func TestFormatGitPushError_NoOutputIsUnchanged(t *testing.T) {
	t.Parallel()

	err := &exec.ExitError{ProcessState: nil}
	assert.Equal(t, err, formatGitPushError(context.Background(), err, []byte("  \n"), "origin"))
	assert.NoError(t, formatGitPushError(context.Background(), nil, []byte("x"), "origin"))
}

// PushWithOptions is where the reason was being dropped — the rejection lives in
// the combined output, and folding it in is a single line at that call site.
// Drive a real refused push so that line is covered too, not just
// formatGitPushError in isolation.
func TestPushWithOptions_ErrorCarriesRemoteRejectionReason(t *testing.T) {
	t.Parallel()

	const reason = "push declined due to repository rule violations"
	const ref = "refs/entire/checkpoints/W1/X"

	tmpDir := t.TempDir()
	bareDir := filepath.Join(tmpDir, "bare.git")
	workDir := filepath.Join(tmpDir, "work")

	runIsolatedGit(t, "", "init", "--bare", bareDir)
	hook := filepath.Join(bareDir, "hooks", "pre-receive")
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\necho '"+reason+"' >&2\nexit 1\n"), 0o755))

	testutil.InitRepo(t, workDir)
	testutil.WriteFile(t, workDir, "f.txt", "seed")
	testutil.GitAdd(t, workDir, "f.txt")
	testutil.GitCommit(t, workDir, "seed")
	runIsolatedGit(t, workDir, "update-ref", ref, "HEAD")

	_, err := PushWithOptions(context.Background(), PushOptions{
		Remote:   bareDir,
		RefSpecs: []string{ref + ":" + ref},
		Dir:      workDir,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), reason,
		"the remote's reason must reach the caller, not just \"exit status 1\"")
	assert.Contains(t, err.Error(), "remote rejected")
}

func TestPushWithOptions_DryRunIsolatesPorcelainAndSkipsNegotiation(t *testing.T) {
	const ref = "refs/entire/checkpoints/W1/X"
	tmpDir := t.TempDir()
	bareDir := filepath.Join(tmpDir, "bare.git")
	workDir := filepath.Join(tmpDir, "work")
	refspec := "HEAD:" + ref
	runIsolatedGit(t, "", "init", "--bare", bareDir)
	testutil.InitRepo(t, workDir)
	testutil.WriteFile(t, workDir, "f.txt", "seed")
	testutil.GitAdd(t, workDir, "f.txt")
	testutil.GitCommit(t, workDir, "seed")
	runIsolatedGit(t, workDir, "push", bareDir, refspec)
	runIsolatedGit(t, workDir, "config", "push.negotiate", "true")

	tracePath := filepath.Join(tmpDir, "trace.json")
	t.Setenv("GIT_TRACE", "1")
	t.Setenv("GIT_TRACE2_EVENT", tracePath)
	result, err := PushWithOptions(t.Context(), PushOptions{
		Remote:   bareDir,
		RefSpecs: []string{refspec},
		Dir:      workDir,
		DryRun:   true,
	})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "=\t"+refspec+"\t")
	assert.NotContains(t, result.Output, "trace:", "Git's stderr is not porcelain")

	trace, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	assert.Contains(t, string(trace), "git-receive-pack")
	assert.NotContains(t, string(trace), `"--negotiate-only"`)
}

// A failed fetch used to return a bare "git fetch: exit status N", so the
// strategy layer grew its own copy of this folding — without the URL redaction
// that makes it safe to log. Both now live here, for every Fetch caller.
func TestFetch_ErrorCarriesRedactedGitOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runGit(t, dir, "init")
	url := "https://user:s3cr3t@example.invalid/missing.git"

	out, err := Fetch(t.Context(), FetchOptions{Dir: dir, Remote: url, RefSpecs: []string{"refs/heads/main"}, NoFilter: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "git fetch:", "the cause must stay wrapped")
	assert.NotEmpty(t, out)
	assert.NotContains(t, err.Error(), "s3cr3t", "a credential-bearing target must be redacted before it reaches a log")
	assert.NotContains(t, err.Error(), "\n", "the detail must stay a single log-safe line")
}

// A process killed before it wrote anything must keep its cause rather than
// being replaced by an empty detail — the regression that produced a bare
// "fetch failed: " once per queued checkpoint ref.
func TestErrWithGitOutput_KeepsCauseWhenGitIsSilent(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("signal: killed")

	silent := errWithGitOutput(sentinel, nil, "origin")
	require.ErrorIs(t, silent, sentinel)
	assert.Equal(t, sentinel.Error(), silent.Error())

	detailed := errWithGitOutput(sentinel, []byte("fatal: couldn't find remote ref\n"), "origin")
	require.ErrorIs(t, detailed, sentinel, "detail must annotate the cause, not replace it")
	assert.Contains(t, detailed.Error(), "couldn't find remote ref")
}

// --progress output overwrites each progress line in place with \r. Folding all
// of it into an error buries git's verdict under hundreds of stale percentages,
// so only what a terminal would finally show for each line may remain.
func TestErrWithGitOutput_DropsOverwrittenProgress(t *testing.T) {
	t.Parallel()
	output := "remote: Counting objects:  50% (1/2)\rremote: Counting objects: 100% (2/2), done.\n" +
		"Receiving objects:  10% (1/10)\rReceiving objects:  20% (2/10)\r" +
		"error: RPC failed; curl 28 Operation too slow\n" +
		"fatal: early EOF\n"

	err := errWithGitOutput(errors.New("exit status 128"), []byte(output), "origin")

	assert.Contains(t, err.Error(), "Counting objects: 100% (2/2), done.")
	assert.Contains(t, err.Error(), "curl 28 Operation too slow")
	assert.Contains(t, err.Error(), "fatal: early EOF")
	assert.NotContains(t, err.Error(), "50% (1/2)")
	assert.NotContains(t, err.Error(), "Receiving objects")
}

// fakeSSH installs script as the ssh git runs for an ssh:// remote and returns
// that remote. GIT_SSH is unset, not empty, so git takes GIT_SSH_COMMAND.
func fakeSSH(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake ssh is a shell script")
	}
	testutil.IsolateGitConfigEnv(t)
	t.Setenv(CheckpointTokenEnvVar, "")
	t.Setenv("GIT_SSH", "")
	require.NoError(t, os.Unsetenv("GIT_SSH"))
	path := filepath.Join(t.TempDir(), "ssh")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755))
	t.Setenv("GIT_SSH_COMMAND", path)
	return "ssh://git@example.invalid/acme/repo.git"
}

func abortStalledFetch(t *testing.T, remote string) (time.Duration, error) {
	t.Helper()
	local := t.TempDir()
	testutil.InitRepo(t, local)
	start := time.Now()
	_, err := Fetch(context.Background(), FetchOptions{
		Remote:       remote,
		RefSpecs:     []string{"+refs/heads/main:refs/x"},
		NoTags:       true,
		NoFilter:     true,
		Dir:          local,
		AbortStalled: true,
	})
	return time.Since(start), err
}

// Every transport reports progress through git's stderr, so silence is the one
// stall signal that covers them all, including ones with no timeout of their own.
//
// Not parallel: sets stallAbortIdle and env vars.
func TestFetch_AbortStalledKillsSilentFetch(t *testing.T) {
	remote := fakeSSH(t, "echo connected >&2\nexec sleep 600\n")
	orig := stallAbortIdle
	stallAbortIdle = 500 * time.Millisecond
	t.Cleanup(func() { stallAbortIdle = orig })

	elapsed, err := abortStalledFetch(t, remote)
	require.ErrorIs(t, err, ErrFetchStalled)
	assert.Less(t, elapsed, 30*time.Second)
}

// A slow transfer that keeps reporting progress must run as long as it needs.
// The idle clock starts before git does, so the window also has to cover
// starting git and the fake ssh: at 1s a loaded -race run reported a stall
// before the first progress line. 2s keeps a 10x margin over the 0.2s gaps
// while the 3s transfer still outlives it.
//
// Not parallel: sets stallAbortIdle and env vars.
func TestFetch_AbortStalledLetsProgressingFetchRun(t *testing.T) {
	remote := fakeSSH(t, "i=1; while [ $i -le 15 ]; do echo progress $i >&2; sleep 0.2; i=$((i+1)); done\nexit 1\n")
	orig := stallAbortIdle
	stallAbortIdle = 2 * time.Second
	t.Cleanup(func() { stallAbortIdle = orig })

	elapsed, err := abortStalledFetch(t, remote)
	require.Error(t, err, "the fake ssh always fails")
	require.NotErrorIs(t, err, ErrFetchStalled)
	assert.Greater(t, elapsed, stallAbortIdle, "the fetch must outlive the idle window")
	assert.Contains(t, err.Error(), "progress 15")
}

// GIT_SSH names a program git runs without a shell; once it is carried into
// GIT_SSH_COMMAND, as batch mode does, it goes through sh, so a path sh would
// mangle must still run.
func TestFetch_BatchModeRunsGITSSHPathWithBackslash(t *testing.T) {
	// Not parallel: changes the GIT_SSH env vars and the checkpoint token env var.
	if runtime.GOOS == "windows" {
		t.Skip("fake ssh is a shell script")
	}
	testutil.IsolateGitConfigEnv(t)
	t.Setenv(CheckpointTokenEnvVar, "")
	t.Setenv("GIT_SSH_COMMAND", "")
	require.NoError(t, os.Unsetenv("GIT_SSH_COMMAND"))

	binDir := filepath.Join(t.TempDir(), `a\b c`)
	require.NoError(t, os.MkdirAll(binDir, 0o750))
	logPath := filepath.Join(t.TempDir(), "argv.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + logPath + "'\nexit 1\n"
	sshPath := filepath.Join(binDir, "ssh")
	require.NoError(t, os.WriteFile(sshPath, []byte(script), 0o755))
	t.Setenv("GIT_SSH", sshPath)

	local := t.TempDir()
	testutil.InitRepo(t, local)

	_, err := Fetch(WithNonInteractiveSSH(context.Background()), FetchOptions{
		Remote:   "ssh://git@example.invalid/acme/repo.git",
		RefSpecs: []string{"+refs/heads/main:refs/x"},
		NoTags:   true,
		NoFilter: true,
		Dir:      local,
	})
	require.Error(t, err, "the fake ssh always fails")
	argv, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr, "git must have run the GIT_SSH program")
	assert.Contains(t, string(argv), "BatchMode=yes")
}

// The stall watchdog reads silence as a stall, and git prints nothing to a pipe
// unless asked, so AbortStalled must request --progress.
func TestFetch_AbortStalledRequestsProgress(t *testing.T) {
	// Not parallel: changes the checkpoint token env var.
	testutil.IsolateGitConfigEnv(t)
	t.Setenv(CheckpointTokenEnvVar, "")

	src := t.TempDir()
	testutil.InitRepo(t, src)
	testutil.WriteFile(t, src, "f.txt", "data")
	testutil.GitAdd(t, src, "f.txt")
	testutil.GitCommit(t, src, "init")
	head := strings.TrimSpace(testutil.RunGit(t, src, "rev-parse", "HEAD"))

	for _, abortStalled := range []bool{true, false} {
		local := t.TempDir()
		testutil.InitRepo(t, local)
		out, err := Fetch(context.Background(), FetchOptions{
			Remote:       "file://" + filepath.ToSlash(src),
			RefSpecs:     []string{"+" + head + ":refs/x"},
			NoTags:       true,
			NoFilter:     true,
			Dir:          local,
			AbortStalled: abortStalled,
		})
		require.NoError(t, err)
		if abortStalled {
			assert.Contains(t, string(out), "objects", "git must report progress")
		} else {
			assert.NotContains(t, string(out), "objects")
		}
	}
}
