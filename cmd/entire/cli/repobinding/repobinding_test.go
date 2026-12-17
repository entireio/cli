package repobinding

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRepo(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	testutil.InitRepo(t, dir)
	return dir
}

func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLookup(t *testing.T) {
	t.Parallel()

	t.Run("unset", func(t *testing.T) {
		t.Parallel()
		b, err := lookup(t.Context(), newRepo(t), testutil.GitIsolatedEnv())
		require.NoError(t, err)
		assert.Equal(t, contexts.RepoBinding{}, b)
	})

	t.Run("local", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t)
		testutil.RunGit(t, dir, "config", "--local", contexts.RepoBindingKey, "work@us.auth.entire.io")
		b, err := lookup(t.Context(), dir, testutil.GitIsolatedEnv())
		require.NoError(t, err)
		assert.Equal(t, contexts.RepoBinding{Name: "work@us.auth.entire.io", Origin: "file:.git/config"}, b)
	})

	t.Run("command line", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t)
		testutil.RunGit(t, dir, "config", "--local", contexts.RepoBindingKey, "work")
		env := append(testutil.GitIsolatedEnv(), "GIT_CONFIG_PARAMETERS='entire.context'='personal'")
		b, err := lookup(t.Context(), dir, env)
		require.NoError(t, err)
		assert.Equal(t, contexts.RepoBinding{Name: "personal", Origin: "command line:"}, b)
	})

	t.Run("command line outside a repo", func(t *testing.T) {
		t.Parallel()
		env := append(testutil.GitIsolatedEnv(), "GIT_CONFIG_PARAMETERS='entire.context'='personal'")
		b, err := lookup(t.Context(), t.TempDir(), env)
		require.NoError(t, err)
		assert.Equal(t, contexts.RepoBinding{Name: "personal", Origin: "command line:"}, b)
	})

	t.Run("includeIf file", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t)
		included := writeConfigFile(t, "[entire]\n\tcontext = acme\n")
		global := writeConfigFile(t, "[includeIf \"gitdir:"+filepath.ToSlash(dir)+"/\"]\n\tpath = "+filepath.ToSlash(included)+"\n")
		env := append(testutil.GitIsolatedEnv(), "GIT_CONFIG_GLOBAL="+global)
		b, err := lookup(t.Context(), dir, env)
		require.NoError(t, err)
		assert.Equal(t, "acme", b.Name)
		assert.Equal(t, "file:"+filepath.ToSlash(included), filepath.ToSlash(b.Origin))
	})

	t.Run("global value applies only inside a repo", func(t *testing.T) {
		t.Parallel()
		global := writeConfigFile(t, "[entire]\n\tcontext = home\n")
		env := append(testutil.GitIsolatedEnv(), "GIT_CONFIG_GLOBAL="+global)

		outside, err := lookup(t.Context(), t.TempDir(), env)
		require.NoError(t, err)
		assert.Equal(t, contexts.RepoBinding{}, outside)

		inside, err := lookup(t.Context(), newRepo(t), env)
		require.NoError(t, err)
		assert.Equal(t, "home", inside.Name)
	})

	t.Run("empty local value cancels an inherited one", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t)
		testutil.RunGit(t, dir, "config", "--local", contexts.RepoBindingKey, "")
		global := writeConfigFile(t, "[entire]\n\tcontext = home\n")
		env := append(testutil.GitIsolatedEnv(), "GIT_CONFIG_GLOBAL="+global)
		b, err := lookup(t.Context(), dir, env)
		require.NoError(t, err)
		assert.Empty(t, b.Name)
	})

	t.Run("bare repository", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		testutil.RunGit(t, dir, "init", "--bare", "-q")
		testutil.RunGit(t, dir, "config", "--local", contexts.RepoBindingKey, "ci")
		b, err := lookup(t.Context(), dir, testutil.GitIsolatedEnv())
		require.NoError(t, err)
		assert.Equal(t, "ci", b.Name)
	})
}

func TestSetAndUnsetLocal(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	env := testutil.GitIsolatedEnv()

	removed, err := unsetLocal(t.Context(), dir, env)
	require.NoError(t, err)
	assert.False(t, removed, "nothing to remove yet")

	require.NoError(t, setLocal(t.Context(), dir, env, "first"))
	require.NoError(t, setLocal(t.Context(), dir, env, "second"))
	b, err := lookup(t.Context(), dir, env)
	require.NoError(t, err)
	assert.Equal(t, contexts.RepoBinding{Name: "second", Origin: "file:.git/config"}, b)

	removed, err = unsetLocal(t.Context(), dir, env)
	require.NoError(t, err)
	assert.True(t, removed)
	b, err = lookup(t.Context(), dir, env)
	require.NoError(t, err)
	assert.Equal(t, contexts.RepoBinding{}, b)

	require.Error(t, setLocal(t.Context(), dir, env, " "))
}

func TestInRepo(t *testing.T) {
	t.Parallel()
	env := testutil.GitIsolatedEnv()

	in, err := inRepo(t.Context(), t.TempDir(), env)
	require.NoError(t, err)
	assert.False(t, in)

	in, err = inRepo(t.Context(), newRepo(t), env)
	require.NoError(t, err)
	assert.True(t, in)

	bare := t.TempDir()
	testutil.RunGit(t, bare, "init", "--bare", "-q")
	in, err = inRepo(t.Context(), bare, env)
	require.NoError(t, err)
	assert.True(t, in)
}

func TestDescribe(t *testing.T) {
	t.Parallel()
	for origin, want := range map[string]string{
		"file:.git/config":           "entire.context in .git/config",
		"file:/home/me/.gitconfig-w": "entire.context in /home/me/.gitconfig-w",
		"command line:":              "entire.context (command line)",
		"":                           "entire.context",
	} {
		assert.Equal(t, want, Describe(origin), origin)
	}
}
