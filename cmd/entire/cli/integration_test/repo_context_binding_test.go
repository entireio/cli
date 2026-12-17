//go:build integration

package integration

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/discovery"
)

var (
	remoteHelperOnce     sync.Once
	remoteHelperDir      string
	errRemoteHelperBuild error
)

// buildRemoteHelper builds git-remote-entire next to the shared test binary,
// once, for the tests that need git to run the real helper.
func buildRemoteHelper(t *testing.T) string {
	t.Helper()
	remoteHelperOnce.Do(func() {
		dir := filepath.Join(filepath.Dir(getTestBinary()), "remote-helper")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			errRemoteHelperBuild = err
			return
		}
		name := "git-remote-entire"
		if runtime.GOOS == windowsGOOS {
			name += ".exe"
		}
		build := exec.CommandContext(context.Background(), "go", "build", "-o", filepath.Join(dir, name), ".")
		build.Dir = filepath.Join(findModuleRoot(), "cmd", "git-remote-entire")
		if out, err := build.CombinedOutput(); err != nil {
			errRemoteHelperBuild = err
			t.Logf("build git-remote-entire: %s", out)
			return
		}
		remoteHelperDir = dir
	})
	require.NoError(t, errRemoteHelperBuild)
	return remoteHelperDir
}

func newBoundRepo(t *testing.T, binding string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	testutil.InitRepo(t, dir)
	if binding != "" {
		testutil.RunGit(t, dir, "config", "--local", contexts.RepoBindingKey, binding)
	}
	return dir
}

// The remote helper reads the repo's entire.context, including one passed with
// `git -c`, and fails closed on a binding naming no saved login before it
// would act as any other.
func TestRemoteHelper_HonoursRepoBinding(t *testing.T) {
	t.Parallel()
	helperDir := buildRemoteHelper(t)

	cfgDir := t.TempDir()
	require.NoError(t, contexts.Save(cfgDir, &contexts.File{
		CurrentContext: "staging",
		Contexts: []*contexts.Context{{
			Name: "staging", CoreURL: "https://us.auth.partial.to", Sub: "me", KeychainService: "kc:staging",
		}},
	}))
	cacheHome := t.TempDir()
	require.NoError(t, discovery.ModifyClusterCores(filepath.Join(cacheHome, "entire"), func(c discovery.ClusterCoresCache) error {
		c.SetEntry("git.partial.to", discovery.CoresEntry{CoreURLs: []string{"https://us.auth.partial.to"}})
		return nil
	}))

	tests := []struct {
		name        string
		binding     string
		outsideRepo bool
		gitArgs     []string
		extraEnv    []string
		wantStderr  []string
		notStderr   string
	}{
		{
			name:       "local binding",
			binding:    "nope",
			wantStderr: []string{"entire.context (file:", `selected login context "nope"`},
		},
		{
			name:       "git -c binding",
			gitArgs:    []string{"-c", "entire.context=nope"},
			wantStderr: []string{`entire.context (command line:) selected login context "nope"`},
		},
		{
			name:        "git -c binding outside a repo",
			gitArgs:     []string{"-c", "entire.context=nope"},
			outsideRepo: true,
			wantStderr:  []string{`entire.context (command line:) selected login context "nope"`},
		},
		{
			name:       "ENTIRE_CONTEXT outranks the binding",
			binding:    "nope",
			extraEnv:   []string{contexts.EnvContextVar + "=other"},
			wantStderr: []string{`$ENTIRE_CONTEXT selected login context "other"`},
			notStderr:  "entire.context",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			if !tt.outsideRepo {
				repo = newBoundRepo(t, tt.binding)
			}
			args := append(append([]string{}, tt.gitArgs...), "ls-remote", "entire://git.partial.to/et/proj/repo")
			cmd := execx.NonInteractive(t.Context(), "git", args...)
			cmd.Dir = repo
			cmd.Env = append(testutil.GitIsolatedEnv(),
				"PATH="+helperDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"ENTIRE_CONFIG_DIR="+cfgDir,
				"XDG_CACHE_HOME="+cacheHome,
			)
			cmd.Env = append(cmd.Env, tt.extraEnv...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			require.Error(t, cmd.Run(), "a binding naming no saved login must fail the transport")
			for _, want := range tt.wantStderr {
				assert.Contains(t, stderr.String(), want)
			}
			assert.Contains(t, stderr.String(), "entire auth contexts")
			if tt.notStderr != "" {
				assert.NotContains(t, stderr.String(), tt.notStderr)
			}
		})
	}
}

// `entire auth contexts` marks the login a repo is bound to and the default it
// overrides, read through the installed binding lookup.
func TestAuthContexts_ShowsRepoBinding(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()
	require.NoError(t, contexts.Save(cfgDir, &contexts.File{
		CurrentContext: "home",
		Contexts: []*contexts.Context{
			{Name: "home", CoreURL: "https://us.auth.partial.to", Sub: "me", KeychainService: "kc:home"},
			{Name: "work", CoreURL: "https://us.auth.partial.to", Sub: "work", KeychainService: "kc:work"},
		},
	}))
	repo := newBoundRepo(t, "work")

	cmd := execx.NonInteractive(t.Context(), getTestBinary(), "auth", "contexts")
	cmd.Dir = repo
	cmd.Env = append(testutil.GitIsolatedEnv(), "ENTIRE_CONFIG_DIR="+cfgDir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Run(), "stderr:\n%s", stderr.String())
	assert.Contains(t, stdout.String(), "(default)")
	assert.Contains(t, stdout.String(), `Active here: "work", set by entire.context in .git/config.`)
}
