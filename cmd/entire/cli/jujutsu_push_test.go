package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// runJj runs jj in dir, failing the test on a non-zero exit.
func runJj(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := execx.NonInteractive(context.Background(), "jj", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("jj %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// jj does not run git hooks, and Entire's checkpoint capture and push are git
// hooks (post-commit, pre-push). So `jj git push` must not be assumed to run
// Entire's pre-push work, even though a plain `git push` in the same colocated
// repository does. This is the empirical basis for the jj workspace notice and
// for the manual `entire checkpoint create --commit` path.
func TestJujutsuPushSkipsGitHooks(t *testing.T) {
	// t.Setenv rules out t.Parallel.
	if _, err := exec.LookPath("jj"); err != nil {
		t.Skip("jj is not installed")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	// Isolate jj from the developer's config: only the identity this test
	// needs, in a throwaway file.
	jjConfig := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(jjConfig, []byte("user.name = \"Test User\"\nuser.email = \"test@example.com\"\n"), 0o644); err != nil {
		t.Fatalf("write jj config: %v", err)
	}
	t.Setenv("JJ_CONFIG", jjConfig)

	// The hook appends here, so the file's absence (or emptiness) is proof it
	// did not run. An env var keeps the path out of the shell quoting.
	hookLog := filepath.Join(t.TempDir(), "pre-push.log")
	t.Setenv("ENTIRE_TEST_PRE_PUSH_LOG", hookLog)

	dir := t.TempDir()
	remote := filepath.Join(t.TempDir(), "remote.git")
	testutil.RunGit(t, filepath.Dir(remote), "init", "--bare", remote)

	runJj(t, dir, "git", "init", "--colocate")
	testutil.WriteFile(t, dir, "work.txt", "agent work\n")
	runJj(t, dir, "describe", "-m", "agent work")
	runJj(t, dir, "bookmark", "create", "main", "-r", "@")
	runJj(t, dir, "git", "remote", "add", "origin", remote)

	hookDir := filepath.Join(dir, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatalf("create hooks dir: %v", err)
	}
	hook := "#!/bin/sh\nprintf 'ran\\n' >> \"$ENTIRE_TEST_PRE_PUSH_LOG\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(hookDir, "pre-push"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-push hook: %v", err)
	}

	runJj(t, dir, "git", "push", "--bookmark", "main", "--remote", "origin")
	if data, err := os.ReadFile(hookLog); err == nil && len(data) > 0 {
		t.Fatalf("jj git push ran the git pre-push hook (%q); Entire's pre-push work cannot be assumed under jj", data)
	}

	// Contrast: the same hook does run for git's own push, so the empty log
	// above is jj skipping it, not the hook being broken.
	testutil.WriteFile(t, dir, "second.txt", "more work\n")
	testutil.RunGit(t, dir, "add", "second.txt")
	testutil.RunGit(t, dir, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "commit", "-m", "second")
	testutil.RunGit(t, dir, "push", "origin", "HEAD:main")
	data, err := os.ReadFile(hookLog)
	if err != nil || !strings.Contains(string(data), "ran") {
		t.Fatalf("git push did not run the pre-push hook (log %q, err %v); the jj assertion above would prove nothing", data, err)
	}
}
