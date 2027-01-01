package strategy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clearGlobalHooksPath overrides any global core.hooksPath setting so that
// test repos use their default .git/hooks directory. Setting the local value
// takes precedence over the global one.
func clearGlobalHooksPath(t *testing.T, repoDir string) {
	t.Helper()
	testutil.RunGit(t, repoDir, "config", "--local", "core.hooksPath", filepath.Join(repoDir, ".git", "hooks"))
}

// initHooksTestRepo creates a temporary git repository, changes to it, and clears
// the repo root cache. Returns the repo directory path and the hooks directory path.
func initHooksTestRepo(t *testing.T) (string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	testutil.RunGit(t, tmpDir, "init")
	clearGlobalHooksPath(t, tmpDir)
	paths.ClearWorktreeRootCache()

	return tmpDir, filepath.Join(tmpDir, ".git", "hooks")
}

func TestGetGitDirInPath_RegularRepo(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	testutil.RunGit(t, tmpDir, "init")

	result, err := getGitDirInPath(context.Background(), tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := filepath.Join(tmpDir, ".git")

	// Resolve symlinks for comparison (macOS /var -> /private/var)
	resultResolved, err := filepath.EvalSymlinks(result)
	if err != nil {
		t.Fatalf("failed to resolve symlinks for result: %v", err)
	}
	expectedResolved, err := filepath.EvalSymlinks(expected)
	if err != nil {
		t.Fatalf("failed to resolve symlinks for expected: %v", err)
	}

	if resultResolved != expectedResolved {
		t.Errorf("expected %s, got %s", expectedResolved, resultResolved)
	}
}

func TestGetGitDirInPath_Worktree(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	mainRepo := filepath.Join(tmpDir, "main")
	worktreeDir := filepath.Join(tmpDir, "worktree")

	// Initialize main repo
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatalf("failed to create main repo dir: %v", err)
	}

	testutil.RunGit(t, mainRepo, "init")
	clearGlobalHooksPath(t, mainRepo)

	// Configure git user for the commit
	testutil.RunGit(t, mainRepo, "config", "user.email", "test@test.com")

	testutil.RunGit(t, mainRepo, "config", "user.name", "Test User")

	// Disable GPG signing for test commits
	testutil.RunGit(t, mainRepo, "config", "commit.gpgsign", "false")

	// Create an initial commit (required for worktree)
	testFile := filepath.Join(mainRepo, "test.txt")
	if err := os.WriteFile(testFile, []byte("test"), 0o644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	testutil.RunGit(t, mainRepo, "add", ".")

	testutil.RunGit(t, mainRepo, "commit", "-m", "initial")

	// Create a worktree
	testutil.RunGit(t, mainRepo, "worktree", "add", worktreeDir, "-b", "feature")

	// Test that getGitDirInPath works in the worktree
	result, err := getGitDirInPath(context.Background(), worktreeDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Resolve symlinks for comparison (macOS /var -> /private/var)
	resultResolved, err := filepath.EvalSymlinks(result)
	if err != nil {
		t.Fatalf("failed to resolve symlinks for result: %v", err)
	}
	expectedPrefix, err := filepath.EvalSymlinks(filepath.Join(mainRepo, ".git", "worktrees"))
	if err != nil {
		t.Fatalf("failed to resolve symlinks for expected prefix: %v", err)
	}

	// The git dir for a worktree should be inside main repo's .git/worktrees/
	if !strings.HasPrefix(resultResolved, expectedPrefix) {
		t.Errorf("expected git dir to be under %s, got %s", expectedPrefix, resultResolved)
	}
}

func TestGetGitDirInPath_NotARepo(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	_, err := getGitDirInPath(context.Background(), tmpDir)
	if err == nil {
		t.Fatal("expected error for non-repo directory, got nil")
	}

	expectedMsg := "not a git repository"
	if err.Error() != expectedMsg {
		t.Errorf("expected error message %q, got %q", expectedMsg, err.Error())
	}
}

func TestGetHooksDirInPath_RegularRepo(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	testutil.RunGit(t, tmpDir, "init")
	clearGlobalHooksPath(t, tmpDir)

	result, err := getHooksDirInPath(context.Background(), tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := filepath.Join(tmpDir, ".git", "hooks")

	resultResolved, err := filepath.EvalSymlinks(result)
	if err != nil {
		t.Fatalf("failed to resolve symlinks for result: %v", err)
	}
	expectedResolved, err := filepath.EvalSymlinks(expected)
	if err != nil {
		t.Fatalf("failed to resolve symlinks for expected: %v", err)
	}

	if resultResolved != expectedResolved {
		t.Errorf("expected %s, got %s", expectedResolved, resultResolved)
	}
}

func TestGetHooksDirInPath_Worktree(t *testing.T) {
	t.Parallel()

	mainRepo, worktreeDir := initHooksWorktreeRepo(t)

	result, err := getHooksDirInPath(context.Background(), worktreeDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := filepath.Join(mainRepo, ".git", "hooks")

	resultResolved, err := filepath.EvalSymlinks(result)
	if err != nil {
		t.Fatalf("failed to resolve symlinks for result: %v", err)
	}
	expectedResolved, err := filepath.EvalSymlinks(expected)
	if err != nil {
		t.Fatalf("failed to resolve symlinks for expected: %v", err)
	}

	// In a linked worktree, hooks should resolve to the common hooks dir.
	if resultResolved != expectedResolved {
		t.Errorf("expected hooks dir %s, got %s", expectedResolved, resultResolved)
	}
}

func TestGetHooksDirInPath_CoreHooksPath(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	testutil.RunGit(t, tmpDir, "init")

	// Relative core.hooksPath should resolve relative to repo root.
	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", ".githooks")
	relativeResult, err := getHooksDirInPath(context.Background(), tmpDir)
	if err != nil {
		t.Fatalf("unexpected error for relative hooks path: %v", err)
	}
	relativeExpected := filepath.Join(tmpDir, ".githooks")
	if filepath.Clean(relativeResult) != filepath.Clean(relativeExpected) {
		t.Errorf("relative core.hooksPath expected %s, got %s", relativeExpected, relativeResult)
	}

	// Absolute core.hooksPath should be returned unchanged.
	absHooksPath := filepath.Join(tmpDir, "abs-hooks")
	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", absHooksPath)
	absoluteResult, err := getHooksDirInPath(context.Background(), tmpDir)
	if err != nil {
		t.Fatalf("unexpected error for absolute hooks path: %v", err)
	}
	if filepath.Clean(absoluteResult) != filepath.Clean(absHooksPath) {
		t.Errorf("absolute core.hooksPath expected %s, got %s", absHooksPath, absoluteResult)
	}
}

func TestInstallGitHook_HooksPathNotADirectory(t *testing.T) {
	// core.hooksPath pointing at a non-directory (commonly /dev/null, the
	// "disable git hooks globally" idiom) must fail with guidance naming
	// core.hooksPath, not a raw mkdir error.
	tmpDir := t.TempDir()
	ctx := context.Background()

	testutil.RunGit(t, tmpDir, "init")

	hooksPath := "/dev/null"
	if runtime.GOOS == goosWindows {
		hooksPath = filepath.Join(tmpDir, "not-a-dir")
		if err := os.WriteFile(hooksPath, []byte("x"), 0o600); err != nil {
			t.Fatalf("failed to create non-directory hooks path: %v", err)
		}
	}
	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", hooksPath)

	t.Chdir(tmpDir)
	ClearHooksDirCache()
	paths.ClearWorktreeRootCache()

	// Assert against the resolved hooks dir (what the error prints), not the
	// configured value — git may normalize separators on Windows.
	resolvedHooksDir, resolveErr := GetHooksDir(ctx)
	if resolveErr != nil {
		t.Fatalf("GetHooksDir() failed: %v", resolveErr)
	}

	_, err := InstallGitHook(ctx, true, false)
	if err == nil {
		t.Fatal("InstallGitHook() should fail when hooks path is not a directory")
	}
	msg := err.Error()
	if !strings.Contains(msg, "core.hooksPath") {
		t.Errorf("error should name core.hooksPath, got: %s", msg)
	}
	if !strings.Contains(msg, resolvedHooksDir) {
		t.Errorf("error should include the resolved hooks path %s, got: %s", resolvedHooksDir, msg)
	}
	if !strings.Contains(msg, "git config") {
		t.Errorf("error should tell the user how to inspect/fix the setting, got: %s", msg)
	}
}

func TestInstallGitHook_HooksPathUnderNonDirectory(t *testing.T) {
	// core.hooksPath pointing below a non-directory (e.g. /dev/null/hooks)
	// makes os.Stat fail with ENOTDIR instead of succeeding on a non-dir;
	// the guidance must fire for this variant too.
	if runtime.GOOS == goosWindows {
		t.Skip("ENOTDIR detection is POSIX-specific; Windows falls back to the raw mkdir error")
	}
	tmpDir := t.TempDir()
	ctx := context.Background()

	testutil.RunGit(t, tmpDir, "init")
	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", "/dev/null/hooks")

	t.Chdir(tmpDir)
	ClearHooksDirCache()
	paths.ClearWorktreeRootCache()

	_, err := InstallGitHook(ctx, true, false)
	if err == nil {
		t.Fatal("InstallGitHook() should fail when hooks path is under a non-directory")
	}
	if !strings.Contains(err.Error(), "core.hooksPath") {
		t.Errorf("error should name core.hooksPath, got: %s", err)
	}
}

func TestInstallGitHook_HooksPathNonexistentIsCreated(t *testing.T) {
	// A configured-but-missing core.hooksPath is legitimate: the guard must
	// not fire, and MkdirAll must create the directory and install hooks.
	tmpDir := t.TempDir()
	ctx := context.Background()

	testutil.RunGit(t, tmpDir, "init")
	hooksPath := filepath.Join(tmpDir, "githooks-not-yet-created")
	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", hooksPath)

	t.Chdir(tmpDir)
	ClearHooksDirCache()
	paths.ClearWorktreeRootCache()

	count, err := InstallGitHook(ctx, true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() should create a nonexistent hooks path: %v", err)
	}
	if count == 0 {
		t.Fatal("InstallGitHook() should install hooks into the created directory")
	}
	for _, hook := range gitHookNames {
		data, readErr := os.ReadFile(filepath.Join(hooksPath, hook))
		if readErr != nil {
			t.Fatalf("expected hook %s in created hooks dir: %v", hook, readErr)
		}
		if !strings.Contains(string(data), entireHookMarker) {
			t.Errorf("hook %s should contain Entire marker", hook)
		}
	}
}

func TestInstallGitHook_WorktreeInstallsInCommonHooks(t *testing.T) {
	mainRepo, worktreeDir := initHooksWorktreeRepo(t)
	t.Chdir(worktreeDir)
	paths.ClearWorktreeRootCache()

	count, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() in worktree failed: %v", err)
	}
	if count == 0 {
		t.Fatal("InstallGitHook() should install hooks in worktree")
	}

	// Hooks should be installed in common .git/hooks, not in .git/worktrees/<name>/hooks.
	commonHooksDir := filepath.Join(mainRepo, ".git", "hooks")
	for _, hook := range gitHookNames {
		data, readErr := os.ReadFile(filepath.Join(commonHooksDir, hook))
		if readErr != nil {
			t.Fatalf("expected common hook %s to exist: %v", hook, readErr)
		}
		if !strings.Contains(string(data), entireHookMarker) {
			t.Errorf("common hook %s should contain Entire marker", hook)
		}
	}

	output := testutil.RunGit(t, worktreeDir, "rev-parse", "--git-dir")
	worktreeGitDir := strings.TrimSpace(output)
	if !filepath.IsAbs(worktreeGitDir) {
		worktreeGitDir = filepath.Join(worktreeDir, worktreeGitDir)
	}
	for _, hook := range gitHookNames {
		wtHookPath := filepath.Join(worktreeGitDir, "hooks", hook)
		if data, readErr := os.ReadFile(wtHookPath); readErr == nil && strings.Contains(string(data), entireHookMarker) {
			t.Errorf("worktree-local hook %s should not contain Entire marker (should install in common hooks dir)", hook)
		}
	}

	if !IsGitHookInstalledInDir(context.Background(), worktreeDir) {
		t.Error("IsGitHookInstalledInDir(worktree) should be true after install")
	}
}

func initHooksWorktreeRepo(t *testing.T) (string, string) {
	t.Helper()

	tmpDir := t.TempDir()
	mainRepo := filepath.Join(tmpDir, "main")
	worktreeDir := filepath.Join(tmpDir, "worktree")

	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatalf("failed to create main repo dir: %v", err)
	}

	testutil.RunGit(t, mainRepo, "init")
	clearGlobalHooksPath(t, mainRepo)

	testutil.RunGit(t, mainRepo, "config", "user.email", "test@test.com")

	testutil.RunGit(t, mainRepo, "config", "user.name", "Test User")

	testutil.RunGit(t, mainRepo, "config", "commit.gpgsign", "false")

	testFile := filepath.Join(mainRepo, "test.txt")
	if err := os.WriteFile(testFile, []byte("test"), 0o644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	testutil.RunGit(t, mainRepo, "add", ".")

	testutil.RunGit(t, mainRepo, "commit", "-m", "initial")

	testutil.RunGit(t, mainRepo, "worktree", "add", worktreeDir, "-b", "feature")

	return mainRepo, worktreeDir
}

// isGitSequenceOperation tests use t.Chdir() so cannot call t.Parallel().

func TestIsGitSequenceOperation_NoOperation(t *testing.T) {
	initHooksTestRepo(t)

	if isGitSequenceOperation(context.Background()) {
		t.Error("isGitSequenceOperation(context.Background()) = true, want false for clean repo")
	}
}

func TestIsGitSequenceOperation_RebaseMerge(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	if err := os.MkdirAll(filepath.Join(tmpDir, ".git", "rebase-merge"), 0o755); err != nil {
		t.Fatalf("failed to create rebase-merge dir: %v", err)
	}

	if !isGitSequenceOperation(context.Background()) {
		t.Error("isGitSequenceOperation(context.Background()) = false, want true during rebase-merge")
	}
}

func TestIsGitSequenceOperation_RebaseApply(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	if err := os.MkdirAll(filepath.Join(tmpDir, ".git", "rebase-apply"), 0o755); err != nil {
		t.Fatalf("failed to create rebase-apply dir: %v", err)
	}

	if !isGitSequenceOperation(context.Background()) {
		t.Error("isGitSequenceOperation(context.Background()) = false, want true during rebase-apply")
	}
}

func TestIsGitSequenceOperation_CherryPick(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	if err := os.WriteFile(filepath.Join(tmpDir, ".git", "CHERRY_PICK_HEAD"), []byte("abc123"), 0o644); err != nil {
		t.Fatalf("failed to create CHERRY_PICK_HEAD: %v", err)
	}

	if !isGitSequenceOperation(context.Background()) {
		t.Error("isGitSequenceOperation(context.Background()) = false, want true during cherry-pick")
	}
}

func TestIsGitSequenceOperation_Revert(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	if err := os.WriteFile(filepath.Join(tmpDir, ".git", "REVERT_HEAD"), []byte("abc123"), 0o644); err != nil {
		t.Fatalf("failed to create REVERT_HEAD: %v", err)
	}

	if !isGitSequenceOperation(context.Background()) {
		t.Error("isGitSequenceOperation(context.Background()) = false, want true during revert")
	}
}

func TestIsGitSequenceOperation_Worktree(t *testing.T) {
	// Test that detection works in a worktree (git dir is different)
	tmpDir := t.TempDir()
	mainRepo := filepath.Join(tmpDir, "main")
	worktreeDir := filepath.Join(tmpDir, "worktree")

	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatalf("failed to create main repo dir: %v", err)
	}

	// Initialize main repo with a commit
	testutil.RunGit(t, mainRepo, "init")

	testutil.RunGit(t, mainRepo, "config", "user.email", "test@test.com")

	testutil.RunGit(t, mainRepo, "config", "user.name", "Test User")

	// Disable GPG signing for test commits
	testutil.RunGit(t, mainRepo, "config", "commit.gpgsign", "false")

	testFile := filepath.Join(mainRepo, "test.txt")
	if err := os.WriteFile(testFile, []byte("test"), 0o644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	testutil.RunGit(t, mainRepo, "add", ".")

	testutil.RunGit(t, mainRepo, "commit", "-m", "initial")

	// Create a worktree
	testutil.RunGit(t, mainRepo, "worktree", "add", worktreeDir, "-b", "feature")

	// Change to worktree
	t.Chdir(worktreeDir)

	// Should not detect sequence operation in clean worktree
	if isGitSequenceOperation(context.Background()) {
		t.Error("isGitSequenceOperation(context.Background()) = true in clean worktree, want false")
	}

	// Get the worktree's git dir and simulate rebase state there
	output := testutil.RunGit(t, worktreeDir, "rev-parse", "--git-dir")
	gitDir := strings.TrimSpace(output)

	rebaseMergeDir := filepath.Join(gitDir, "rebase-merge")
	if err := os.MkdirAll(rebaseMergeDir, 0o755); err != nil {
		t.Fatalf("failed to create rebase-merge dir in worktree: %v", err)
	}

	// Now should detect sequence operation
	if !isGitSequenceOperation(context.Background()) {
		t.Error("isGitSequenceOperation(context.Background()) = false in worktree during rebase, want true")
	}
}

func TestInstallGitHook_Idempotent(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// First install should install hooks
	firstCount, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("First InstallGitHook() error = %v", err)
	}
	if firstCount == 0 {
		t.Error("First InstallGitHook() should install hooks (count > 0)")
	}

	// Capture hook contents after first install
	firstContents := make(map[string]string)
	for _, hook := range gitHookNames {
		data, err := os.ReadFile(filepath.Join(hooksDir, hook))
		if err != nil {
			t.Fatalf("hook %s should exist after install: %v", hook, err)
		}
		firstContents[hook] = string(data)
		if !strings.Contains(string(data), entireHookMarker) {
			t.Errorf("hook %s should contain Entire marker", hook)
		}
	}

	// Second install should return 0 (all hooks already up to date)
	secondCount, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("Second InstallGitHook() error = %v", err)
	}
	if secondCount != 0 {
		t.Errorf("Second InstallGitHook() returned %d, want 0 (hooks unchanged)", secondCount)
	}

	// Content should be identical after second install
	for _, hook := range gitHookNames {
		data, err := os.ReadFile(filepath.Join(hooksDir, hook))
		if err != nil {
			t.Fatalf("hook %s should exist: %v", hook, err)
		}
		if string(data) != firstContents[hook] {
			t.Errorf("hook %s content changed after idempotent reinstall", hook)
		}
	}
}

// TestIsGitHookInstalled_LegacyLocalDevCountsAsNotInstalled pins the trigger that
// makes the migration actually happen. EnsureSetup (every turn-start) reinstalls
// only when IsGitHookInstalled reports false, so a legacy local-dev hook — which
// still carries entireHookMarker — would otherwise read as installed forever
// while invoking a launcher script that no longer exists. Because a repo-relative
// prefix gets no availability guard and pre-push propagates exit codes, that
// state rejects `git push`.
// TestCheckGitHookState covers the three states, and specifically that a legacy
// hook is Outdated rather than Absent. The distinction is load-bearing: uninstall
// asks "is there anything of ours to remove" and would skip a stale hook if it
// read as Absent, while EnsureSetup asks "are these current" and would leave a
// stale hook forever if it read as Current.
func TestCheckGitHookState(t *testing.T) {
	t.Parallel()

	t.Run("no hooks at all is Absent", func(t *testing.T) {
		t.Parallel()
		if got := gitHookStateInHooksDir(t.TempDir()); got != GitHooksAbsent {
			t.Errorf("empty hooks dir = %v, want GitHooksAbsent", got)
		}
	})

	t.Run("a foreign hook at our path is Absent", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeCurrentManagedHooks(t, dir)
		// Overwrite one with somebody else's hook.
		if err := os.WriteFile(filepath.Join(dir, "pre-push"), []byte("#!/bin/sh\necho lefthook\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := gitHookStateInHooksDir(dir); got != GitHooksAbsent {
			t.Errorf("foreign hook = %v, want GitHooksAbsent", got)
		}
	})

	t.Run("an incomplete set is Absent", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeCurrentManagedHooks(t, dir)
		if err := os.Remove(filepath.Join(dir, "post-commit")); err != nil {
			t.Fatal(err)
		}
		if got := gitHookStateInHooksDir(dir); got != GitHooksAbsent {
			t.Errorf("incomplete set = %v, want GitHooksAbsent", got)
		}
	})

	// Kept filesystem-only rather than installing for real: initHooksTestRepo
	// chdirs, which cannot combine with t.Parallel. A real install is already
	// asserted to read Current by
	// TestIsGitHookInstalled_LegacyLocalDevCountsAsNotInstalled.
	t.Run("hooks in the current shape are Current", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeCurrentManagedHooks(t, dir)
		if got := gitHookStateInHooksDir(dir); got != GitHooksCurrent {
			t.Errorf("current-shape hooks = %v, want GitHooksCurrent", got)
		}
	})

	t.Run("a single legacy hook makes the set Outdated", func(t *testing.T) {
		t.Parallel()
		for _, legacy := range []string{
			"./scripts/entire-dev hooks git pre-push",
			`go run ./cmd/entire/main.go hooks git pre-push "$1" || true`,
		} {
			dir := t.TempDir()
			writeCurrentManagedHooks(t, dir)
			legacyContent := "#!/bin/sh\n# " + entireHookMarker + "\n" + legacy + "\n"
			if err := os.WriteFile(filepath.Join(dir, "pre-push"), []byte(legacyContent), 0o755); err != nil {
				t.Fatal(err)
			}
			if got := gitHookStateInHooksDir(dir); got != GitHooksOutdated {
				t.Errorf("legacy hook %q = %v, want GitHooksOutdated", legacy, got)
			}
		}
	})
}

