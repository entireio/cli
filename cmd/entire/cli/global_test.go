package cli

import (
	"context"
	"fmt"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/entireio/auth-go/contexts"
	"github.com/go-git/go-git/v6/x/plugin"
	"github.com/go-git/go-git/v6/x/plugin/config"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
)

func TestMain(m *testing.M) {
	// Route the OS keyring to an in-memory mock for the whole package. The
	// default tokenstore backend is the real OS keychain, so any test that
	// reaches a credential path without UseFileBackendForTesting — or in the
	// window after such a test restores the backend — would otherwise read the
	// developer's real keychain and trigger a macOS unlock prompt. Mirrors the
	// auth subpackage's TestMain.
	keyring.MockInit()

	// Hook setup must not execute the developer's installed Claude. Tests of
	// the probe call it directly; compatibility tests supply explicit versions.
	installedClaudeHookVersion = func(context.Context) (string, error) { return minimumClaudeHookVersion, nil }

	// Trail creation asks origin for its default branch. Test repos point origin
	// at made-up GitHub URLs, so the real lookup would reach the network; report
	// "unknown" instead. Tests of remoteDefaultBranch call it directly.
	trailRemoteDefaultBranch = func(context.Context, string) (string, bool) { return "", false }

	// Naming a new login asks the login server's /me. Test tokens name real
	// login servers, so leave every name to the token's claims instead. Tests
	// of labelFromMe call it directly.
	loginLabel = func(context.Context, string, string) string { return "" }

	// keyring.MockInit only covers in-process credential access. Several tests
	// in this package spawn the real entire binary (or a git hook that invokes
	// it), and testing.Testing() is false in that child — so the internal
	// testdirs fallback and the in-memory keyring mock don't apply there, and
	// the child's tokenstore default backend reaches the developer's real OS
	// keychain. Set the file-backed token store and isolated config/cache dirs
	// process-wide so spawned children inherit them. Mirrors the integration
	// and e2e TestMains.
	isolationDir, err := os.MkdirTemp("", "entire-cli-test-*")
	if err != nil {
		panic(fmt.Errorf("failed to create test isolation dir: %w", err))
	}
	os.Setenv("ENTIRE_TOKEN_STORE", "file")
	os.Setenv("ENTIRE_TOKEN_STORE_PATH", filepath.Join(isolationDir, "tokenstore.json"))
	os.Setenv("ENTIRE_TEST_AUTH_STORE_FILE", filepath.Join(isolationDir, "auth-tokens.json"))
	os.Setenv("ENTIRE_CONFIG_DIR", filepath.Join(isolationDir, "config"))
	os.Setenv("XDG_CACHE_HOME", filepath.Join(isolationDir, "cache"))
	// A Claude Code cloud session moves a git-refs settings block to the v1
	// branch; these tests pick their backend through settings.
	os.Unsetenv(cloudsession.EnvRemote)
	// The post-plugin-run update check loads the invoked plugin's install
	// manifest, so any test that drives MaybeRunPlugin to a successful exit
	// would otherwise read the developer's real managed plugin tree — and a
	// name that matches a real install would run a real `git ls-remote`.
	// Tests that need a populated plugin dir override this with withPluginDir.
	os.Setenv("ENTIRE_PLUGIN_DIR", filepath.Join(isolationDir, "plugins"))
	// The per-user data directory holds the personal session store.
	os.Setenv("ENTIRE_DATA_DIR", filepath.Join(isolationDir, "data"))
	// Cursor import discovery reads ~/.cursor/chats; keep it off the
	// developer's real sessions.
	os.Setenv("ENTIRE_TEST_CURSOR_CHATS_DIR", filepath.Join(isolationDir, "cursor-chats"))
	// A developer running `go test` inside `ENTIRE_CONTEXT=… ` would otherwise
	// have every File.Active() in the package resolve their shell's selection
	// (and fail with UnknownContextError against the empty isolated config).
	// contextFlagValue.Set also writes this variable process-wide; the tests
	// that call it restore it with t.Setenv, and this keeps a future one that
	// forgets from poisoning the rest of the run.
	os.Unsetenv(contexts.EnvContextVar)

	// The ConfigLoader plugin below only isolates go-git's IN-PROCESS config
	// reads. Production code under test also shells out to git (checkpoint
	// remote fetches, hooks), and those children read the developer's
	// ~/.gitconfig unless the whole process is isolated. That is not cosmetic:
	// a host with transfer.fsckObjects set makes `git fetch` hand the objects
	// to index-pack instead of unpack-objects, so the fetched commit lands in
	// a new packfile that the already-open go-git repository never indexes —
	// the checkpoint-remote heal then reports "object not found" and silently
	// keeps the empty orphan (ENCLI-378). Set process-wide (not per-test) so
	// it covers spawned binaries and git hooks. Mirrors the e2e TestMains.
	gitenv.IsolateMain()

	// External agents are discovered by scanning PATH and registered in a
	// process-wide registry that nothing resets. Tests that enable external
	// agents extend PATH rather than replace it, so an entire-agent-* on the
	// developer's PATH would register there and answer every later detection
	// test. Hide them once for the whole package.
	os.Setenv("PATH", pathWithoutExternalAgents(os.Getenv("PATH"), filepath.Join(isolationDir, "path")))

	// ENTIRE_TOKEN is isolated by ABSENCE, not by a redirected path, so it is
	// not in the block above. Left set, it outranks every stored context in
	// resolveEntireIdentityProfile, so a test driving the production identity
	// resolver sends the developer's own bearer to the host in that token's aud
	// claim — a live request to a real core from a unit test — and then fails,
	// because the resolver returns a transport error instead of the guidance
	// the test asserts. Unset, not set-to-blank: blank is "set but blank",
	// which ParseEnvToken maps to errEntireEnvTokenRejected, whose guidance also
	// carries the git-config line the tests look for — so they would pass
	// without exercising the path they exist to pin.
	if err := os.Unsetenv(auth.EnvTokenVar); err != nil {
		panic(fmt.Errorf("failed to unset %s: %w", auth.EnvTokenVar, err))
	}

	// Tests steer the agents' homes through HOME and ENTIRE_TEST_*_PROJECT_DIR;
	// a developer's relocated agent home would outrank HOME in every base-dir
	// fallback walk, in-process and in children. The list is static so a harness
	// that links fewer agents still clears every variable.
	for _, name := range agent.RelocationEnvVars() {
		os.Unsetenv(name)
	}

	// Register a default ConfigSource so tests that call ConfigScoped
	// (directly or indirectly via Commit/CreateTag) don't fail with
	// "no config loader registered".
	if regErr := plugin.Register(plugin.ConfigLoader(), func() plugin.ConfigSource {
		return config.NewEmpty()
	}); regErr != nil {
		panic(fmt.Errorf("failed to register config storers: %w", regErr))
	}

	code := m.Run()
	_ = os.RemoveAll(isolationDir)
	os.Exit(code)
}

