package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
)

const (
	externalAgentsOn = `{"enabled":true,"external_agents":true}`
	devinCloudInput  = `{"session_id":"devin-ccf794c6d08d4868afed1de0a458d51e"}`
)

// newRepoBelow makes parent/name a repository, set up with the given local
// settings unless they are empty.
func newRepoBelow(t *testing.T, parent, name, settings string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	testutil.InitRepo(t, dir)
	if settings != "" {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".entire"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.local.json"), []byte(settings), 0o600))
	}
	return dir
}

// Uses t.Chdir — do NOT add t.Parallel().
func TestEnterRepoBelow(t *testing.T) {
	gitenv.IsolateRepository(t)
	unsetEnv(t, devinCloudRepoEnv)
	devinStop := []string{"devin", "stop"}
	tests := map[string]struct {
		setup func(t *testing.T, parent string)
		from  string // below parent
		args  []string
		stdin string
		want  string // below parent
		// others are the repositories the hook also runs in.
		others []string
	}{
		"the only repository": {
			setup: func(t *testing.T, p string) { t.Helper(); newRepoBelow(t, p, "app", externalAgentsOn) },
			want:  "app",
		},
		"next to others that do not record external agents": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				newRepoBelow(t, p, "a-plain", "")
				newRepoBelow(t, p, "app", externalAgentsOn)
				newRepoBelow(t, p, "disabled", `{"enabled":false,"external_agents":true}`)
				newRepoBelow(t, p, "not-allowed", `{"enabled":true}`)
				require.NoError(t, os.MkdirAll(filepath.Join(p, "folder", ".entire"), 0o755))
			},
			want: "app",
		},
		"several": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				newRepoBelow(t, p, "app", externalAgentsOn)
				newRepoBelow(t, p, "off", `{"enabled":false,"external_agents":true}`)
				newRepoBelow(t, p, "web", externalAgentsOn)
				newRepoBelow(t, p, "zoo", externalAgentsOn)
			},
			want:   "app",
			others: []string{"web", "zoo"},
		},
		"cloud target among enabled siblings": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				t.Setenv(devinCloudRepoEnv, "web app")
				newRepoBelow(t, p, "api", externalAgentsOn)
				newRepoBelow(t, p, "web app", externalAgentsOn)
			},
			want: "web app",
		},
		"target lacks local opt-in": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				t.Setenv(devinCloudRepoEnv, "web")
				newRepoBelow(t, p, "api", externalAgentsOn)
				newRepoBelow(t, p, "web", `{"enabled":true}`)
			},
		},
		"empty cloud target": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				t.Setenv(devinCloudRepoEnv, "")
				newRepoBelow(t, p, "api", externalAgentsOn)
			},
		},
		"cloud target with path components": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				t.Setenv(devinCloudRepoEnv, "app/../api")
				newRepoBelow(t, p, "api", externalAgentsOn)
			},
		},
		"none": {setup: func(*testing.T, string) {}},
		"a grant that is committed": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				dir := newRepoBelow(t, p, "app", `{"enabled":true}`)
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.json"), []byte(externalAgentsOn), 0o600))
			},
		},
		"a symlinked .entire": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				dir := newRepoBelow(t, p, "app", externalAgentsOn)
				elsewhere := filepath.Join(t.TempDir(), "entire")
				require.NoError(t, os.Rename(filepath.Join(dir, ".entire"), elsewhere))
				if err := os.Symlink(elsewhere, filepath.Join(dir, ".entire")); err != nil {
					t.Skip("symlinks not available")
				}
			},
		},
		"further down": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				newRepoBelow(t, filepath.Join(p, "org"), "app", externalAgentsOn)
			},
		},
		"already in a repository": {
			setup: func(t *testing.T, p string) {
				t.Helper()
				newRepoBelow(t, filepath.Join(p, "outer"), "app", externalAgentsOn)
				newRepoBelow(t, p, "outer", "")
			},
			from: "outer",
			want: "outer",
		},
		"help": {
			setup: func(t *testing.T, p string) { t.Helper(); newRepoBelow(t, p, "app", externalAgentsOn) },
			args:  []string{"devin"},
		},
		"another external agent": {
			setup: func(t *testing.T, p string) { t.Helper(); newRepoBelow(t, p, "app", externalAgentsOn) },
			args:  []string{"other", "stop"},
		},
		"a session on a developer's machine": {
			setup: func(t *testing.T, p string) { t.Helper(); newRepoBelow(t, p, "app", externalAgentsOn) },
			stdin: `{"session_id":"snowy-efraasia"}`,
		},
		"no payload": {
			setup: func(t *testing.T, p string) { t.Helper(); newRepoBelow(t, p, "app", externalAgentsOn) },
			stdin: " ",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			parent, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			tc.setup(t, parent)
			t.Chdir(filepath.Join(parent, tc.from))
			paths.ClearWorktreeRootCache()

			args := tc.args
			if args == nil {
				args = devinStop
			}
			stdin := tc.stdin
			if stdin == "" {
				stdin = devinCloudInput
			}
			var mu sync.Mutex
			var others []string
			stubRunHookInRepo(t, func(dir string, gotArgs []string, in []byte) error {
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, append([]string{"hooks"}, args...), gotArgs)
				assert.JSONEq(t, stdin, string(in))
				others = append(others, filepath.Base(dir))
				return nil
			})
			cmd := newHooksCmd()
			cmd.SetContext(context.Background())
			cmd.SetIn(strings.NewReader(stdin))
			require.NoError(t, enterRepoBelow(cmd, args))
			cwd, err := os.Getwd()
			require.NoError(t, err)
			require.True(t, sameDirectory(cwd, filepath.Join(parent, tc.want)), "ended up in %s", cwd)
			assert.ElementsMatch(t, tc.others, others)
		})
	}
}