// TestCheckGitHookState_UserAdditionsAreNotDrift pins that a hook Entire
// installed and the user then hand-edited is not classified as stale just because
// one of their own lines mentions `go run` or the old launcher path.
//
// The classification decides whether EnsureSetup rewrites the file, and
// InstallGitHook only backs up a hook that does NOT carry entireHookMarker — so a
// hand-edited hook is overwritten with no backup. A whole-file substring match
// would therefore silently discard the user's additions.
func TestCheckGitHookState_UserAdditionsAreNotDrift(t *testing.T) {
	t.Parallel()

	for _, userLine := range []string{
		"go run ./tools/mylint.go",
		"sh ./scripts/entire-dev-notes.sh",
	} {
		dir := t.TempDir()
		for _, hook := range gitHookNames {
			content := "#!/bin/sh\n# " + entireHookMarker + "\n" +
				"if command -v entire >/dev/null 2>&1; then entire hooks git " + hook + "; else :; fi\n" +
				userLine + "\n"
			if err := os.WriteFile(filepath.Join(dir, hook), []byte(content), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if got := gitHookStateInHooksDir(dir); got != GitHooksCurrent {
			t.Errorf("a hook whose own Entire line is current must read Current despite the user line %q, got %v", userLine, got)
		}
	}
}

// TestCheckGitHookState_LegacyEntireLineIsStillDrift is the other half: when the
// legacy launcher is on Entire's OWN invocation line, that is genuinely our stale
// hook and must be replaced, user additions around it notwithstanding.
func TestCheckGitHookState_LegacyEntireLineIsStillDrift(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, hook := range gitHookNames {
		content := "#!/bin/sh\n# " + entireHookMarker + "\n" +
			"./scripts/entire-dev hooks git " + hook + "\n" +
			"echo my own step\n"
		if err := os.WriteFile(filepath.Join(dir, hook), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := gitHookStateInHooksDir(dir); got != GitHooksOutdated {
		t.Errorf("a legacy launcher on Entire's own invocation line must read Outdated, got %v", got)
	}
}

// writeCurrentManagedHooks writes every managed hook in the shape this version
// installs. Tests that need a variant overwrite an individual hook afterwards.
func writeCurrentManagedHooks(t *testing.T, dir string) {
	t.Helper()
	for _, hook := range gitHookNames {
		content := "#!/bin/sh\n# " + entireHookMarker + "\n" + currentHookCommand(hook) + "\n"
		if err := os.WriteFile(filepath.Join(dir, hook), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// currentHookCommand is the hook's Entire invocation in the current script shape.
func currentHookCommand(hook string) string {
	if hook == prePushHook {
		return PrePushStdinRefsEnv + `=1 entire hooks git pre-push "$1"`
	}
	return "entire hooks git " + hook
}

func TestIsGitHookInstalled_LegacyLocalDevCountsAsNotInstalled(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// A current install must read as installed.
	if _, err := InstallGitHook(context.Background(), true, false); err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}
	if got := gitHookStateInHooksDir(hooksDir); got != GitHooksCurrent {
		t.Fatalf("a freshly installed hook set should read as current, got %v", got)
	}

	// Rewriting a single hook into either legacy shape must flip that to false,
	// so the next EnsureSetup replaces it. Both forms were written by local-dev
	// mode over time; a real clone was found still carrying the `go run` one.
	for _, legacyCmd := range []string{
		"./scripts/entire-dev hooks git pre-push",
		`go run ./cmd/entire/main.go hooks git pre-push "$1" || true`,
	} {
		if _, err := InstallGitHook(context.Background(), true, false); err != nil {
			t.Fatalf("reinstall before seeding: %v", err)
		}
		legacy := "#!/bin/sh\n# " + entireHookMarker + "\n" + legacyCmd + "\n"
		if err := os.WriteFile(filepath.Join(hooksDir, "pre-push"), []byte(legacy), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := gitHookStateInHooksDir(hooksDir); got != GitHooksOutdated {
			t.Errorf("a hook running Entire from the working tree must read as outdated, got %v: %s", got, legacyCmd)
		}
	}
}

func TestInstallGitHook_RewritesLegacyLocalDevHooks(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Seed hooks in the shape the removed local-dev mode wrote: a repo-relative
	// launcher script. They carry entireHookMarker, so they are ours to replace.
	const legacyPrefix = "./scripts/entire-dev"
	for _, hook := range gitHookNames {
		content := "#!/bin/sh\n# " + entireHookMarker + "\n" + legacyPrefix + " hooks git " + hook + "\n"
		if err := os.WriteFile(filepath.Join(hooksDir, hook), []byte(content), 0o755); err != nil {
			t.Fatalf("seed %s: %v", hook, err)
		}
	}

	count, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}
	if count == 0 {
		t.Fatal("InstallGitHook() should rewrite legacy local-dev hooks (content changed)")
	}

	for _, hook := range gitHookNames {
		data, err := os.ReadFile(filepath.Join(hooksDir, hook))
		if err != nil {
			t.Fatalf("hook %s should exist: %v", hook, err)
		}
		content := string(data)
		if strings.Contains(content, "scripts/entire-dev") {
			t.Errorf("hook %s still runs a script inside the working tree, got:\n%s", hook, content)
		}
		if !strings.Contains(content, "entire hooks git") {
			t.Errorf("hook %s should invoke the entire binary, got:\n%s", hook, content)
		}
	}
}

func TestGitHookCommand_GuardsEveryInstallablePrefix(t *testing.T) {
	t.Parallel()

	const args = `prepare-commit-msg "$1" "$2" 2>/dev/null || true`

	cases := []struct {
		name      string
		prefix    string
		wantGuard string
	}{
		{"bare binary on PATH", "entire", "command -v entire >/dev/null 2>&1"},
		{"absolute unix path", "'/opt/homebrew/bin/entire'", "[ -x '/opt/homebrew/bin/entire' ]"},
		{"windows absolute path", `'C:\Users\me\entire.exe'`, `[ -f 'C:\Users\me\entire.exe' ]`},
		// An unclassifiable absolute form (UNC / network share) must still be
		// guarded rather than falling through unguarded.
		{"windows UNC path", `'\\server\share\entire.exe'`, `[ -x '\\server\share\entire.exe' ]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			command := gitHookCommand(tc.prefix, args, false)

			if !strings.Contains(command, tc.wantGuard) {
				t.Errorf("command should guard on %q, got: %s", tc.wantGuard, command)
			}
			if !strings.HasPrefix(command, "if ") {
				t.Errorf("every hook command must be guarded by an existence test, got: %s", command)
			}
			if !strings.Contains(command, tc.prefix+" hooks git "+args) {
				t.Errorf("command should invoke the prefix verbatim, got: %s", command)
			}
			// No build-probe or fallback logic belongs in a hook command.
			if strings.Contains(command, "go build") || strings.Contains(command, "go run") {
				t.Errorf("hook command must not build or run from source: %s", command)
			}
		})
	}
}

// TestHookCmdPrefix_NeverNamesRepoContent enforces the invariant the local-dev
// removal was about: the prefix embedded in a git hook must name a binary outside
// the repository, never a path that resolves inside the working tree. A
// repo-relative prefix would run whatever the checked-out branch contains on every
// git operation.
func TestHookCmdPrefix_NeverNamesRepoContent(t *testing.T) {
	t.Parallel()

	for _, absolutePath := range []bool{false, true} {
		prefix, err := hookCmdPrefix(absolutePath)
		if err != nil {
			t.Fatalf("hookCmdPrefix(%v) error = %v", absolutePath, err)
		}
		if prefix == "entire" {
			continue // resolved through PATH, not the repo
		}
		unquoted := strings.Trim(prefix, "'")
		if !filepath.IsAbs(unquoted) {
			t.Errorf("hookCmdPrefix(%v) = %q, which is not absolute — a relative prefix resolves inside the repo", absolutePath, prefix)
		}
		if strings.HasPrefix(unquoted, ".") || strings.Contains(unquoted, "$(") {
			t.Errorf("hookCmdPrefix(%v) = %q must not reference repository content or resolve a path at hook runtime", absolutePath, prefix)
		}
	}
}

func TestInstallGitHook_AbsoluteGitHookPath(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Install with absolutePath=true
	count, err := InstallGitHook(context.Background(), true, true)
	if err != nil {
		t.Fatalf("InstallGitHook(absolutePath=true) error = %v", err)
	}
	if count == 0 {
		t.Fatal("InstallGitHook(absolutePath=true) should install hooks")
	}

	// Get the expected absolute path (shell-quoted)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks() error = %v", err)
	}
	quoted := shellQuote(resolved)

	for _, hook := range gitHookNames {
		data, err := os.ReadFile(filepath.Join(hooksDir, hook))
		if err != nil {
			t.Fatalf("hook %s should exist: %v", hook, err)
		}
		content := string(data)
		if !strings.Contains(content, quoted) {
			t.Errorf("hook %s should contain shell-quoted absolute path %q, got:\n%s", hook, quoted, content)
		}
		if strings.Contains(content, "\nentire ") {
			t.Errorf("hook %s should not use bare 'entire' prefix when absolutePath=true", hook)
		}
	}
}

func TestShellQuote(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{"/usr/local/bin/entire", "'/usr/local/bin/entire'"},
		{"/Users/John O'Brien/bin/entire", "'/Users/John O'\\''Brien/bin/entire'"},
		{"/path with spaces/entire", "'/path with spaces/entire'"},
		{"/simple", "'/simple'"},
	}

	for _, tt := range tests {
		got := shellQuote(tt.input)
		if got != tt.want {
			t.Errorf("shellQuote(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestGitHookCommand_MissingWarningIsNonFatal(t *testing.T) {
	t.Parallel()

	command := gitHookCommand("entire", `commit-msg "$1" || true`, true)
	if !strings.Contains(command, ">&2 || :") {
		t.Fatalf("missing-entire warning should be explicitly non-fatal, got:\n%s", command)
	}
}

func TestGitHookCommandAvailableTest_WindowsAbsolutePath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		cmdPrefix string
		want      string
	}{
		{
			name:      "backslash path",
			cmdPrefix: shellQuote(`C:\Program Files\Entire\entire.exe`),
			want:      `[ -f 'C:\Program Files\Entire\entire.exe' ]`,
		},
		{
			name:      "slash path",
			cmdPrefix: shellQuote(`z:/tools/entire.exe`),
			want:      `[ -f 'z:/tools/entire.exe' ]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := gitHookCommandAvailableTest(tt.cmdPrefix)
			if got != tt.want {
				t.Fatalf("gitHookCommandAvailableTest(%q) = %q, want %q", tt.cmdPrefix, got, tt.want)
			}
		})
	}
}

func TestInstallGitHook_CoreHooksPathRelative(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	// Simulate Husky-style override: hooks live outside .git/hooks.
	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", ".husky/_")

	count, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}
	if count == 0 {
		t.Fatal("InstallGitHook() should install hooks when core.hooksPath is set")
	}

	configuredHooksDir := filepath.Join(tmpDir, ".husky", "_")
	for _, hook := range gitHookNames {
		hookPath := filepath.Join(configuredHooksDir, hook)
		data, readErr := os.ReadFile(hookPath)
		if readErr != nil {
			t.Fatalf("expected hook %s in core.hooksPath dir: %v", hook, readErr)
		}
		if !strings.Contains(string(data), entireHookMarker) {
			t.Errorf("hook %s in core.hooksPath dir should contain Entire marker", hook)
		}
	}

	// Ensure we did not incorrectly write Entire hooks into .git/hooks.
	defaultHooksDir := filepath.Join(tmpDir, ".git", "hooks")
	for _, hook := range gitHookNames {
		defaultHookPath := filepath.Join(defaultHooksDir, hook)
		if data, readErr := os.ReadFile(defaultHookPath); readErr == nil && strings.Contains(string(data), entireHookMarker) {
			t.Errorf("default hook %s should not contain Entire marker when core.hooksPath is set", hook)
		}
	}

	if !IsGitHookInstalledInDir(context.Background(), tmpDir) {
		t.Error("IsGitHookInstalledInDir() should detect hooks installed in core.hooksPath")
	}
}

func TestRemoveGitHook_CoreHooksPathRelative(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", ".husky/_")

	installCount, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}
	if installCount == 0 {
		t.Fatal("InstallGitHook() should install hooks before removal test")
	}

	// Hooks must be installed in core.hooksPath (not .git/hooks).
	configuredHooksDir := filepath.Join(tmpDir, ".husky", "_")
	for _, hook := range gitHookNames {
		hookPath := filepath.Join(configuredHooksDir, hook)
		if _, statErr := os.Stat(hookPath); statErr != nil {
			t.Fatalf("expected hook %s in core.hooksPath before removal: %v", hook, statErr)
		}
	}

	removeCount, err := RemoveGitHook(context.Background())
	if err != nil {
		t.Fatalf("RemoveGitHook(context.Background()) error = %v", err)
	}
	if removeCount != installCount {
		t.Errorf("RemoveGitHook(context.Background()) returned %d, want %d", removeCount, installCount)
	}

	for _, hook := range gitHookNames {
		hookPath := filepath.Join(configuredHooksDir, hook)
		if _, statErr := os.Stat(hookPath); !os.IsNotExist(statErr) {
			t.Errorf("hook file %s should not exist in core.hooksPath after removal", hook)
		}
	}

	if IsGitHookInstalledInDir(context.Background(), tmpDir) {
		t.Error("IsGitHookInstalledInDir() should be false after removing hooks in core.hooksPath")
	}
}

func TestRemoveGitHook_RemovesInstalledHooks(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	// Install hooks first
	installCount, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}
	if installCount == 0 {
		t.Fatal("InstallGitHook() should install hooks")
	}

	// Verify hooks are installed
	if !IsGitHookInstalled(context.Background()) {
		t.Fatal("hooks should be installed before removal test")
	}

	// Remove hooks
	removeCount, err := RemoveGitHook(context.Background())
	if err != nil {
		t.Fatalf("RemoveGitHook(context.Background()) error = %v", err)
	}
	if removeCount != installCount {
		t.Errorf("RemoveGitHook(context.Background()) returned %d, want %d (same as installed)", removeCount, installCount)
	}

	// Verify hooks are removed
	if IsGitHookInstalled(context.Background()) {
		t.Error("hooks should not be installed after removal")
	}

	// Verify hook files no longer exist
	hooksDir := filepath.Join(tmpDir, ".git", "hooks")
	for _, hookName := range gitHookNames {
		hookPath := filepath.Join(hooksDir, hookName)
		if _, err := os.Stat(hookPath); !os.IsNotExist(err) {
			t.Errorf("hook file %s should not exist after removal", hookName)
		}
	}
}

func TestRemoveGitHook_NoHooksInstalled(t *testing.T) {
	initHooksTestRepo(t)

	// Remove hooks when none are installed - should handle gracefully
	removeCount, err := RemoveGitHook(context.Background())
	if err != nil {
		t.Fatalf("RemoveGitHook(context.Background()) error = %v", err)
	}
	if removeCount != 0 {
		t.Errorf("RemoveGitHook(context.Background()) returned %d, want 0 (no hooks to remove)", removeCount)
	}
}

func TestRemoveGitHook_IgnoresNonEntireHooks(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Create a non-Entire hook manually
	customHookPath := filepath.Join(hooksDir, "pre-commit")
	customHookContent := "#!/bin/sh\necho 'custom hook'"
	if err := os.WriteFile(customHookPath, []byte(customHookContent), 0o755); err != nil {
		t.Fatalf("failed to create custom hook: %v", err)
	}

	// Remove hooks - should not remove the custom hook
	removeCount, err := RemoveGitHook(context.Background())
	if err != nil {
		t.Fatalf("RemoveGitHook(context.Background()) error = %v", err)
	}
	if removeCount != 0 {
		t.Errorf("RemoveGitHook(context.Background()) returned %d, want 0 (custom hook should not be removed)", removeCount)
	}

	// Verify custom hook still exists
	if _, err := os.Stat(customHookPath); os.IsNotExist(err) {
		t.Error("custom hook should still exist after RemoveGitHook(context.Background())")
	}
}

func TestRemoveGitHook_NotAGitRepo(t *testing.T) {
	// Create a temp directory without git init
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// Clear cache so paths resolve correctly
	paths.ClearWorktreeRootCache()

	// Remove hooks in non-git directory - should return error
	_, err := RemoveGitHook(context.Background())
	if err == nil {
		t.Fatal("RemoveGitHook(context.Background()) should return error for non-git directory")
	}
}

func TestInstallGitHook_BacksUpCustomHook(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Create a custom prepare-commit-msg hook
	customHookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	customContent := "#!/bin/sh\necho 'my custom hook'\n"
	if err := os.WriteFile(customHookPath, []byte(customContent), 0o755); err != nil {
		t.Fatalf("failed to create custom hook: %v", err)
	}

	count, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}
	if count == 0 {
		t.Error("InstallGitHook() should install hooks")
	}

	// Verify custom hook was backed up
	backupPath := customHookPath + backupSuffix
	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("backup file should exist at %s: %v", backupPath, err)
	}
	if string(backupData) != customContent {
		t.Errorf("backup content = %q, want %q", string(backupData), customContent)
	}

	// Verify installed hook has our marker and chain call
	hookData, err := os.ReadFile(customHookPath)
	if err != nil {
		t.Fatalf("hook file should exist: %v", err)
	}
	hookContent := string(hookData)
	if !strings.Contains(hookContent, entireHookMarker) {
		t.Error("installed hook should contain Entire marker")
	}
	if !strings.Contains(hookContent, chainComment) {
		t.Error("installed hook should contain chain call")
	}
	if !strings.Contains(hookContent, "prepare-commit-msg"+backupSuffix) {
		t.Error("chain call should reference the backup file")
	}
}