// unsetEnv makes key absent for the duration of the test, restoring whatever it
// held — including its absence — afterwards.
//
// There is no t.Unsetenv: golang/go#52817 proposed one and it was declined as
// trivially expressible, and this pair is the workaround from that thread. The
// t.Setenv does the bookkeeping, taking the parallel guard and registering the
// restore; os.Unsetenv then makes the variable absent rather than blank.
//
// Absent and blank are not interchangeable for every reader, which is why this
// is a helper and not a t.Setenv(key, "") call. auth.ParseEnvToken is
// fail-closed and rejects a set-but-blank ENTIRE_TOKEN, so blanking it does not
// neutralise it, it makes every command that reads it fail before the test's
// own fixtures are consulted. contexts.Active reads $ENTIRE_CONTEXT as
// TrimSpace(...) != "", where blank and absent genuinely do coincide.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	os.Unsetenv(key)
}

// unsetEnv's contract is the reason six call sites could drop a hand-rolled
// LookupEnv/Cleanup restore, so pin both halves of it: the key is absent rather
// than blank while the test runs, and whatever was there — a value, or nothing
// — is back afterwards.
//
// Not parallel: t.Setenv.
func TestUnsetEnv(t *testing.T) {
	const key = "ENTIRE_TEST_UNSETENV_PROBE"

	t.Run("absent during the test, prior value restored after", func(t *testing.T) {
		t.Setenv(key, "before")
		t.Run("inner", func(t *testing.T) {
			unsetEnv(t, key)
			if v, ok := os.LookupEnv(key); ok {
				t.Fatalf("%s = %q, want absent (blank is not absent)", key, v)
			}
		})
		if v, ok := os.LookupEnv(key); !ok || v != "before" {
			t.Fatalf("%s = (%q, %v) after restore, want (%q, true)", key, v, ok, "before")
		}
	})

	t.Run("an already-absent key stays absent after restore", func(t *testing.T) {
		// Establish the absent prior state rather than assuming it. Without
		// this the subtest asserts nothing when the key happens to be exported:
		// the inner restore correctly puts the ambient value back, and this
		// subtest fails having never exercised an absent prior state at all.
		unsetEnv(t, key)
		t.Run("inner", func(t *testing.T) {
			unsetEnv(t, key)
			if v, ok := os.LookupEnv(key); ok {
				t.Fatalf("%s = %q, want absent", key, v)
			}
		})
		if v, ok := os.LookupEnv(key); ok {
			t.Fatalf("%s = %q after restore, want still absent", key, v)
		}
	})
}

// pathWithoutExternalAgents returns path with every entire-agent-* hidden. A
// directory holding one is replaced by a directory of links to its other
// entries under shadowRoot, so the git, sh or mise beside it stay reachable.
// A directory that cannot be shadowed is kept as it is.
func pathWithoutExternalAgents(path, shadowRoot string) string {
	dirs := filepath.SplitList(path)
	for i, dir := range dirs {
		if matches, err := filepath.Glob(filepath.Join(dir, "entire-agent-*")); err != nil || len(matches) == 0 {
			continue
		}
		if shadow, err := shadowWithoutExternalAgents(dir, filepath.Join(shadowRoot, strconv.Itoa(i))); err == nil {
			dirs[i] = shadow
		}
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

func shadowWithoutExternalAgents(dir, shadow string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(shadow, 0o700); err != nil {
		return "", err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "entire-agent-") {
			continue
		}
		if err := os.Symlink(filepath.Join(dir, entry.Name()), filepath.Join(shadow, entry.Name())); err != nil {
			return "", err
		}
	}
	return shadow, nil
}

func TestPathWithoutExternalAgents_KeepsTheRestOfTheDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	shared, plain := t.TempDir(), t.TempDir()
	for _, name := range []string{"entire-agent-acme", "git"} {
		require.NoError(t, os.WriteFile(filepath.Join(shared, name), []byte("#!/bin/sh\n"), 0o700))
	}
	path := shared + string(os.PathListSeparator) + plain

	dirs := filepath.SplitList(pathWithoutExternalAgents(path, t.TempDir()))

	require.Len(t, dirs, 2)
	require.Equal(t, plain, dirs[1], "a directory without an external agent stays as it is")
	_, err := os.Stat(filepath.Join(dirs[0], "git"))
	require.NoError(t, err, "the external agent's neighbours stay reachable")
	_, err = os.Stat(filepath.Join(dirs[0], "entire-agent-acme"))
	require.ErrorIs(t, err, os.ErrNotExist, "the external agent is hidden")
}
