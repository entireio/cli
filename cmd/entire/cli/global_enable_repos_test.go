package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// newScanRepo creates a repository at base/rel whose origin is url.
func newScanRepo(t *testing.T, base, rel, url string) string {
	t.Helper()
	dir := filepath.Join(base, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	testutil.InitRepo(t, dir)
	if url != "" {
		cmd := exec.CommandContext(t.Context(), "git", "remote", "add", "origin", url)
		cmd.Dir = dir
		cmd.Env = testutil.GitIsolatedEnv()
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	return dir
}

func TestFindGitRepos_BoundedAndNoSymlinks(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	a := newScanRepo(t, base, "code/a", "")
	newScanRepo(t, base, ".hidden/h", "")
	newScanRepo(t, base, "node_modules/n", "")
	newScanRepo(t, base, "a/b/c/d/e/deep", "")                                               // below the depth limit
	newScanRepo(t, base, "code/a/nested", "")                                                // inside a repository: not looked for
	require.NoError(t, os.Symlink(filepath.Join(base, "code"), filepath.Join(base, "link"))) // not followed

	repos, truncated := findGitRepos(base)
	assert.False(t, truncated)
	assert.Equal(t, []string{a}, repos)
}

// enable --global installs Entire's git hooks, and only them, in the
// repositories the recording rule records: never in one it turns off, one
// outside the org rule, or one whose hooks folder is tracked or shared.
func TestEnableGlobal_InstallsHooksInRecordedRepos(t *testing.T) {
	home := t.TempDir()
	inOrg := newScanRepo(t, home, "work/in-org", "https://github.com/acme/in-org.git")
	turnedOff := newScanRepo(t, home, "work/turned-off", "https://github.com/acme/turned-off.git")
	otherOrg := newScanRepo(t, home, "work/other", "https://github.com/other/x.git")
	tracked := newScanRepo(t, home, "work/tracked", "https://github.com/acme/tracked.git")
	cmd := exec.CommandContext(t.Context(), "git", "config", "core.hooksPath", ".githooks")
	cmd.Dir = tracked
	require.NoError(t, cmd.Run())
	require.NoError(t, os.MkdirAll(filepath.Join(tracked, ".githooks"), 0o755))
	shared := newScanRepo(t, home, "work/shared", "https://github.com/acme/shared.git")
	sharedHooks := t.TempDir()
	cmd = exec.CommandContext(t.Context(), "git", "config", "core.hooksPath", sharedHooks)
	cmd.Dir = shared
	require.NoError(t, cmd.Run())

	// runGlobalCmd with no command only sets up the user settings and
	// agent homes; the runs below share them.
	_, _, _, setupOut, setupErr := runGlobalCmd(t, false,
		`{"global_enable": true, "record_orgs": ["gh/acme"], "repos": {"gh/acme/turned-off": {"enabled": false}}}`, "--help")
	require.NoError(t, setupErr, setupOut)
	isolateHome(t, home)
	t.Cleanup(settings.ClearOriginKeyCache)
	out, err := runRoot("enable", "--global", "--yes")
	require.NoError(t, err, out)

	assert.True(t, strategy.IsGitHookInstalledInDir(t.Context(), inOrg), "recorded repository has no hooks")
	for _, dir := range []string{turnedOff, otherOrg, tracked, shared} {
		assert.False(t, strategy.IsGitHookInstalledInDir(t.Context(), dir), "%s got hooks", dir)
	}
	for _, dir := range []string{inOrg, turnedOff, otherOrg, tracked} {
		assert.NoDirExists(t, filepath.Join(dir, ".entire"), "%s got .entire", dir)
	}
	assert.Contains(t, out, "Installed Entire's git hooks in 1 repository")
	assert.Contains(t, out, "Left 2 repositories alone")
	entries, err := os.ReadDir(sharedHooks)
	require.NoError(t, err)
	assert.Empty(t, entries, "hooks written into a shared hooks folder")

	// Running it again installs nothing new.
	out, err = runRoot("enable", "--global", "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, out, "already in every recorded repository")
}

// runRoot runs the root command with args in the current environment.
func runRoot(args ...string) (string, error) {
	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}