func TestManagedGitHookNames_IncludesPostRewrite(t *testing.T) {
	t.Parallel()

	names := ManagedGitHookNames()
	if !slices.Contains(names, "post-rewrite") {
		t.Fatalf("ManagedGitHookNames() = %v, want post-rewrite included", names)
	}
}

func TestInstallGitHook_InstallsPostRewrite(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	count, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}
	if count == 0 {
		t.Fatal("InstallGitHook() should install hooks")
	}

	hookPath := filepath.Join(hooksDir, "post-rewrite")
	hookData, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("post-rewrite hook should exist: %v", err)
	}

	hookContent := string(hookData)
	if !strings.Contains(hookContent, entireHookMarker) {
		t.Error("installed post-rewrite hook should contain Entire marker")
	}
	if !strings.Contains(hookContent, `entire hooks git post-rewrite "$1" 2>/dev/null || true`) {
		t.Errorf("installed post-rewrite hook content missing expected command:\n%s", hookContent)
	}
}

func TestGitHookCommitMsg_MissingEntireWarnsAndAllowsCommit(t *testing.T) {
	t.Parallel()

	shPath := requireShell(t)
	tempDir := t.TempDir()
	msgFile := filepath.Join(tempDir, "COMMIT_EDITMSG")
	if err := os.WriteFile(msgFile, []byte("commit message\n"), 0o600); err != nil {
		t.Fatalf("failed to write commit message: %v", err)
	}

	hook := findHookSpec(t, buildHookSpecs("entire"), "commit-msg")
	hookPath := filepath.Join(tempDir, "commit-msg")
	if err := os.WriteFile(hookPath, []byte(hook.content), 0o755); err != nil {
		t.Fatalf("failed to write hook: %v", err)
	}

	cmd := exec.CommandContext(context.Background(), shPath, hookPath, msgFile)
	cmd.Env = envWithPath(t.TempDir())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("commit-msg hook should allow commit when entire is missing: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), missingEntireGitHookWarning) {
		t.Fatalf("missing entire warning not printed, got:\n%s", output)
	}
}

func TestGitHookPrePush_MissingEntireSkipsSilentlyAndAllowsPush(t *testing.T) {
	t.Parallel()

	shPath := requireShell(t)
	tempDir := t.TempDir()

	hook := findHookSpec(t, buildHookSpecs("entire"), "pre-push")
	hookPath := filepath.Join(tempDir, "pre-push")
	if err := os.WriteFile(hookPath, []byte(hook.content), 0o755); err != nil {
		t.Fatalf("failed to write hook: %v", err)
	}

	cmd := exec.CommandContext(context.Background(), shPath, hookPath, "origin")
	cmd.Env = envWithPath(t.TempDir())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pre-push hook should allow push when entire is missing: %v\n%s", err, output)
	}
	if strings.Contains(string(output), missingEntireGitHookWarning) {
		t.Fatalf("pre-push hook should skip missing entire silently, got:\n%s", output)
	}
}

func TestGitHookCommitMsg_EntireFailureAllowsCommit(t *testing.T) {
	t.Parallel()

	shPath := requireShell(t)
	tempDir := t.TempDir()
	binDir := t.TempDir()
	msgFile := filepath.Join(tempDir, "COMMIT_EDITMSG")
	if err := os.WriteFile(msgFile, []byte("commit message\n"), 0o600); err != nil {
		t.Fatalf("failed to write commit message: %v", err)
	}

	// The hook only needs an `entire` that exists and fails: it emits
	// `if command -v entire ...; then entire hooks git commit-msg "$1" || true;
	// else <warn>; fi`, so the name has to resolve (or the warning this test
	// forbids would print) and `|| true` discards whatever it exits with. The
	// script this replaces exited 42, but no code path read that value, so
	// linking `false` preserves the behaviour under test and — being a link,
	// not a written file — cannot hit the ETXTBSY race described above.
	linkExecutable(t, filepath.Join(binDir, "entire"), "false")

	hook := findHookSpec(t, buildHookSpecs("entire"), "commit-msg")
	hookPath := filepath.Join(tempDir, "commit-msg")
	if err := os.WriteFile(hookPath, []byte(hook.content), 0o755); err != nil {
		t.Fatalf("failed to write hook: %v", err)
	}

	cmd := exec.CommandContext(context.Background(), shPath, hookPath, msgFile)
	cmd.Env = envWithPath(binDir)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("commit-msg hook should allow commit when entire handler fails: %v\n%s", err, output)
	}
	if strings.Contains(string(output), missingEntireGitHookWarning) {
		t.Fatalf("missing-entire warning should not print when entire exists, got:\n%s", output)
	}
}

func TestGitHookCommitMsg_MissingEntireStillRunsChainedHook(t *testing.T) {
	t.Parallel()

	shPath := requireShell(t)
	tempDir := t.TempDir()
	binDir := t.TempDir()
	msgFile := filepath.Join(tempDir, "COMMIT_EDITMSG")
	markerFile := msgFile + ".backup-ran"
	if err := os.WriteFile(msgFile, []byte("commit message\n"), 0o600); err != nil {
		t.Fatalf("failed to write commit message: %v", err)
	}
	// The generated hook calls dirname (hooks.go: _entire_hook_dir=...), and
	// envWithPath makes binDir the entire PATH, so binDir has to provide it.
	// The stand-in it replaces only reimplemented ${1%/*}, so linking the real
	// one is behaviour-identical.
	linkExecutable(t, filepath.Join(binDir, "dirname"), "dirname")

	hook := findHookSpec(t, buildHookSpecs("entire"), "commit-msg")
	hookPath := filepath.Join(tempDir, "commit-msg")
	content := generateChainedContent(hook.content, "commit-msg")
	if err := os.WriteFile(hookPath, []byte(content), 0o755); err != nil {
		t.Fatalf("failed to write hook: %v", err)
	}
	backupPath := hookPath + backupSuffix
	backupContent := "#!/bin/sh\nprintf 'backup ran\\n' > \"$1.backup-ran\"\n"
	if err := os.WriteFile(backupPath, []byte(backupContent), 0o755); err != nil {
		t.Fatalf("failed to write backup hook: %v", err)
	}

	cmd := exec.CommandContext(context.Background(), shPath, hookPath, msgFile)
	cmd.Env = envWithPath(binDir)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chained commit-msg hook should allow commit when entire is missing: %v\n%s", err, output)
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("backup hook did not run: %v\n%s", err, output)
	}
}

