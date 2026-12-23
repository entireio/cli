package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// stepAsideRepo is a repository that commits .entire/settings.json turning
// Entire on (for some other agent: no Claude hooks), and, when gitignore is
// set, an older .entire/.gitignore. Nothing is opted in to Claude Code
// capture: no project Claude hook, no enabledPlugins entry, no user-tier
// rule. The returned entireDir is the isolated per-user config directory.
func stepAsideRepo(t *testing.T, gitignore string) (repo, entireDir string) {
	t.Helper()
	t.Cleanup(osroot.ResetShared)
	entireDir = t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(claudecode.ReviewHooksOwnSessionEnvVar, "")
	t.Setenv(claudecode.PluginFreshInstallEnvVar, "")
	isolateAgentUserHomes(t)
	repo = t.TempDir()
	testutil.InitRepo(t, repo)
	testutil.WriteFile(t, repo, ".entire/settings.json", `{"enabled": true}`)
	if gitignore != "" {
		testutil.WriteFile(t, repo, ".entire/.gitignore", gitignore)
	}
	testutil.GitAdd(t, repo, ".entire")
	testutil.GitCommit(t, repo, "enable entire")
	t.Chdir(repo)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	return repo, entireDir
}

// runClaudeHook runs `entire hooks claude-code [--scope=<scope>] stop` with a
// minimal payload and returns the command's error.
func runClaudeHook(t *testing.T, scope string) error {
	t.Helper()
	args := []string{"hooks", "claude-code"}
	if scope != "" {
		args = append(args, "--scope="+scope)
	}
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetIn(strings.NewReader(`{"session_id":"s1"}`))
	root.SetArgs(append(args, claudecode.HookNameStop))
	return root.Execute()
}

func gitPorcelain(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(testutil.RunGit(t, repo, "status", "--porcelain", "--untracked-files=all"))
}

// A plugin-scope hook that declines (Claude Code capture is not opted in, so
// no copy acts) leaves the repository untouched: no new .entire/.gitignore,
// no top-up of a committed older one, and no .entire/logs even at debug
// level. It still records that the plugin ran.
func TestPluginScopeHook_DecliningCopyLeavesRepoClean(t *testing.T) {
	for name, gitignore := range map[string]string{
		"no gitignore":            "",
		"older tracked gitignore": "tmp/\n",
	} {
		t.Run(name, func(t *testing.T) {
			repo, entireDir := stepAsideRepo(t, gitignore)
			t.Setenv(logging.LogLevelEnvVar, "debug")

			require.NoError(t, runClaudeHook(t, claudecode.PluginScopePrefix+"v1"))

			assert.Empty(t, gitPorcelain(t, repo), "a declining plugin copy wrote into the repository")
			assert.NoDirExists(t, filepath.Join(repo, ".entire", "logs"))
			assert.FileExists(t, filepath.Join(entireDir, claudecode.PluginPresenceFile), "presence is still recorded")
		})
	}
}

// Copies that act still create or top up .entire/.gitignore: the project
// hook, and a user-level hook with no project install to step aside for.
func TestAgentHook_ActingCopyEnsuresGitignore(t *testing.T) {
	for name, scope := range map[string]string{
		"project":    "",
		"user-level": claudecode.UserScopePrefix + "2",
	} {
		t.Run(name, func(t *testing.T) {
			repo, _ := stepAsideRepo(t, "tmp/\n")

			_ = runClaudeHook(t, scope) //nolint:errcheck // the minimal payload may fail parsing; the gitignore is written before

			data, err := os.ReadFile(filepath.Join(repo, ".entire", ".gitignore"))
			require.NoError(t, err)
			assert.NotEqual(t, "tmp/\n", string(data), "the acting copy did not top up .entire/.gitignore")
			assert.Contains(t, gitPorcelain(t, repo), ".entire/.gitignore")
		})
	}
}