func stubRunHookInRepo(t *testing.T, run func(dir string, args []string, stdin []byte) error) {
	t.Helper()
	saved := runHookInRepo
	t.Cleanup(func() { runHookInRepo = saved })
	runHookInRepo = func(_ context.Context, dir string, args []string, stdin []byte) ([]byte, error) {
		return nil, run(dir, args, stdin)
	}
}

// A repository where the hook fails must not cost the others theirs. Uses
// t.Chdir — do NOT add t.Parallel().
func TestEnterRepoBelow_FailureElsewhereIsReported(t *testing.T) {
	gitenv.IsolateRepository(t)
	unsetEnv(t, devinCloudRepoEnv)
	parent := t.TempDir()
	app := newRepoBelow(t, parent, "app", externalAgentsOn)
	newRepoBelow(t, parent, "web", externalAgentsOn)
	t.Chdir(parent)
	paths.ClearWorktreeRootCache()
	stubRunHookInRepo(t, func(string, []string, []byte) error { return errors.New("web is broken") })

	cmd := newHooksCmd()
	cmd.SetContext(context.Background())
	cmd.SetIn(strings.NewReader(devinCloudInput))
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	require.NoError(t, enterRepoBelow(cmd, []string{"devin", "stop"}))
	assert.Contains(t, stderr.String(), "web is broken")
	cwd, err := os.Getwd()
	require.NoError(t, err)
	assert.True(t, sameDirectory(cwd, app), "ended up in %s", cwd)
}

// Only the hooks Devin fires for itself move. Uses t.Chdir — do NOT add t.Parallel().
func TestEnterRepoBelow_OtherCommandsStay(t *testing.T) {
	gitenv.IsolateRepository(t)
	unsetEnv(t, devinCloudRepoEnv)
	parent := t.TempDir()
	newRepoBelow(t, parent, "app", externalAgentsOn)
	t.Chdir(parent)
	paths.ClearWorktreeRootCache()

	builtin, _, err := newHooksCmd().Find([]string{"claude-code", "stop"})
	require.NoError(t, err)
	for _, cmd := range []*cobra.Command{builtin, {Use: "status"}} {
		cmd.SetContext(context.Background())
		cmd.SetIn(strings.NewReader(devinCloudInput))
		require.NoError(t, enterRepoBelow(cmd, []string{"devin", "stop"}))
		cwd, err := os.Getwd()
		require.NoError(t, err)
		require.True(t, sameDirectory(cwd, parent), "%s moved to %s", cmd.Name(), cwd)
	}
}

// Devin's cloud runs hooks in the directory the repositories are cloned into.
func TestHooksCmd_ExternalAgentHookFiredAboveItsRepository(t *testing.T) {
	// Cannot use t.Parallel: mutates $PATH, cwd, env, and the agent registry.
	unsetEnv(t, devinCloudRepoEnv)
	pluginDir, _, runLog := setupDevinPluginTest(t)
	prependPath(t, pluginDir)
	parent := t.TempDir()
	newRepoBelow(t, parent, "app", externalAgentsOn)
	t.Chdir(parent)
	paths.ClearWorktreeRootCache()

	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(devinCloudInput))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"hooks", "devin", "stop"})
	require.NoError(t, cmd.ExecuteContext(context.Background()))
	ran, err := os.ReadFile(runLog)
	require.NoError(t, err)
	require.Contains(t, string(ran), "parse-hook", "the hook must reach the plugin")
}