// linkExecutable places an ETXTBSY-immune stand-in for the real `name` binary
// at dst, for tests that hand a fabricated PATH to a shell subprocess.
//
// Writing the stand-in as a script is the shape to avoid: a written-then-exec'd
// file is an ETXTBSY target (golang/go#22315). Between os.WriteFile's
// open-for-write and its close, any of this package's parallel tests can fork,
// the child inherits the write fd, and exec of that file then fails with "Text
// file busy" until the child closes it. Go's os/exec retries ETXTBSY for
// commands it starts, but these execs happen inside the sh subprocess, so
// nothing retries: the hook dies mid-script and the test reports whichever
// later assertion noticed, which points nowhere near the cause. A link is never
// a write target, so the race has no purchase.
//
// Symlink first, hard link second: Windows without Developer Mode or admin
// refuses symlinks, while a hard link is the same inode (equally immune) but
// cannot cross filesystems, which is the common case here since t.TempDir and
// the system binary usually differ. Skip if neither works — this is a test
// prerequisite, like requireShell's missing sh, not a failure of the code under
// test.
func linkExecutable(t *testing.T, dst, name string) {
	t.Helper()

	realPath, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s not available on PATH", name)
	}
	if symlinkErr := os.Symlink(realPath, dst); symlinkErr == nil {
		return
	}
	if linkErr := os.Link(realPath, dst); linkErr != nil {
		t.Skipf("cannot link %s into the fake PATH: %v", name, linkErr)
	}
}

func requireShell(t *testing.T) string {
	t.Helper()

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	return shPath
}

func findHookSpec(t *testing.T, specs []hookSpec, name string) hookSpec {
	t.Helper()

	for _, spec := range specs {
		if spec.name == name {
			return spec
		}
	}
	t.Fatalf("hook spec %q not found", name)
	return hookSpec{}
}

func envWithPath(path string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PATH=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "PATH="+path)
}

func TestInstallGitHook_KeepsBothBackupAndNewForeignHook(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Create a backup file manually (simulating a previous backup)
	firstBackupContent := "#!/bin/sh\necho 'first custom hook'\n"
	backupPath := filepath.Join(hooksDir, "prepare-commit-msg"+backupSuffix)
	if err := os.WriteFile(backupPath, []byte(firstBackupContent), 0o755); err != nil {
		t.Fatalf("failed to create backup: %v", err)
	}

	// Create a second custom hook at the standard path
	secondCustomContent := "#!/bin/sh\necho 'second custom hook'\n"
	hookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	if err := os.WriteFile(hookPath, []byte(secondCustomContent), 0o755); err != nil {
		t.Fatalf("failed to create second custom hook: %v", err)
	}

	_, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	// The current hook becomes the backup; the previous one is kept as an older copy.
	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("backup should still exist: %v", err)
	}
	if string(backupData) != secondCustomContent {
		t.Errorf("backup content = %q, want the current hook %q", string(backupData), secondCustomContent)
	}
	older, err := filepath.Glob(backupPath + ".*")
	if err != nil || len(older) != 1 {
		t.Fatalf("older copies = %v, %v; want one", older, err)
	}
	if data, err := os.ReadFile(older[0]); err != nil || string(data) != firstBackupContent {
		t.Errorf("older copy = %q, %v; want the previous backup", data, err)
	}

	// Verify our hook was installed with chain call
	hookData, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("hook should exist: %v", err)
	}
	if !strings.Contains(string(hookData), entireHookMarker) {
		t.Error("hook should contain Entire marker")
	}
	if !strings.Contains(string(hookData), chainComment) {
		t.Error("hook should contain chain call since backup exists")
	}
}

func TestInstallGitHook_IdempotentWithChaining(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Create a custom hook, then install
	customHookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	if err := os.WriteFile(customHookPath, []byte("#!/bin/sh\necho custom\n"), 0o755); err != nil {
		t.Fatalf("failed to create custom hook: %v", err)
	}

	firstCount, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("first InstallGitHook() error = %v", err)
	}
	if firstCount == 0 {
		t.Error("first install should install hooks")
	}

	// Re-install should return 0 (idempotent)
	secondCount, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("second InstallGitHook() error = %v", err)
	}
	if secondCount != 0 {
		t.Errorf("second InstallGitHook() = %d, want 0 (idempotent)", secondCount)
	}
}

func TestInstallGitHook_NoBackupWhenNoExistingHook(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	_, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	// No .pre-entire files should exist
	for _, hook := range gitHookNames {
		backupPath := filepath.Join(hooksDir, hook+backupSuffix)
		if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
			t.Errorf("backup %s should not exist for fresh install", hook+backupSuffix)
		}

		// Hook should not contain chain call
		data, err := os.ReadFile(filepath.Join(hooksDir, hook))
		if err != nil {
			t.Fatalf("hook %s should exist: %v", hook, err)
		}
		if strings.Contains(string(data), chainComment) {
			t.Errorf("hook %s should not contain chain call for fresh install", hook)
		}
	}
}

func TestInstallGitHook_MixedHooks(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Only create custom hooks for some hooks
	customHooks := map[string]string{
		"prepare-commit-msg": "#!/bin/sh\necho 'custom pcm'\n",
		"pre-push":           "#!/bin/sh\necho 'custom prepush'\n",
	}
	for name, content := range customHooks {
		hookPath := filepath.Join(hooksDir, name)
		if err := os.WriteFile(hookPath, []byte(content), 0o755); err != nil {
			t.Fatalf("failed to create %s: %v", name, err)
		}
	}

	_, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	// Hooks with pre-existing content should have backups and chain calls
	for name := range customHooks {
		backupPath := filepath.Join(hooksDir, name+backupSuffix)
		if _, err := os.Stat(backupPath); os.IsNotExist(err) {
			t.Errorf("backup for %s should exist", name)
		}

		data, err := os.ReadFile(filepath.Join(hooksDir, name))
		if err != nil {
			t.Fatalf("hook %s should exist: %v", name, err)
		}
		if !strings.Contains(string(data), chainComment) {
			t.Errorf("hook %s should contain chain call", name)
		}
	}

	// Hooks without pre-existing content should NOT have backups or chain calls
	noCustom := []string{"commit-msg", "post-commit"}
	for _, name := range noCustom {
		backupPath := filepath.Join(hooksDir, name+backupSuffix)
		if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
			t.Errorf("backup for %s should NOT exist", name)
		}

		data, err := os.ReadFile(filepath.Join(hooksDir, name))
		if err != nil {
			t.Fatalf("hook %s should exist: %v", name, err)
		}
		if strings.Contains(string(data), chainComment) {
			t.Errorf("hook %s should NOT contain chain call", name)
		}
	}
}

func TestRemoveGitHook_RestoresBackup(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Create a custom hook, install (backs it up), then remove
	customContent := "#!/bin/sh\necho 'my custom hook'\n"
	hookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	if err := os.WriteFile(hookPath, []byte(customContent), 0o755); err != nil {
		t.Fatalf("failed to create custom hook: %v", err)
	}

	_, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	res, err := RemoveGitHookDetailed(context.Background())
	if err != nil {
		t.Fatalf("RemoveGitHookDetailed() error = %v", err)
	}
	if res.Removed == 0 {
		t.Error("RemoveGitHookDetailed() should remove hooks")
	}
	if !slices.Equal(res.Restored, []string{"prepare-commit-msg"}) {
		t.Errorf("Restored = %v, want [prepare-commit-msg]", res.Restored)
	}

	// Original custom hook should be restored
	data, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("hook should be restored: %v", err)
	}
	if string(data) != customContent {
		t.Errorf("restored hook content = %q, want %q", string(data), customContent)
	}

	// Backup should be gone
	backupPath := hookPath + backupSuffix
	if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
		t.Error("backup should be removed after restore")
	}
}

// The install tells the user their existing hook is kept and still runs, and
// names where it went, so a hook that "disappeared" from .git/hooks is not
// mistaken for a deleted one.
func TestInstallGitHook_ReportsKeptHook(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	hookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho 'mine'\n"), 0o755); err != nil {
		t.Fatalf("failed to create custom hook: %v", err)
	}

	stderr := captureStderrWriter(t)
	if _, err := InstallGitHook(context.Background(), true, false); err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	want := "[entire] Your prepare-commit-msg hook still runs, after Entire's (moved to " + hookPath + backupSuffix + ")."
	if !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
	}
	if strings.Count(stderr.String(), "still runs") != 1 {
		t.Errorf("stderr = %q, want exactly one kept-hook line (only one hook pre-existed)", stderr.String())
	}
}

// When a backup already exists, the hook now at the path takes its place and
// keeps running; the warning names the older copy, which no longer runs.
func TestInstallGitHook_WarnsWhenRotatingExistingBackup(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	hookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho 'new'\n"), 0o755); err != nil {
		t.Fatalf("failed to create hook: %v", err)
	}
	if err := os.WriteFile(hookPath+backupSuffix, []byte("#!/bin/sh\necho 'old'\n"), 0o755); err != nil {
		t.Fatalf("failed to create backup: %v", err)
	}

	stderr := captureStderrWriter(t)
	if _, err := InstallGitHook(context.Background(), true, false); err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	want := "[entire] prepare-commit-msg changed since Entire backed it up. The current version now runs after Entire's; the older copy was kept as prepare-commit-msg" + backupSuffix + "."
	if !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
	}
	backup, err := os.ReadFile(hookPath + backupSuffix)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if !strings.Contains(string(backup), "echo 'new'") {
		t.Errorf("backup = %q, want the hook that was at the path", backup)
	}
}

func TestRemoveGitHook_RestoresBackupWhenHookAlreadyGone(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Create custom hook, install (creates backup), then delete the main hook
	customContent := "#!/bin/sh\necho 'original'\n"
	hookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	if err := os.WriteFile(hookPath, []byte(customContent), 0o755); err != nil {
		t.Fatalf("failed to create custom hook: %v", err)
	}

	_, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	// Simulate another tool deleting our hook
	if err := os.Remove(hookPath); err != nil {
		t.Fatalf("failed to remove hook: %v", err)
	}

	_, err = RemoveGitHook(context.Background())
	if err != nil {
		t.Fatalf("RemoveGitHook(context.Background()) error = %v", err)
	}

	// Backup should be restored even though the main hook was already gone
	data, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal("backup should be restored to main hook path")
	}
	if string(data) != customContent {
		t.Errorf("restored hook content = %q, want %q", string(data), customContent)
	}

	// Backup file should be gone
	backupPath := hookPath + backupSuffix
	if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
		t.Error("backup file should not exist after restore")
	}
}

func TestGenerateChainedContent(t *testing.T) {
	t.Parallel()

	base := "#!/bin/sh\n# Entire CLI hooks\nentire hooks git post-commit || true\n"
	result := generateChainedContent(base, "post-commit")

	// Should start with the base content
	if !strings.HasPrefix(result, base) {
		t.Error("chained content should start with base content")
	}

	// Should contain the chain comment
	if !strings.Contains(result, chainComment) {
		t.Error("chained content should contain chain comment")
	}

	// Should resolve hook directory from $0
	if !strings.Contains(result, `_entire_hook_dir="$(dirname "$0")"`) {
		t.Error("chained content should resolve hook directory from $0")
	}

	// Should check executable permission on backup
	expectedCheck := `[ -x "$_entire_hook_dir/post-commit` + backupSuffix + `" ]`
	if !strings.Contains(result, expectedCheck) {
		t.Errorf("chained content should check -x on backup, got:\n%s", result)
	}

	// Should forward all arguments with "$@"
	expectedExec := `"$_entire_hook_dir/post-commit` + backupSuffix + `" "$@"`
	if !strings.Contains(result, expectedExec) {
		t.Errorf("chained content should execute backup with $@, got:\n%s", result)
	}
}

// Whatever runs after Entire's pre-push line (a hook Entire chains to, or the
// next line of a Husky script, typically `git lfs pre-push`) must still receive
// git's ref list on stdin after Entire has read it, and Entire's failure must
// end the script there: otherwise a later command's status decides the push
// and an abort from Entire is lost.
// When the temp file cannot be created, nothing has read git's stdin yet, so
// Entire runs without the list (as an old hook would) and the commands after it
// still get git's stdin. When it was created but writing it fails, cat has
// already consumed stdin and the commands after Entire would get an empty list
// (for `git lfs pre-push`, a push without its objects), so the push stops.
func TestPrePushHookLine_UnwritableTMPDIRFallsBack(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("runs the generated POSIX sh script")
	}
	const refs = "refs/heads/main 1111111111111111111111111111111111111111 refs/heads/main 2222222222222222222222222222222222222222\n"
	for _, tc := range []struct {
		name       string
		entireExit int
	}{
		{name: "mktemp fails, entire succeeds", entireExit: 0},
		{name: "mktemp fails, entire fails", entireExit: 3},
	} {
		entireExit := tc.entireExit
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			binDir := filepath.Join(dir, "bin")
			require.NoError(t, os.MkdirAll(binDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "entire"),
				[]byte(fmt.Sprintf("#!/bin/sh\nenv > %q\nexit %d\n", filepath.Join(dir, "entire.env"), entireExit)), 0o755))
			tmpDir := filepath.Join(dir, "missing")
			script := "#!/bin/sh\n" + prePushHookLine(bareEntireHookCmd) + "\n/bin/cat > " + filepath.Join(dir, "after.stdin") + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, prePushHook), []byte(script), 0o755))

			cmd := exec.CommandContext(t.Context(), "sh", filepath.Join(dir, prePushHook), "origin", "url")
			cmd.Stdin = strings.NewReader(refs)
			cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"TMPDIR="+tmpDir)
			err := cmd.Run()
			exit := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exit = exitErr.ExitCode()
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, entireExit, exit, "the script's status must be Entire's")
			env, readErr := os.ReadFile(filepath.Join(dir, "entire.env"))
			require.NoError(t, readErr, "Entire must still run")
			require.Contains(t, string(env), PrePushStdinRefsEnv+"=0", "Entire is told the list could not be saved, unlike an old hook")
			after, afterErr := os.ReadFile(filepath.Join(dir, "after.stdin"))
			if entireExit == 0 {
				require.NoError(t, afterErr)
				require.Equal(t, refs, string(after), "the command after Entire must still get git's stdin")
			} else {
				require.ErrorIs(t, afterErr, os.ErrNotExist, "nothing may run after Entire fails")
			}
			leftovers, globErr := filepath.Glob(filepath.Join(dir, "entire-pre-push.*"))
			require.NoError(t, globErr)
			require.Empty(t, leftovers, "a failed copy must be removed")
		})
	}
}

func TestPrePushHookLine_PartlySavedListStopsPush(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("runs the generated POSIX sh script")
	}
	const refs = "refs/heads/main 1111111111111111111111111111111111111111 refs/heads/main 2222222222222222222222222222222222222222\n"
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "entire"),
		[]byte(fmt.Sprintf("#!/bin/sh\nenv > %q\n", filepath.Join(dir, "entire.env"))), 0o755))
	// A cat that reads git's stdin and then fails to write, as a nearly full
	// TMPDIR would.
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cat"), []byte("#!/bin/sh\n/bin/cat > /dev/null\nexit 1\n"), 0o755))
	script := "#!/bin/sh\n" + prePushHookLine(bareEntireHookCmd) + "\n/bin/cat > " + filepath.Join(dir, "after.stdin") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, prePushHook), []byte(script), 0o755))

	cmd := exec.CommandContext(t.Context(), "sh", filepath.Join(dir, prePushHook), "origin", "url")
	cmd.Stdin = strings.NewReader(refs)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+dir)
	err := cmd.Run()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "a push whose ref list was consumed but not saved must stop")
	require.Equal(t, 1, exitErr.ExitCode())
	require.Contains(t, stderr.String(), "could not save git's pre-push ref list")
	_, entireErr := os.Stat(filepath.Join(dir, "entire.env"))
	require.ErrorIs(t, entireErr, os.ErrNotExist, "Entire must not run")
	_, afterErr := os.Stat(filepath.Join(dir, "after.stdin"))
	require.ErrorIs(t, afterErr, os.ErrNotExist, "nothing may run after a lost ref list")
	leftovers, globErr := filepath.Glob(filepath.Join(dir, "entire-pre-push.*"))
	require.NoError(t, globErr)
	require.Empty(t, leftovers, "a failed copy must be removed")
}

