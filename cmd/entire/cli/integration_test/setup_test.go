//go:build integration

package integration

import (
	"context"
	"fmt"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// TestMain builds the CLI binary once before running all tests.
func TestMain(m *testing.M) {
	// Build binary once to a temp directory
	tmpDir, err := os.MkdirTemp("", "entire-integration-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create temp dir for binary: %v\n", err)
		os.Exit(1)
	}

	testBinaryPath = filepath.Join(tmpDir, "entire")
	if runtime.GOOS == "windows" {
		testBinaryPath += ".exe"
	}

	// Route every spawned CLI away from the developer's real ~/.config/entire
	// (contexts.json, version_check.json), ~/.cache/entire (discovery caches),
	// and OS keychain. testing.Testing() is false in the subprocess, so the
	// internal/testdirs fallback cannot protect it — isolation must come from
	// the environment, which children inherit because all integration env
	// building starts from os.Environ() (testutil.GitIsolatedEnv).
	//
	// GIT_TERMINAL_PROMPT=0 and ENTIRE_TEST_GIT_HERMETIC form the hermeticity
	// tripwire: the latter makes GitIsolatedEnv's global git config route HTTPS
	// transport to real external hosts (github.com, gitlab.com) through a dead
	// loopback proxy, so any test whose git commands accidentally dial the network
	// fails fast instead of reaching it or prompting for credentials (regressions
	// #1463, 53bc37a88). The config lives in the file because GitIsolatedEnv strips
	// inherited GIT_CONFIG_* env; it proxies transport only (not url.insteadOf, which
	// would corrupt origin-URL forge detection) and leaves loopback servers untouched.
	isolation := map[string]string{
		"ENTIRE_CONFIG_DIR": filepath.Join(tmpDir, "entire-config"),
		"XDG_CACHE_HOME":    filepath.Join(tmpDir, "entire-cache"),
		"ENTIRE_DATA_DIR":   filepath.Join(tmpDir, "entire-data"),
		// A user-tier global_enable makes the binary install hooks into
		// the user-level Claude settings; never let that reach ~/.claude.
		"CLAUDE_CONFIG_DIR":           filepath.Join(tmpDir, "claude-config"),
		"ENTIRE_TOKEN_STORE":          "file",
		"ENTIRE_TOKEN_STORE_PATH":     filepath.Join(tmpDir, "entire-tokens.json"),
		"ENTIRE_TEST_AUTH_STORE_FILE": filepath.Join(tmpDir, "entire-auth-tokens.json"),
		"GIT_TERMINAL_PROMPT":         "0",
		testutil.EnvGitHermetic:       "1",
		// Plugin fixtures are file:// repos, which the shipped allowlist
		// refuses — nothing in production needs a local git remote, and a
		// security allowlist should not be widened for test convenience.
		// testing.Testing() is false in the spawned binary, so it is told here.
		"ENTIRE_TEST_ALLOW_FILE_REMOTES": "1",
		// Run inside a Claude Code cloud session, a git-refs settings block
		// would resolve to the v1 branch. Tests opt in through ExtraEnv.
		"CLAUDE_CODE_REMOTE": "",
	}
	for k, v := range isolation {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintf(os.Stderr, "failed to set %s: %v\n", k, err)
			os.RemoveAll(tmpDir)
			os.Exit(1)
		}
	}

	// Unset the agents' caller-session variables, for the same reason as the
	// config isolation above and with the same mechanism: the developer running
	// `mise run test:integration` is usually inside an agent, that agent
	// publishes its session ID into this process's environment, and every
	// spawned `entire` inherits it — so the binary under test resolves the
	// developer's real session as its caller and stamps it into hooks that are
	// supposed to have no session at all. Not covered by the map above because
	// isolation here means absence, not a redirected path. The list is static
	// rather than registry-derived precisely so a harness whose binary does
	// not link every agent still clears every variable — see
	// agent.callerSessionEnvVars.
	for _, name := range agent.CallerSessionEnvVars() {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "failed to unset %s: %v\n", name, err)
			os.RemoveAll(tmpDir)
			os.Exit(1)
		}
	}
	// The developer's shell-scoped login selection must not reach the spawned
	// binary either: ENTIRE_CONFIG_DIR above is an empty directory, so an
	// inherited ENTIRE_CONTEXT names a login that is not saved there and every
	// child fails with UnknownContextError before it does anything.
	if err := os.Unsetenv(contexts.EnvContextVar); err != nil {
		fmt.Fprintf(os.Stderr, "failed to unset %s: %v\n", contexts.EnvContextVar, err)
		os.RemoveAll(tmpDir)
		os.Exit(1)
	}

	// Same shape, same reason: absence, not a redirected path. ENTIRE_TOKEN
	// outranks stored contexts in the identity resolver, and gitenv.Isolated()
	// filters only GIT_CONFIG_*, so it reaches the spawned binary too — a test
	// asserting the no-identity guidance would instead get a transport error
	// from the host in the developer's token aud.
	if err := os.Unsetenv(auth.EnvTokenVar); err != nil {
		fmt.Fprintf(os.Stderr, "failed to unset %s: %v\n", auth.EnvTokenVar, err)
		os.RemoveAll(tmpDir)
		os.Exit(1)
	}

	// Same reason for the agents' relocated homes: tests steer them through
	// HOME and ENTIRE_TEST_*_PROJECT_DIR in the child env, and an inherited
	// relocation variable would outrank HOME in the base-dir fallback. The list
	// is static for the same reason as the one above.
	for _, name := range agent.RelocationEnvVars() {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "failed to unset %s: %v\n", name, err)
			os.RemoveAll(tmpDir)
			os.Exit(1)
		}
	}

	// Resume and attach ask claude for its config home (see
	// agent.EnableHomeProbes). A spawned binary is not under `go test`, so
	// without this it would start whatever claude the developer has on PATH;
	// a test that exercises the probe points it at a fake one instead.
	if err := os.Setenv("ENTIRE_TEST_CLAUDE_CONFIG_PROBE", "off"); err != nil {
		fmt.Fprintf(os.Stderr, "failed to disable the claude config probe: %v\n", err)
		os.RemoveAll(tmpDir)
		os.Exit(1)
	}

	moduleRoot := findModuleRoot()
	// Hook setup probes Claude's version. Use a deterministic executable so
	// integration tests never execute the developer's installed agent.
	if err := installClaudeVersionStub(tmpDir); err != nil {
		fmt.Fprintf(os.Stderr, "failed to isolate Claude version probe: %v\n", err)
		os.RemoveAll(tmpDir)
		os.Exit(1)
	}
	buildCmd := exec.CommandContext(context.Background(), "go", "build", "-o", testBinaryPath, ".")
	buildCmd.Dir = filepath.Join(moduleRoot, "cmd", "entire")

	buildOutput, err := buildCmd.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to build CLI binary: %v\nOutput: %s\n", err, buildOutput)
		os.RemoveAll(tmpDir)
		os.Exit(1)
	}

	// Warm the binary before any test deadline is running. First exec of a
	// freshly built ~65MB binary costs ~0.6s idle on darwin/arm64 (page-in plus
	// codesign validation, once per newly written file) and several seconds
	// under this suite's own parallel -race load, against 0.03s once warm. The
	// build is immediately above, so otherwise the first test to spawn the
	// binary pays that inside its own timeout — and the victim is whoever the
	// scheduler starts first. TestExternalCommand_SigintReachesPlugin allows 3s
	// for its plugin to signal ready, which is the budget that actually broke.
	//
	// A failed warm-up only restores that previous behaviour, so it warns
	// rather than exiting: an optimization must not become a new way for the
	// whole package to fail. The bound is here for the same reason — a hang
	// would otherwise stall the package until `go test -timeout` panics it,
	// pointing at TestMain rather than at the cause.
	warmCtx, cancelWarm := context.WithTimeout(context.Background(), 60*time.Second)
	warmCmd := execx.NonInteractive(warmCtx, testBinaryPath, "--version")
	if warmOutput, warmErr := warmCmd.CombinedOutput(); warmErr != nil {
		fmt.Fprintf(os.Stderr, "warning: could not warm CLI binary: %v\nOutput: %s\n", warmErr, warmOutput)
	}
	cancelWarm()

	// Run tests
	code := m.Run()

	// Cleanup
	os.RemoveAll(tmpDir)
	os.Exit(code)
}

func installClaudeVersionStub(dir string) error {
	const source = `package main
import ("fmt"; "os")
func main() {
	if len(os.Args) != 2 || os.Args[1] != "--version" { os.Exit(1) }
	if os.Getenv("TEST_CLAUDE_VERSION_FAIL") == "1" { os.Exit(1) }
	version := os.Getenv("TEST_CLAUDE_VERSION_OUTPUT")
	if version == "" { version = "2.1.78 (Claude Code)" }
	fmt.Println(version)
}
`
	sourcePath := filepath.Join(dir, "claude-version.go")
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		return fmt.Errorf("write version stub: %w", err)
	}
	name := "claude"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	cmd := execx.NonInteractive(context.Background(), "go", "build", "-o", filepath.Join(dir, name), sourcePath)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build version stub: %w: %s", err, output)
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return fmt.Errorf("set version stub path: %w", err)
	}
	return nil
}