func TestPrePushHookLine_ReplaysStdinAndPropagatesFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("runs the generated POSIX sh script")
	}

	const refs = "refs/heads/main 1111111111111111111111111111111111111111 refs/heads/main 2222222222222222222222222222222222222222\n"
	var installed string
	for _, spec := range buildHookSpecs(bareEntireHookCmd) {
		if spec.name == prePushHook {
			installed = spec.content
		}
	}
	require.NotEmpty(t, installed)

	for _, shape := range []struct {
		name   string
		script func(dir string) string
		after  func(dir string) string // where the command after Entire records its stdin
	}{
		{
			name:   "installed script chaining to a backed-up hook",
			script: func(string) string { return generateChainedContent(installed, prePushHook) },
			after:  func(dir string) string { return filepath.Join(dir, "chained.stdin") },
		},
		{
			name: "Husky script with the printed line followed by another command",
			script: func(dir string) string {
				return "#!/bin/sh\n" + extractCommandLine(installed) + "\ncat > " + filepath.Join(dir, "chained.stdin") + "\n"
			},
			after: func(dir string) string { return filepath.Join(dir, "chained.stdin") },
		},
	} {
		for _, tc := range []struct {
			name       string
			entireExit int
			wantAfter  bool
		}{
			{name: "entire succeeds", entireExit: 0, wantAfter: true},
			{name: "entire fails", entireExit: 3, wantAfter: false},
		} {
			t.Run(shape.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				binDir := filepath.Join(dir, "bin")
				require.NoError(t, os.MkdirAll(binDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(binDir, "entire"),
					[]byte(fmt.Sprintf("#!/bin/sh\ncat > %q\nexit %d\n", filepath.Join(dir, "entire.stdin"), tc.entireExit)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, prePushHook), []byte(shape.script(dir)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, prePushHook+backupSuffix),
					[]byte(fmt.Sprintf("#!/bin/sh\ncat > %q\n", filepath.Join(dir, "chained.stdin"))), 0o755))

				cmd := exec.CommandContext(t.Context(), "sh", filepath.Join(dir, prePushHook), "origin", "url")
				cmd.Stdin = strings.NewReader(refs)
				cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+dir)
				err := cmd.Run()
				exit := 0
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					exit = exitErr.ExitCode()
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tc.entireExit, exit, "the script's status must be Entire's")

				got, readErr := os.ReadFile(filepath.Join(dir, "entire.stdin"))
				require.NoError(t, readErr)
				require.Equal(t, refs, string(got), "entire must read git's ref list")
				after, afterErr := os.ReadFile(shape.after(dir))
				if tc.wantAfter {
					require.NoError(t, afterErr)
					require.Equal(t, refs, string(after), "the command after Entire must get the same ref list")
				} else {
					require.ErrorIs(t, afterErr, os.ErrNotExist, "nothing may run after Entire fails")
				}
				leftovers, globErr := filepath.Glob(filepath.Join(dir, "entire-pre-push.*"))
				require.NoError(t, globErr)
				require.Empty(t, leftovers, "the saved ref list must be removed")
			})
		}
	}
}

// oldPrePushHeader and oldPrePushChain are the text of the last pre-push hook
// Entire wrote before passing git's ref list, as the release generated it.
const (
	oldPrePushHeader = "#!/bin/sh\n# Entire CLI hooks\n# Pre-push hook: push session logs alongside user's push\n# $1 is the remote name (e.g., \"origin\")\n"
	oldPrePushChain  = `_entire_status=$?
if [ "$_entire_status" -ne 0 ]; then exit "$_entire_status"; fi
# Chain: run pre-existing hook
_entire_hook_dir="$(dirname "$0")"
if [ -z "${ENTIRE_CHAINING_PRE_PUSH:-}" ]; then
    ENTIRE_CHAINING_PRE_PUSH=1
    export ENTIRE_CHAINING_PRE_PUSH
    if [ -n "${PRE_COMMIT_RUNNING_LEGACY:-}" ] && grep -q '^# File generated by pre-commit: https://pre-commit.com' "$_entire_hook_dir/pre-push.pre-entire" 2>/dev/null; then
        if [ -x "$_entire_hook_dir/pre-push.legacy.pre-entire" ]; then
            "$_entire_hook_dir/pre-push.legacy.pre-entire" "$@"
        fi
    elif [ -x "$_entire_hook_dir/pre-push.pre-entire" ]; then
        "$_entire_hook_dir/pre-push.pre-entire" "$@"
    fi
fi
`
	oldPrePushBareLine = `if command -v entire >/dev/null 2>&1; then entire hooks git pre-push "$1"; else :; fi` + "\n"

	// The chain v0.4.3 through v0.11.4 wrote.
	oldPrePushSimpleChain = `# Chain: run pre-existing hook
_entire_hook_dir="$(dirname "$0")"
if [ -x "$_entire_hook_dir/pre-push.pre-entire" ]; then
    "$_entire_hook_dir/pre-push.pre-entire" "$@"
fi
`
	// The unguarded line v0.3.0 through v0.5.6 wrote, and the guarded one v0.6.x
	// wrote; both ignored Entire's exit status.
	oldPrePushUnguardedLine = `entire hooks git pre-push "$1" || true` + "\n"
	oldPrePushGuardedOrTrue = `if command -v entire >/dev/null 2>&1; then entire hooks git pre-push "$1" || true; else :; fi` + "\n"
)

// Entire's own pre-push hook from before it passed git's ref list is replaced,
// so it starts passing the list. Only the exact text Entire wrote counts:
// EnsureSetup rewrites an Outdated hook without a backup, so a hook with any
// change of the user's must stay Current.
func TestCheckGitHookState_PrePushBeforeRefList(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		content string
		want    GitHookState
	}{
		{name: "bare prefix", content: oldPrePushHeader + oldPrePushBareLine, want: GitHooksOutdated},
		{name: "absolute prefix", content: oldPrePushHeader +
			`if [ -x '/usr/local/bin/entire' ]; then '/usr/local/bin/entire' hooks git pre-push "$1"; else :; fi` + "\n", want: GitHooksOutdated},
		{name: "windows absolute prefix", content: oldPrePushHeader +
			`if [ -f 'C:\Tools\entire.exe' ]; then 'C:\Tools\entire.exe' hooks git pre-push "$1"; else :; fi` + "\n", want: GitHooksOutdated},
		{name: "chained to the user's hook", content: oldPrePushHeader + oldPrePushBareLine + oldPrePushChain, want: GitHooksOutdated},
		{name: "v0.11.4 chained to the user's hook", content: oldPrePushHeader + oldPrePushBareLine + oldPrePushSimpleChain, want: GitHooksOutdated},
		{name: "v0.11.4 absolute prefix chained", content: oldPrePushHeader +
			`if [ -x '/usr/local/bin/entire' ]; then '/usr/local/bin/entire' hooks git pre-push "$1"; else :; fi` + "\n" + oldPrePushSimpleChain, want: GitHooksOutdated},
		{name: "v0.6 line ignoring Entire's status", content: oldPrePushHeader + oldPrePushGuardedOrTrue, want: GitHooksOutdated},
		{name: "v0.6 line chained", content: oldPrePushHeader + oldPrePushGuardedOrTrue + oldPrePushSimpleChain, want: GitHooksOutdated},
		{name: "v0.6 windows absolute prefix", content: oldPrePushHeader +
			`if [ -f 'C:\Tools\entire.exe' ]; then 'C:\Tools\entire.exe' hooks git pre-push "$1" || true; else :; fi` + "\n", want: GitHooksOutdated},
		{name: "v0.5 unguarded line", content: oldPrePushHeader + oldPrePushUnguardedLine, want: GitHooksOutdated},
		{name: "v0.5 unguarded line chained", content: oldPrePushHeader + oldPrePushUnguardedLine + oldPrePushSimpleChain, want: GitHooksOutdated},
		{name: "v0.5 unguarded absolute prefix", content: oldPrePushHeader +
			`'/usr/local/bin/entire' hooks git pre-push "$1" || true` + "\n", want: GitHooksOutdated},
		{name: "a line the user added after the v0.11.4 chain", content: oldPrePushHeader + oldPrePushBareLine + oldPrePushSimpleChain + "echo done\n", want: GitHooksCurrent},
		{name: "an unguarded line without || true", content: oldPrePushHeader + `entire hooks git pre-push "$1"` + "\n", want: GitHooksCurrent},
		{name: "an unguarded unquoted absolute prefix", content: oldPrePushHeader +
			`/usr/local/bin/entire hooks git pre-push "$1" || true` + "\n", want: GitHooksCurrent},
		{name: "an unguarded line the user changed", content: oldPrePushHeader + `entire hooks git pre-push "$1" || echo failed` + "\n", want: GitHooksCurrent},
		{name: "a line the user added", content: oldPrePushHeader + oldPrePushBareLine + "git lfs pre-push \"$@\"\n", want: GitHooksCurrent},
		{name: "a line the user added after the chain", content: oldPrePushHeader + oldPrePushBareLine + oldPrePushChain + "echo done\n", want: GitHooksCurrent},
		{name: "an edited Entire line", content: oldPrePushHeader +
			`if command -v entire >/dev/null 2>&1; then timeout 30 entire hooks git pre-push "$1"; else :; fi` + "\n", want: GitHooksCurrent},
		{name: "a test for another binary", content: oldPrePushHeader +
			`if [ -x '/opt/other' ]; then '/usr/local/bin/entire' hooks git pre-push "$1"; else :; fi` + "\n", want: GitHooksCurrent},
		{name: "an unquoted absolute prefix", content: oldPrePushHeader +
			`if [ -x /usr/local/bin/entire ]; then /usr/local/bin/entire hooks git pre-push "$1"; else :; fi` + "\n", want: GitHooksCurrent},
		{name: "the current hook", content: findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content, want: GitHooksCurrent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeCurrentManagedHooks(t, dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, prePushHook), []byte(tc.content), 0o755))
			require.Equal(t, tc.want, gitHookStateInHooksDir(dir))
		})
	}
}

// brainPrePushWrapper is the pre-push hook entire-brain installs in front of the
// hook it finds, after moving that hook to pre-push.pre-entire-brain.
const brainPrePushWrapper = `#!/bin/sh
# entire-brain push hook
# Tells the local entire-brain plugin that a push is transferring this
# repo's commits, so it uploads its fact store (detached, best-effort).
if [ -x '/home/me/.local/share/entire/plugins/bin/entire-brain' ]; then
  '/home/me/.local/share/entire/plugins/bin/entire-brain' memory notify --event push </dev/null >/dev/null 2>&1 &
fi
# Chain: run the pre-existing hook with the original stdin and arguments;
# its exit code decides the push, exactly as before.
backup="$0.pre-entire-brain"
if [ -x "$backup" ]; then exec "$backup" "$@"; fi
`

// Brain's wrapper runs Entire's pre-push hook from pre-push.pre-entire-brain
// with git's stdin and arguments, so the set is as current as that copy is.
func TestCheckGitHookState_BrainPrePushWrapper(t *testing.T) {
	t.Parallel()
	current := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
	execCommentedOut := strings.Replace(brainPrePushWrapper, `if [ -x "$backup" ]`, `# if [ -x "$backup" ]`, 1)
	exitsFirst := strings.Replace(brainPrePushWrapper, `backup="$0`, "exit 0\n"+`backup="$0`, 1)
	exitsInCondition := strings.Replace(brainPrePushWrapper, `backup="$0`, `[ -n "$SKIP" ] && exit 0`+"\n"+`backup="$0`, 1)
	commandAfterChain := brainPrePushWrapper + "echo after\n"
	echoesExit := strings.Replace(brainPrePushWrapper, `backup="$0`, "echo exit\n"+`backup="$0`, 1)
	exitInPath := strings.ReplaceAll(brainPrePushWrapper, "/home/me/.local", "/home/my exit dir/.local")
	quoteInPath := strings.ReplaceAll(brainPrePushWrapper, "/home/me/.local", `/home/o'\''brien/.local`)
	chainInFalse := strings.Replace(strings.Replace(brainPrePushWrapper, `backup="$0`, "if false; then\n"+`backup="$0`, 1), `"$@"; fi`+"\n", `"$@"; fi`+"\nfi\n", 1)
	caseExit := strings.Replace(brainPrePushWrapper, `backup="$0`, `case "$1" in origin) exit 0;; esac`+"\n"+`backup="$0`, 1)
	secondBackup := strings.Replace(brainPrePushWrapper, `if [ -x "$backup" ]`, "backup=/dev/null\n"+`if [ -x "$backup" ]`, 1)
	otherPlugin := strings.Replace(brainPrePushWrapper, "'/home/me/.local/share/entire/plugins/bin/entire-brain' memory", "'/tmp/other' memory", 1)
	for _, tc := range []struct {
		name        string
		wrapper     string
		wrapperMode os.FileMode // 0 means 0o755
		moved       string      // "" leaves pre-push.pre-entire-brain absent
		movedMode   os.FileMode // 0 means 0o755
		notRoot     bool        // the case relies on the owner's bit, which root ignores
		want        GitHookState
	}{
		{name: "chains to Entire's current hook", wrapper: brainPrePushWrapper, moved: current, want: GitHooksCurrent},
		{name: "chains to Entire's hook from before the ref list", wrapper: brainPrePushWrapper, moved: oldPrePushHeader + oldPrePushBareLine, want: GitHooksOutdated},
		{name: "chains to a hook that is not Entire's", wrapper: brainPrePushWrapper, moved: "#!/bin/sh\necho lefthook\n", want: GitHooksAbsent},
		{name: "nothing to chain to", wrapper: brainPrePushWrapper, want: GitHooksAbsent},
		{name: "another hook beside Entire's moved copy", wrapper: "#!/bin/sh\necho lefthook\n", moved: current, want: GitHooksAbsent},
		{name: "chain exec commented out", wrapper: execCommentedOut, moved: current, want: GitHooksAbsent},
		// The chain only counts when the hook gets to it.
		{name: "wrapper exits before its chain", wrapper: exitsFirst, moved: current, want: GitHooksAbsent},
		{name: "wrapper may exit before its chain", wrapper: exitsInCondition, moved: current, want: GitHooksAbsent},
		// Only Brain's wrapper exactly, for any one plugin path, counts: any
		// edit, harmless or not, reads as another tool's hook, as on main.
		{name: "command after the chain", wrapper: commandAfterChain, moved: current, want: GitHooksAbsent},
		{name: "echo before the chain", wrapper: echoesExit, moved: current, want: GitHooksAbsent},
		{name: "chain inside a false condition", wrapper: chainInFalse, moved: current, want: GitHooksAbsent},
		{name: "case that exits before the chain", wrapper: caseExit, moved: current, want: GitHooksAbsent},
		{name: "second backup assignment", wrapper: secondBackup, moved: current, want: GitHooksAbsent},
		{name: "two different plugin paths", wrapper: otherPlugin, moved: current, want: GitHooksAbsent},
		{name: "exit in Brain's quoted path", wrapper: exitInPath, moved: current, want: GitHooksCurrent},
		{name: "quote in Brain's path", wrapper: quoteInPath, moved: current, want: GitHooksCurrent},
		{name: "moved copy not executable", wrapper: brainPrePushWrapper, moved: current, movedMode: 0o644, want: GitHooksAbsent},
		{name: "wrapper not executable", wrapper: brainPrePushWrapper, wrapperMode: 0o644, moved: current, want: GitHooksAbsent},
		// Only group and other may execute: git and Brain's [ -x ] check the
		// owner's bit for the owner, so neither runs the file.
		{name: "moved copy executable by group and other only", wrapper: brainPrePushWrapper, moved: current, movedMode: 0o655, notRoot: true, want: GitHooksAbsent},
		{name: "wrapper executable by group and other only", wrapper: brainPrePushWrapper, wrapperMode: 0o655, moved: current, notRoot: true, want: GitHooksAbsent},
		{name: "both executable by the owner only", wrapper: brainPrePushWrapper, wrapperMode: 0o700, moved: current, movedMode: 0o700, want: GitHooksCurrent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if (tc.movedMode != 0 || tc.wrapperMode != 0) && runtime.GOOS == goosWindows {
				t.Skip("Windows has no execute bit")
			}
			if tc.notRoot && os.Geteuid() == 0 {
				t.Skip("root may execute a file with any execute bit")
			}
			dir := t.TempDir()
			writeCurrentManagedHooks(t, dir)
			wrapperMode := tc.wrapperMode
			if wrapperMode == 0 {
				wrapperMode = 0o755
			}
			wrapperPath := filepath.Join(dir, prePushHook)
			require.NoError(t, os.WriteFile(wrapperPath, []byte(tc.wrapper), wrapperMode))
			require.NoError(t, os.Chmod(wrapperPath, wrapperMode))
			if tc.moved != "" {
				mode := tc.movedMode
				if mode == 0 {
					mode = 0o755
				}
				movedPath := filepath.Join(dir, prePushHook+".pre-entire-brain")
				require.NoError(t, os.WriteFile(movedPath, []byte(tc.moved), mode))
				require.NoError(t, os.Chmod(movedPath, mode)) // WriteFile's mode is masked by umask
			}
			require.Equal(t, tc.want, gitHookStateInHooksDir(dir))
		})
	}
}

// Behind Brain's wrapper, the copy Brain runs chains to pre-push.pre-entire. If
// that is another manager's wrapper running an older copy of Entire's hook that
// chains straight back to pre-push.pre-entire, the older copy is rewritten to
// the hook that never chains, as on the usual install path, or pushes recurse.
func TestInstallGitHooks_BrainPrePushWrapperRefreshesOtherMovedCopies(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)
	ctx := context.Background()
	_, err := InstallGitHook(ctx, true, false)
	require.NoError(t, err)
	prePush := filepath.Join(hooksDir, prePushHook)
	require.NoError(t, os.Rename(prePush, prePush+".pre-entire-brain"))
	require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))
	managerWrapper := "#!/bin/sh\n\"$(dirname \"$0\")/pre-push.old\" \"$@\"\n"
	require.NoError(t, os.WriteFile(prePush+GitHookBackupSuffix, []byte(managerWrapper), 0o755))
	require.NoError(t, os.WriteFile(prePush+".old", []byte(oldPrePushHeader+oldPrePushUnguardedLine+oldPrePushSimpleChain), 0o755))

	_, err = InstallGitHook(ctx, true, false)
	require.NoError(t, err)

	read := func(name string) string {
		t.Helper()
		data, readErr := os.ReadFile(filepath.Join(hooksDir, name))
		require.NoError(t, readErr)
		return string(data)
	}
	current := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
	require.Equal(t, brainPrePushWrapper, read(prePushHook), "Brain's wrapper stays in place")
	require.Equal(t, generateChainedContent(current, prePushHook), read(prePushHook+".pre-entire-brain"))
	require.Equal(t, managerWrapper, read(prePushHook+GitHookBackupSuffix))
	require.Equal(t, current, read(prePushHook+".old"), "the older copy no longer chains back")
}

// Only a file directly in the hooks directory is judged: a name that is not
// one path element never reads as runnable, on any platform.
func TestIsRunnableHookFile_OnlyAFileDirectlyInRoot(t *testing.T) {
	t.Parallel()
	hooks := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hooks, prePushHook), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(hooks, prePushHook), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(hooks, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "sub", prePushHook), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(hooks, "sub", prePushHook), 0o755))
	root, err := os.OpenRoot(hooks)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	require.True(t, isRunnableHookFile(root, prePushHook))
	for _, name := range []string{"", ".", "..", "sub/" + prePushHook, `sub\` + prePushHook} {
		require.False(t, isRunnableHookFile(root, name), "%q", name)
	}
}

// Brain only wraps pre-push, so its wrapper in another hook's place is foreign.
func TestCheckGitHookState_BrainWrapperOnlyCountsForPrePush(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeCurrentManagedHooks(t, dir)
	moved := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), "post-commit").content
	require.NoError(t, os.WriteFile(filepath.Join(dir, "post-commit"), []byte(brainPrePushWrapper), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "post-commit.pre-entire-brain"), []byte(moved), 0o755))
	require.Equal(t, GitHooksAbsent, gitHookStateInHooksDir(dir))
}

// An agent turn (ReinstallGitHooks) or `entire enable` (InstallGitHook) over
// Brain's layout brings Entire's moved copy up to date and leaves Brain's
// wrapper where it is. Backing the wrapper up to pre-push.pre-entire would
// orphan the copy, since Brain's chain is relative to $0. When Entire had
// backed up the user's own pre-push hook before Brain arrived, the copy keeps
// chaining to it.
func TestInstallGitHooks_KeepsBrainPrePushWrapper(t *testing.T) {
	const userHook = "#!/bin/sh\necho user pre-push\n"
	for _, install := range []struct {
		name string
		run  func(context.Context) error
	}{
		{name: "agent turn reinstall", run: func(ctx context.Context) error { _, err := ReinstallGitHooks(ctx); return err }},
		{name: "enable", run: func(ctx context.Context) error { _, err := InstallGitHook(ctx, true, false); return err }},
	} {
		for _, withUserHook := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/user hook %v", install.name, withUserHook), func(t *testing.T) {
				_, hooksDir := initHooksTestRepo(t)
				ctx := context.Background()
				prePush := filepath.Join(hooksDir, prePushHook)
				userBackup := prePush + GitHookBackupSuffix
				if withUserHook {
					require.NoError(t, os.WriteFile(prePush, []byte(userHook), 0o755))
				}
				_, err := InstallGitHook(ctx, true, false)
				require.NoError(t, err)
				movedPath := prePush + ".pre-entire-brain"
				require.NoError(t, os.Remove(prePush))
				require.NoError(t, os.WriteFile(movedPath, []byte(oldPrePushHeader+oldPrePushBareLine), 0o755))
				require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))
				require.Equal(t, GitHooksOutdated, gitHookStateInHooksDir(hooksDir))

				require.NoError(t, install.run(ctx))

				data, err := os.ReadFile(prePush)
				require.NoError(t, err)
				require.Equal(t, brainPrePushWrapper, string(data), "Brain's wrapper stays in place")
				want := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
				if withUserHook {
					want = generateChainedContent(want, prePushHook)
					data, err = os.ReadFile(userBackup)
					require.NoError(t, err)
					require.Equal(t, userHook, string(data), "the user's hook stays where Entire's chain runs it")
				} else {
					require.NoFileExists(t, userBackup)
				}
				data, err = os.ReadFile(movedPath)
				require.NoError(t, err)
				require.Equal(t, want, string(data), "the copy Brain runs is brought up to date")
				require.Equal(t, GitHooksCurrent, gitHookStateInHooksDir(hooksDir))
			})
		}
	}
}

// A line the user added to the copy Brain runs is not drift, as on the usual
// path (TestCheckGitHookState_UserAdditionsAreNotDrift): the set reads Current,
// and neither an agent turn nor `entire enable` rewrites the copy and drops the
// line. `entire enable` still brings Entire's own line in it up to date, so an
// old one that ignores Entire's exit status does not survive it. A copy that is
// exactly a hook Entire writes is still brought up to date: one from before the
// ref list, one Entire's own line runs from a working tree, or today's hook for
// another prefix or without the chain to the user's hook.
func TestInstallGitHooks_BrainCopyKeepsUserAdditions(t *testing.T) {
	const userHook = "#!/bin/sh\necho user pre-push\n"
	const userLine = "echo custom >> /tmp/custom.log\n"
	current := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
	chained := generateChainedContent(current, prePushHook)
	absolute := findHookSpec(t, buildHookSpecs(`'/opt/old/entire'`), prePushHook).content
	workingTree := strings.Replace(current, bareEntireHookCmd+" hooks git", "go run ./cmd/entire hooks git", 1)
	currentLine := prePushHookLine(bareEntireHookCmd) + "\n"
	type install struct {
		name string
		run  func(context.Context) error
	}
	turn := install{name: "agent turn reinstall", run: func(ctx context.Context) error { _, err := ReinstallGitHooks(ctx); return err }}
	enable := install{name: "enable", run: func(ctx context.Context) error { _, err := InstallGitHook(ctx, true, false); return err }}
	for _, tc := range []struct {
		name       string
		installs   []install
		userBackup bool   // Entire backed up the user's pre-push hook before Brain arrived
		moved      string // the copy Brain runs
		state      GitHookState
		want       string // "" means moved is left as it is
		enableWant string // what `entire enable` leaves when it differs from want
	}{
		{name: "current hook with a user line", installs: []install{turn, enable}, moved: current + userLine, state: GitHooksCurrent},
		{name: "chained current hook with a user line", installs: []install{turn, enable}, userBackup: true, moved: chained + userLine, state: GitHooksCurrent},
		{name: "hook before the ref list with a user line", installs: []install{turn, enable}, moved: oldPrePushHeader + oldPrePushBareLine + userLine, state: GitHooksCurrent,
			enableWant: oldPrePushHeader + currentLine + userLine},
		{name: "hook ignoring Entire's exit status with a user line", installs: []install{turn, enable}, moved: oldPrePushHeader + oldPrePushUnguardedLine + userLine, state: GitHooksCurrent,
			enableWant: oldPrePushHeader + currentLine + userLine},
		{name: "current hook for another prefix with a user line", installs: []install{turn, enable}, moved: absolute + userLine, state: GitHooksCurrent,
			enableWant: current + userLine},
		{name: "current hook missing the chain, with a user line", installs: []install{enable}, userBackup: true, moved: current + userLine, state: GitHooksCurrent},
		{name: "hook before the ref list", installs: []install{turn, enable}, moved: oldPrePushHeader + oldPrePushBareLine, state: GitHooksOutdated, want: current},
		{name: "hook run from a working tree", installs: []install{turn, enable}, moved: workingTree, state: GitHooksOutdated, want: current},
		{name: "current hook for another prefix", installs: []install{enable}, moved: absolute, state: GitHooksCurrent, want: current},
		{name: "current hook missing the chain", installs: []install{enable}, userBackup: true, moved: current, state: GitHooksCurrent, want: chained},
	} {
		for _, in := range tc.installs {
			t.Run(tc.name+"/"+in.name, func(t *testing.T) {
				_, hooksDir := initHooksTestRepo(t)
				ctx := context.Background()
				prePush := filepath.Join(hooksDir, prePushHook)
				if tc.userBackup {
					require.NoError(t, os.WriteFile(prePush, []byte(userHook), 0o755))
				}
				_, err := InstallGitHook(ctx, true, false)
				require.NoError(t, err)
				movedPath := prePush + ".pre-entire-brain"
				require.NoError(t, os.Remove(prePush))
				require.NoError(t, os.WriteFile(movedPath, []byte(tc.moved), 0o755))
				require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))
				require.Equal(t, tc.state, gitHookStateInHooksDir(hooksDir))

				require.NoError(t, in.run(ctx))

				data, err := os.ReadFile(prePush)
				require.NoError(t, err)
				require.Equal(t, brainPrePushWrapper, string(data), "Brain's wrapper stays in place")
				want := tc.want
				if in.name == enable.name && tc.enableWant != "" {
					want = tc.enableWant
				}
				if want == "" {
					want = tc.moved
				}
				data, err = os.ReadFile(movedPath)
				require.NoError(t, err)
				require.Equal(t, want, string(data))
				require.Equal(t, GitHooksCurrent, gitHookStateInHooksDir(hooksDir))
			})
		}
	}
}

// Updating Entire's line in a copy the user added lines to keeps the copy's
// mode, so a private (0700) copy doesn't become readable by everyone.
func TestInstallGitHooks_BrainCopyWithUserLineKeepsItsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permission bits on Windows")
	}
	const userLine = "echo custom >> /tmp/custom.log\n"
	currentLine := prePushHookLine(bareEntireHookCmd) + "\n"
	for _, mode := range []os.FileMode{0o700, 0o750, 0o755} {
		t.Run(mode.String(), func(t *testing.T) {
			_, hooksDir := initHooksTestRepo(t)
			ctx := context.Background()
			_, err := InstallGitHook(ctx, true, false)
			require.NoError(t, err)
			prePush := filepath.Join(hooksDir, prePushHook)
			movedPath := prePush + ".pre-entire-brain"
			require.NoError(t, os.Remove(prePush))
			require.NoError(t, os.WriteFile(movedPath, []byte(oldPrePushHeader+oldPrePushUnguardedLine+userLine), 0o600))
			require.NoError(t, os.Chmod(movedPath, mode))
			require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))

			_, err = InstallGitHook(ctx, true, false)
			require.NoError(t, err)

			data, err := os.ReadFile(movedPath)
			require.NoError(t, err)
			require.Equal(t, oldPrePushHeader+currentLine+userLine, string(data))
			info, err := os.Stat(movedPath)
			require.NoError(t, err)
			require.Equal(t, mode, info.Mode().Perm())
		})
	}
}

// `entire configure --absolute-git-hook-path` over Brain's layout puts the
// absolute path in the copy Brain runs even when the user added lines to it, so
// a GUI client without entire on PATH still runs Entire's pre-push handler.
func TestInstallGitHooks_BrainCopyWithUserLineGetsTheAbsolutePath(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)
	ctx := context.Background()
	_, err := InstallGitHook(ctx, true, false)
	require.NoError(t, err)
	prePush := filepath.Join(hooksDir, prePushHook)
	const userLine = "echo custom >> /tmp/custom.log\n"
	current := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
	require.NoError(t, os.WriteFile(prePush+".pre-entire-brain", []byte(current+userLine), 0o755))
	require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))

	_, err = InstallGitHook(ctx, true, true)
	require.NoError(t, err)

	prefix, err := hookCmdPrefix(true)
	require.NoError(t, err)
	require.NotEqual(t, bareEntireHookCmd, prefix)
	data, err := os.ReadFile(prePush + ".pre-entire-brain")
	require.NoError(t, err)
	require.Equal(t, findHookSpec(t, buildHookSpecs(prefix), prePushHook).content+userLine, string(data))
	data, err = os.ReadFile(prePush)
	require.NoError(t, err)
	require.Equal(t, brainPrePushWrapper, string(data), "Brain's wrapper stays in place")
}

// When the user's copy has no single line that runs Entire, which line is
// Entire's is a guess: `entire enable` leaves the copy as it is and says the
// hook in it was not updated, rather than reporting success silently.
func TestInstallGitHooks_BrainCopyWithoutOneEntireLineIsReported(t *testing.T) {
	const userLine = "echo custom >> /tmp/custom.log\n"
	for name, moved := range map[string]string{
		"two lines that run Entire": oldPrePushHeader + oldPrePushUnguardedLine + "if [ -n \"$CI\" ]; then entire hooks git pre-push \"$1\" || true; fi\n",
		// Replacing the line would drop the user's condition around it.
		"Entire's line inside the user's condition": oldPrePushHeader + "if [ -n \"$CI\" ]; then entire hooks git pre-push \"$1\"; fi\n" + userLine,
		// A comment runs nothing; turning it back into Entire's line is the user's call.
		"Entire's line commented out": oldPrePushHeader + "# " + oldPrePushUnguardedLine + userLine,
		// Replacing only the second line would leave `entire \` in front of it.
		"Entire's line continued from the line before": oldPrePushHeader + "entire \\\n  hooks git pre-push \"$1\" || true\n" + userLine,
		"Entire's line continued onto the next":        oldPrePushHeader + "entire hooks git pre-push \"$1\" || true \\\n  --quiet\n" + userLine,
	} {
		t.Run(name, func(t *testing.T) {
			_, hooksDir := initHooksTestRepo(t)
			ctx := context.Background()
			_, err := InstallGitHook(ctx, true, false)
			require.NoError(t, err)
			prePush := filepath.Join(hooksDir, prePushHook)
			require.NoError(t, os.WriteFile(prePush+".pre-entire-brain", []byte(moved), 0o755))
			require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))
			var stderr bytes.Buffer
			oldWriter := stderrWriter
			stderrWriter = &stderr
			t.Cleanup(func() { stderrWriter = oldWriter })

			_, err = InstallGitHook(ctx, true, false)
			require.NoError(t, err)

			data, err := os.ReadFile(prePush + ".pre-entire-brain")
			require.NoError(t, err)
			require.Equal(t, moved, string(data))
			require.Contains(t, stderr.String(), "pre-push.pre-entire-brain has changes of your own")
			require.Contains(t, stderr.String(), "was not updated")
		})
	}
}

// A copy Brain runs that another tool replaced after install read it is left
// as it is, as on the hook path (TestInstallHooks_HookReplacedDuringInstallIsKept).
// Not parallel: it swaps the package-level afterHookBackup.
func TestInstallGitHooks_BrainCopyReplacedDuringInstallIsKept(t *testing.T) { //nolint:paralleltest // sets afterHookBackup
	current := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
	for name, moved := range map[string]string{
		"stale copy":          oldPrePushHeader + oldPrePushBareLine,
		"copy with user line": oldPrePushHeader + oldPrePushUnguardedLine + "echo custom >> /tmp/custom.log\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, hooksDir := initHooksTestRepo(t)
			ctx := context.Background()
			_, err := InstallGitHook(ctx, true, false)
			require.NoError(t, err)
			prePush := filepath.Join(hooksDir, prePushHook)
			brainCopy := prePush + ".pre-entire-brain"
			require.NoError(t, os.WriteFile(brainCopy, []byte(moved), 0o755))
			require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))
			const replacement = "#!/bin/sh\necho another tool\n"
			afterHookBackup = func(name string) {
				if name != prePushHook+".pre-entire-brain" {
					return
				}
				require.NoError(t, os.WriteFile(brainCopy+".new", []byte(replacement), 0o755))
				require.NoError(t, os.Rename(brainCopy+".new", brainCopy))
			}
			t.Cleanup(func() { afterHookBackup = func(string) {} })

			_, err = InstallGitHook(ctx, true, false)
			require.ErrorIs(t, err, errHookChangedDuringInstall)

			data, err := os.ReadFile(brainCopy)
			require.NoError(t, err)
			require.Equal(t, replacement, string(data))
			require.NotEqual(t, current, string(data))
		})
	}
}

// Keeping the user's lines in the copy Brain runs does not skip the refresh of
// the other moved copies: an older one behind a manager's wrapper in
// pre-push.pre-entire would still chain back to it forever.
func TestInstallGitHooks_BrainCopyWithUserLineStillRefreshesOtherMovedCopies(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)
	ctx := context.Background()
	_, err := InstallGitHook(ctx, true, false)
	require.NoError(t, err)
	prePush := filepath.Join(hooksDir, prePushHook)
	current := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
	edited := generateChainedContent(current, prePushHook) + "echo custom >> /tmp/custom.log\n"
	require.NoError(t, os.WriteFile(prePush+".pre-entire-brain", []byte(edited), 0o755))
	require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))
	managerWrapper := "#!/bin/sh\n\"$(dirname \"$0\")/pre-push.old\" \"$@\"\n"
	require.NoError(t, os.WriteFile(prePush+GitHookBackupSuffix, []byte(managerWrapper), 0o755))
	require.NoError(t, os.WriteFile(prePush+".old", []byte(oldPrePushHeader+oldPrePushUnguardedLine+oldPrePushSimpleChain), 0o755))

	_, err = InstallGitHook(ctx, true, false)
	require.NoError(t, err)

	read := func(name string) string {
		t.Helper()
		data, readErr := os.ReadFile(filepath.Join(hooksDir, name))
		require.NoError(t, readErr)
		return string(data)
	}
	require.Equal(t, brainPrePushWrapper, read(prePushHook))
	require.Equal(t, edited, read(prePushHook+".pre-entire-brain"), "the user's line stays")
	require.Equal(t, current, read(prePushHook+".old"), "the older copy no longer chains back")
}

// The automatic path (EnsureSetup, ReinstallGitHooks) only rewrites hooks
// that are not current. Behind Brain's wrapper, an older moved copy of
// Entire's hook that a manager's wrapper in pre-push.pre-entire runs makes the
// set read Outdated, even when the copy Brain runs is current or holds the
// user's lines, so that path refreshes the older copy too.
func TestReinstallGitHooks_BrainPrePushWrapperRefreshesOtherMovedCopies(t *testing.T) {
	current := findHookSpec(t, buildHookSpecs(bareEntireHookCmd), prePushHook).content
	for _, brainCopy := range []string{
		generateChainedContent(current, prePushHook),
		generateChainedContent(current, prePushHook) + "echo custom >> /tmp/custom.log\n",
	} {
		_, hooksDir := initHooksTestRepo(t)
		ctx := context.Background()
		_, err := InstallGitHook(ctx, true, false)
		require.NoError(t, err)
		prePush := filepath.Join(hooksDir, prePushHook)
		require.NoError(t, os.WriteFile(prePush+".pre-entire-brain", []byte(brainCopy), 0o755))
		require.NoError(t, os.WriteFile(prePush, []byte(brainPrePushWrapper), 0o755))
		managerWrapper := "#!/bin/sh\n\"$(dirname \"$0\")/pre-push.old\" \"$@\"\n"
		require.NoError(t, os.WriteFile(prePush+GitHookBackupSuffix, []byte(managerWrapper), 0o755))
		require.NoError(t, os.WriteFile(prePush+".old", []byte(oldPrePushHeader+oldPrePushUnguardedLine+oldPrePushSimpleChain), 0o755))
		require.Equal(t, GitHooksOutdated, gitHookStateInHooksDir(hooksDir))

		_, err = ReinstallGitHooks(ctx)
		require.NoError(t, err)

		read := func(name string) string {
			t.Helper()
			data, readErr := os.ReadFile(filepath.Join(hooksDir, name))
			require.NoError(t, readErr)
			return string(data)
		}
		require.Equal(t, brainPrePushWrapper, read(prePushHook), "Brain's wrapper stays in place")
		require.Equal(t, brainCopy, read(prePushHook+".pre-entire-brain"), "the copy Brain runs stays as it was")
		require.Equal(t, managerWrapper, read(prePushHook+GitHookBackupSuffix))
		require.Equal(t, current, read(prePushHook+".old"), "the older copy no longer chains back")
		require.Equal(t, GitHooksCurrent, gitHookStateInHooksDir(hooksDir))
	}
}

func TestGenerateChainedContent_PostRewritePreservesStdinForBackup(t *testing.T) {
	t.Parallel()

	base := "#!/bin/sh\n# Entire CLI hooks\n# Post-rewrite hook: remap session linkage after amend/rebase rewrites\nentire hooks git post-rewrite \"$1\" 2>/dev/null || true\n"
	result := generateChainedContent(base, "post-rewrite")

	if !strings.Contains(result, `_entire_stdin="$(mktemp "${TMPDIR:-/tmp}/entire-post-rewrite.XXXXXX")"`) {
		t.Fatalf("post-rewrite chained content should create temp stdin copy, got:\n%s", result)
	}
	if !strings.Contains(result, `cat > "$_entire_stdin"`) {
		t.Fatalf("post-rewrite chained content should capture stdin once, got:\n%s", result)
	}
	if !strings.Contains(result, `entire hooks git post-rewrite "$1" < "$_entire_stdin" 2>/dev/null || true`) {
		t.Fatalf("post-rewrite chained content should replay stdin into Entire handler, got:\n%s", result)
	}
	if !strings.Contains(result, `"$_entire_hook_dir/post-rewrite`+backupSuffix+`" "$@" < "$_entire_stdin"`) {
		t.Fatalf("post-rewrite chained content should replay stdin into backup hook, got:\n%s", result)
	}
}

func TestInstallGitHook_InstallRemoveReinstall(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// Create a custom hook
	customContent := "#!/bin/sh\necho 'user hook'\n"
	hookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	if err := os.WriteFile(hookPath, []byte(customContent), 0o755); err != nil {
		t.Fatalf("failed to create custom hook: %v", err)
	}

	// Install: should back up and chain
	count, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("first install error: %v", err)
	}
	if count == 0 {
		t.Error("first install should install hooks")
	}
	backupPath := hookPath + backupSuffix
	if !fileExists(backupPath) {
		t.Fatal("backup should exist after install")
	}

	// Remove: should restore backup
	_, err = RemoveGitHook(context.Background())
	if err != nil {
		t.Fatalf("remove error: %v", err)
	}
	data, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal("hook should be restored after remove")
	}
	if string(data) != customContent {
		t.Errorf("restored hook = %q, want %q", string(data), customContent)
	}
	if fileExists(backupPath) {
		t.Error("backup should not exist after remove")
	}

	// Reinstall: should back up again and chain
	count, err = InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("reinstall error: %v", err)
	}
	if count == 0 {
		t.Error("reinstall should install hooks")
	}
	if !fileExists(backupPath) {
		t.Fatal("backup should exist after reinstall")
	}
	data, err = os.ReadFile(hookPath)
	if err != nil {
		t.Fatal("hook should exist after reinstall")
	}
	if !strings.Contains(string(data), entireHookMarker) {
		t.Error("reinstalled hook should contain Entire marker")
	}
	if !strings.Contains(string(data), chainComment) {
		t.Error("reinstalled hook should contain chain call")
	}
}

func TestRemoveGitHook_DoesNotOverwriteReplacedHook(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	// User has custom hook A
	hookPath := filepath.Join(hooksDir, "prepare-commit-msg")
	hookAContent := "#!/bin/sh\necho 'hook A'\n"
	if err := os.WriteFile(hookPath, []byte(hookAContent), 0o755); err != nil {
		t.Fatalf("failed to create hook A: %v", err)
	}

	// entire enable: backs up A, installs our hook with chain
	_, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	// User replaces our hook with their own hook B
	hookBContent := "#!/bin/sh\necho 'hook B'\n"
	if err := os.WriteFile(hookPath, []byte(hookBContent), 0o755); err != nil {
		t.Fatalf("failed to create hook B: %v", err)
	}

	// entire disable: should NOT overwrite hook B with backup A
	stderr := captureStderrWriter(t)
	res, err := RemoveGitHookDetailed(context.Background())
	if err != nil {
		t.Fatalf("RemoveGitHookDetailed() error = %v", err)
	}
	if len(res.Restored) != 0 {
		t.Errorf("Restored = %v, want none: hook B blocks the restore", res.Restored)
	}
	if want := "prepare-commit-msg was modified since install; backup prepare-commit-msg" + backupSuffix + " left in place"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
	}

	// Hook B should still be in place
	data, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal("hook should still exist")
	}
	if string(data) != hookBContent {
		t.Errorf("hook content = %q, want hook B %q (should not be overwritten by backup)", string(data), hookBContent)
	}

	// Backup should still exist (not consumed)
	backupPath := hookPath + backupSuffix
	if !fileExists(backupPath) {
		t.Error("backup should be left in place when hook was modified")
	}
}

func TestRemoveGitHook_PermissionDenied(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("Test cannot run as root (permission checks are bypassed)")
	}

	tmpDir, _ := initHooksTestRepo(t)

	// Install hooks first
	_, err := InstallGitHook(context.Background(), true, false)
	if err != nil {
		t.Fatalf("InstallGitHook() error = %v", err)
	}

	// Remove write permissions from hooks directory to cause permission error
	hooksDir := filepath.Join(tmpDir, ".git", "hooks")
	if err := os.Chmod(hooksDir, 0o555); err != nil {
		t.Fatalf("failed to change hooks dir permissions: %v", err)
	}
	// Restore permissions on cleanup
	t.Cleanup(func() {
		_ = os.Chmod(hooksDir, 0o755) //nolint:errcheck // Cleanup, best-effort
	})

	// Remove hooks should now fail with permission error
	removed, err := RemoveGitHook(context.Background())
	if err == nil {
		t.Fatal("RemoveGitHook(context.Background()) should return error when hooks cannot be deleted")
	}
	if removed != 0 {
		t.Errorf("RemoveGitHook(context.Background()) removed %d hooks, expected 0 when all fail", removed)
	}
	if !strings.Contains(err.Error(), "failed to remove hooks") {
		t.Errorf("error should mention 'failed to remove hooks', got: %v", err)
	}
}

// TestResolveHookExePath covers the absolute-git-hook-path symlink resolution,
// including the Windows fallback for NTFS junctions that EvalSymlinks cannot
// resolve (e.g. Scoop's `…\current\` junction — issue #1424). GOOS and the
// symlink resolver are injected so every branch runs on any host.
func TestResolveHookExePath(t *testing.T) {
	t.Parallel()

	const exe = `C:\Users\admin\scoop\apps\cli\current\entire.exe`
	// Stand-in for the Windows junction error ("The system cannot find the path
	// specified") that filepath.EvalSymlinks returns on Scoop's `current\`.
	junctionErr := errors.New("cannot find the path specified")

	t.Run("resolves normally when EvalSymlinks succeeds", func(t *testing.T) {
		t.Parallel()
		got, err := resolveHookExePath("/tmp/linkto", func(string) (string, error) {
			return "/opt/entire/entire", nil
		}, "linux")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "/opt/entire/entire" {
			t.Errorf("got %q, want resolved target", got)
		}
	})

	t.Run("windows falls back to unresolved path on EvalSymlinks failure", func(t *testing.T) {
		t.Parallel()
		got, err := resolveHookExePath(exe, func(string) (string, error) {
			return "", junctionErr
		}, goosWindows)
		if err != nil {
			t.Fatalf("windows should fall back, got error: %v", err)
		}
		if got != exe {
			t.Errorf("got %q, want unresolved exe %q", got, exe)
		}
	})

	t.Run("non-windows surfaces EvalSymlinks failure", func(t *testing.T) {
		t.Parallel()
		_, err := resolveHookExePath("/usr/local/bin/entire", func(string) (string, error) {
			return "", junctionErr
		}, "linux")
		if err == nil {
			t.Fatal("expected error on non-windows EvalSymlinks failure")
		}
		if !strings.Contains(err.Error(), "failed to resolve symlinks") {
			t.Errorf("error should mention symlink resolution, got: %v", err)
		}
	})
}

// A symlinked hook belongs to the user or another tool — Entire never installs
// one — so it is treated as a foreign hook: backed up and chained to, not read
// through and not overwritten in place. The link itself becomes the backup, so
// whatever it pointed at is untouched and still runs.
func TestInstallGitHook_SymlinkedHookIsBackedUpNotFollowed(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)
	require.NoError(t, os.MkdirAll(hooksDir, 0o750))

	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "shared-pre-push")
	const targetContent = "#!/bin/sh\necho shared\n"
	require.NoError(t, os.WriteFile(target, []byte(targetContent), 0o700))

	hookPath := filepath.Join(hooksDir, "pre-push")
	if err := os.Symlink(target, hookPath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	_, err := InstallGitHook(context.Background(), true, false)
	require.NoError(t, err)

	after, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, targetContent, string(after), "the link's target must not be written through")

	backupInfo, err := os.Lstat(hookPath + backupSuffix)
	require.NoError(t, err, "the link must be preserved as the backup")
	assert.NotZero(t, backupInfo.Mode()&os.ModeSymlink, "the backup should still be the link itself")

	installed, err := os.Lstat(hookPath)
	require.NoError(t, err)
	assert.Zero(t, installed.Mode()&os.ModeSymlink, "the installed hook must be a real file")

	content, err := os.ReadFile(hookPath)
	require.NoError(t, err)
	assert.Contains(t, string(content), entireHookMarker)
	assert.Contains(t, string(content), "pre-push"+backupSuffix, "the chain call should invoke the preserved link")
}

// The hooks directory is git's answer to core.hooksPath, and Entire will not
// write its hooks through a link to somewhere it cannot verify. The error has to
// name the setting, because nothing else in the message would tell the user
// where the path came from.
func TestInstallGitHook_SymlinkedHooksDirIsRefused(t *testing.T) {
	tmpDir, _ := initHooksTestRepo(t)

	realHooks := filepath.Join(tmpDir, "real-hooks")
	require.NoError(t, os.MkdirAll(realHooks, 0o750))
	link := filepath.Join(tmpDir, "linked-hooks")
	if err := os.Symlink(realHooks, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	testutil.RunGit(t, tmpDir, "config", "core.hooksPath", link)
	ClearHooksDirCache()
	t.Cleanup(ClearHooksDirCache)

	_, err := InstallGitHook(context.Background(), true, false)
	require.Error(t, err)
	require.ErrorIs(t, err, osroot.ErrSymlinkedPath)
	assert.Contains(t, err.Error(), "core.hooksPath", "the remedy must name the setting that produced the path")

	entries, readErr := os.ReadDir(realHooks)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "nothing should have been written through the link")
}

// Absent rather than Current: a symlinked hook is not one we wrote, so reporting
// it as installed would leave it in place forever. Absent is what sends
// EnsureSetup to InstallGitHook, which backs it up and chains to it.
func TestCheckGitHookState_SymlinkedHookIsNotOurs(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	_, err := InstallGitHook(context.Background(), true, false)
	require.NoError(t, err)
	require.Equal(t, GitHooksCurrent, CheckGitHookState(context.Background()))

	hookPath := filepath.Join(hooksDir, "post-commit")
	ours, err := os.ReadFile(hookPath)
	require.NoError(t, err)
	elsewhere := filepath.Join(t.TempDir(), "post-commit")
	require.NoError(t, os.WriteFile(elsewhere, ours, 0o700))
	require.NoError(t, os.Remove(hookPath))
	if err := os.Symlink(elsewhere, hookPath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	assert.Equal(t, GitHooksAbsent, CheckGitHookState(context.Background()),
		"a link to a file carrying our marker is still not a hook we installed")
}

// Removal must not follow a link either: the hook at that path is not ours, so
// it stays, and it blocks a backup from being restored over it.
func TestRemoveGitHook_LeavesSymlinkedForeignHook(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)

	_, err := InstallGitHook(context.Background(), true, false)
	require.NoError(t, err)

	hookPath := filepath.Join(hooksDir, "post-commit")
	require.NoError(t, os.Remove(hookPath))
	elsewhere := filepath.Join(t.TempDir(), "post-commit")
	require.NoError(t, os.WriteFile(elsewhere, []byte("#!/bin/sh\n"), 0o700))
	if err := os.Symlink(elsewhere, hookPath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	_, err = RemoveGitHook(context.Background())
	require.NoError(t, err)

	info, err := os.Lstat(hookPath)
	require.NoError(t, err, "a foreign hook must survive removal")
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
}

// The refusal is install-only. It used to be shared with removal and detection,
// which left a repo with a symlinked hooks directory unable to uninstall (there
// is no other uninstall path) and failing EnsureSetup on every agent turn,
// because detection reported the hooks absent and sent it back to the install
// that had just refused.
func TestRemoveGitHook_FinishesThroughASymlinkedHooksDir(t *testing.T) {
	repoDir, _ := initHooksTestRepo(t)

	_, err := InstallGitHook(context.Background(), true, false)
	require.NoError(t, err)
	require.Equal(t, GitHooksCurrent, CheckGitHookState(context.Background()))

	realHooks := filepath.Join(repoDir, ".git", "hooks")
	link := filepath.Join(repoDir, "linked-hooks")
	if err := os.Symlink(realHooks, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	testutil.RunGit(t, repoDir, "config", "--local", "core.hooksPath", link)
	ClearHooksDirCache()

	assert.Equal(t, GitHooksCurrent, CheckGitHookState(context.Background()),
		"detection must see through the link, or EnsureSetup reinstalls into the refusal on every turn")

	removed, err := RemoveGitHook(context.Background())
	require.NoError(t, err, "uninstall must be able to finish; there is no other way out")
	assert.Positive(t, removed)
	for _, hook := range ManagedGitHookNames() {
		assert.NoFileExists(t, filepath.Join(realHooks, hook))
	}
}

// A hook Entire cannot read is a hook Entire must not replace. The write is an
// atomic rename, which needs no permission on the target at all, so classifying
// an unreadable hook as "not foreign" destroyed it with no backup and no
// warning. The in-place write this replaced failed loudly with EACCES.
func TestInstallGitHook_RefusesToReplaceAnUnreadableHook(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits this test removes")
	}
	if runtime.GOOS == goosWindows {
		t.Skip("unix permission bits")
	}
	_, hooksDir := initHooksTestRepo(t)

	const precious = "#!/bin/sh\n# someone else's pre-push\n"
	hookPath := filepath.Join(hooksDir, "pre-push")
	require.NoError(t, os.MkdirAll(hooksDir, 0o750))
	require.NoError(t, os.WriteFile(hookPath, []byte(precious), 0o700))
	require.NoError(t, os.Chmod(hookPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(hookPath, 0o700) }) //nolint:errcheck // best-effort restore for t.TempDir cleanup

	_, err := InstallGitHook(context.Background(), true, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pre-push")
	assert.Contains(t, err.Error(), "cannot read", "the message must name the condition, not just fail")

	require.NoError(t, os.Chmod(hookPath, 0o400))
	got, readErr := os.ReadFile(hookPath)
	require.NoError(t, readErr)
	assert.Equal(t, precious, string(got), "the hook must survive untouched")
	assert.NoFileExists(t, hookPath+GitHookBackupSuffix, "and no backup should have been invented for it")
}

// The same hole on the removal side: an unreadable hook classified as absent let
// the .pre-entire backup be renamed over it.
func TestRemoveGitHook_LeavesAnUnreadableHookAndItsBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits this test removes")
	}
	if runtime.GOOS == goosWindows {
		t.Skip("unix permission bits")
	}
	_, hooksDir := initHooksTestRepo(t)

	const precious = "#!/bin/sh\n# someone else's pre-push\n"
	hookPath := filepath.Join(hooksDir, "pre-push")
	require.NoError(t, os.MkdirAll(hooksDir, 0o750))
	require.NoError(t, os.WriteFile(hookPath, []byte(precious), 0o700))

	_, err := InstallGitHook(context.Background(), true, false)
	require.NoError(t, err)
	require.FileExists(t, hookPath+GitHookBackupSuffix)

	require.NoError(t, os.Chmod(hookPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(hookPath, 0o700) }) //nolint:errcheck // best-effort restore for t.TempDir cleanup

	_, err = RemoveGitHook(context.Background())
	require.NoError(t, err, "uninstall stays best-effort: an unreadable hook is a warning, not a failure")

	require.NoError(t, os.Chmod(hookPath, 0o400))
	got, readErr := os.ReadFile(hookPath)
	require.NoError(t, readErr)
	assert.NotEqual(t, precious, string(got),
		"sanity: the file at the hook path is the one install wrote, not the backup")
	assert.FileExists(t, hookPath+GitHookBackupSuffix,
		"the backup must not have been renamed over a file we could not classify")
}

// A remedy the user pastes must be a command that works. os.Readlink returns the
// link's raw contents, so a relative link produced a path git resolves from
// somewhere else, and an unreadable one produced the literal
// `git config core.hooksPath its target`.
func TestSymlinkedHooksDirError_RemedyIsPasteable(t *testing.T) {
	t.Parallel()

	// symlinkedHooksDirError resolves its target, so the expectation has to be
	// composed from the resolved temp dir (/private/var/... on macOS).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	realHooks := filepath.Join(dir, "real-hooks")
	require.NoError(t, os.MkdirAll(realHooks, 0o750))
	link := filepath.Join(dir, "hooks")
	if err := os.Symlink("real-hooks", link); err != nil { // deliberately relative
		t.Skipf("symlink not supported: %v", err)
	}

	msg := symlinkedHooksDirError(link, osroot.ErrSymlinkedPath).Error()
	assert.Contains(t, msg, "git config core.hooksPath "+realHooks,
		"the remedy must name the resolved absolute target, not the link's raw contents")
	assert.NotContains(t, msg, "core.hooksPath real-hooks",
		"a relative target would be resolved by git from a different directory")

	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	msg = symlinkedHooksDirError(dangling, osroot.ErrSymlinkedPath).Error()
	assert.NotContains(t, msg, "its target", "never emit a command containing a placeholder")
	assert.Contains(t, msg, "git config --show-origin --get-all core.hooksPath",
		"with no target to name, point at the command that finds where the path came from")
}

// The remedy is a command the user pastes, so it has to survive being pasted.
// A hooks directory containing a space is ordinary, and unquoted it produced
// `git config core.hooksPath /tmp/my hooks dir`, which git rejects with
// "error: no action specified" because it sees four arguments.
func TestHooksPathCommand_QuotesWhatAShellWouldSplit(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == goosWindows {
		assert.Equal(t, `git config core.hooksPath "C:\Users\First Last\hooks"`,
			HooksPathCommand(`C:\Users\First Last\hooks`))
		return
	}

	// The clean common case stays unquoted and readable.
	assert.Equal(t, "git config core.hooksPath /home/u/.git-hooks",
		HooksPathCommand("/home/u/.git-hooks"))

	for _, tc := range []struct{ in, want string }{
		{"/tmp/my hooks dir", `git config core.hooksPath '/tmp/my hooks dir'`},
		{"/tmp/a;rm -rf b", `git config core.hooksPath '/tmp/a;rm -rf b'`},
		{"/tmp/$(id)", `git config core.hooksPath '/tmp/$(id)'`},
		{"/tmp/it's", `git config core.hooksPath '/tmp/it'\''s'`},
		{`/tmp/a\b`, `git config core.hooksPath '/tmp/a\b'`},
	} {
		assert.Equal(t, tc.want, HooksPathCommand(tc.in), "input %q", tc.in)
	}
}

// And the error that carries it uses the same rendering, so the two places the
// remedy is printed cannot disagree.
func TestSymlinkedHooksDirError_UsesTheQuotedCommand(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == goosWindows {
		t.Skip("POSIX quoting")
	}

	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	realHooks := filepath.Join(dir, "real hooks")
	require.NoError(t, os.MkdirAll(realHooks, 0o750))
	link := filepath.Join(dir, "hooks")
	if err := os.Symlink(realHooks, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	msg := symlinkedHooksDirError(link, osroot.ErrSymlinkedPath).Error()
	assert.Contains(t, msg, HooksPathCommand(realHooks))
	assert.NotContains(t, msg, "core.hooksPath "+realHooks,
		"the bare unquoted path would be split by the shell the user pastes into")
}

// The reinstall an agent turn (EnsureSetup) or doctor --force runs replaces only
// the hooks that need it. Every other Entire hook carries the marker, so it
// would be overwritten without a backup, and its difference from the generated
// text may be the user's own lines. `entire enable` still rewrites them all.
func TestReinstallGitHooks_OnlyReplacesHooksThatNeedIt(t *testing.T) {
	_, hooksDir := initHooksTestRepo(t)
	_, err := InstallGitHook(context.Background(), true, false)
	require.NoError(t, err)
	specs := buildHookSpecs(bareEntireHookCmd)
	read := func(name string) string {
		t.Helper()
		data, readErr := os.ReadFile(filepath.Join(hooksDir, name))
		require.NoError(t, readErr)
		return string(data)
	}

	editedPostCommit := findHookSpec(t, specs, "post-commit").content + "echo my own step\n"
	require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "post-commit"), []byte(editedPostCommit), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hooksDir, prePushHook), []byte(oldPrePushHeader+oldPrePushBareLine), 0o755))
	require.NoError(t, os.Remove(filepath.Join(hooksDir, "commit-msg")))

	_, err = ReinstallGitHooks(context.Background())
	require.NoError(t, err)

	require.Equal(t, findHookSpec(t, specs, prePushHook).content, read(prePushHook), "the old pre-push hook is upgraded")
	require.Equal(t, findHookSpec(t, specs, "commit-msg").content, read("commit-msg"), "a missing hook is installed")
	require.Equal(t, editedPostCommit, read("post-commit"), "an edited Entire hook keeps the user's lines")
}

// A commit hook asks git for its git dir once; outside a hook every call asks.
func TestGetGitDir_HookAsksOnce(t *testing.T) {
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	ctx := withGitDir(context.Background())
	first, err := GetGitDir(ctx)
	require.NoError(t, err)

	t.Chdir(t.TempDir())
	_, err = GetGitDir(context.Background())
	require.Error(t, err, "precondition: outside a hook git is asked again")
	got, err := GetGitDir(ctx)
	require.NoError(t, err, "the hook keeps its first answer")
	assert.Equal(t, first, got)
}

// A failed git dir read is not cached: a later call in the same hook asks again.
func TestGetGitDir_HookRetriesAFailedRead(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := withGitDir(context.Background())
	_, err := GetGitDir(ctx)
	require.Error(t, err, "precondition: not a repository")

	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	_, err = GetGitDir(ctx)
	assert.NoError(t, err, "the failure must not be cached")
}

// A core.hooksPath inside the working tree is a tracked hooks folder; the
// default hooks directory under .git is not, though it too is under the
// worktree root.
//
// Not parallel: t.Chdir.
func TestHooksDirInWorktree(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	ClearHooksDirCache()
	paths.ClearWorktreeRootCache()
	assert.False(t, HooksDirInWorktree(t.Context()), ".git/hooks is not a tracked folder")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".githooks"), 0o755))
	testutil.RunGit(t, dir, "config", "core.hooksPath", ".githooks")
	ClearHooksDirCache()
	paths.ClearWorktreeRootCache()
	assert.True(t, HooksDirInWorktree(t.Context()), ".githooks is in the worktree")
	assert.True(t, HooksDirOutsideGitDir(t.Context()), ".githooks is outside the git directory")
}

// A core.hooksPath outside the repository (a global ~/.githooks) is not in the
// worktree but is still outside the git directory; .git/hooks is neither.
//
// Not parallel: t.Chdir.
func TestHooksDirOutsideGitDir(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	ClearHooksDirCache()
	paths.ClearWorktreeRootCache()
	assert.False(t, HooksDirOutsideGitDir(t.Context()), ".git/hooks is the repository's own")

	shared := t.TempDir()
	testutil.RunGit(t, dir, "config", "core.hooksPath", shared)
	ClearHooksDirCache()
	paths.ClearWorktreeRootCache()
	assert.False(t, HooksDirInWorktree(t.Context()), "a shared hooks directory is not in the worktree")
	assert.True(t, HooksDirOutsideGitDir(t.Context()), "a shared hooks directory is outside the git directory")
}
