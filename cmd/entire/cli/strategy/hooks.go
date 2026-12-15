package strategy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// Hook marker used to identify Entire CLI hooks
const entireHookMarker = "Entire CLI hooks"

// GitHookBackupSuffix is what InstallGitHook moves a pre-existing hook to
// before writing its own. Exported so diagnostics elsewhere can name the file
// the user will find rather than spelling it a second time; backupSuffix is the
// in-package shorthand for it.
const GitHookBackupSuffix = ".pre-entire"

const backupSuffix = GitHookBackupSuffix

// goosWindows is runtime.GOOS on Windows.
const goosWindows = "windows"
const chainComment = "# Chain: run pre-existing hook"
const missingEntireGitHookWarning = "[entire] Entire CLI is enabled but not installed or not on PATH. Skipping Entire Git hook; continuing. Installation guide: https://docs.entire.io/cli/installation#installation-methods"

// postRewriteHook and prePushHook are named on their own because they are the
// hooks Entire branches on by name (see below).
const (
	postRewriteHook = "post-rewrite"
	prePushHook     = "pre-push"
)

// gitHookNames are the git hooks managed by Entire CLI
var gitHookNames = []string{"prepare-commit-msg", "commit-msg", "post-commit", postRewriteHook, prePushHook}

// ManagedGitHookNames returns the list of git hooks managed by Entire CLI.
// This is useful for tests that need to manipulate hooks.
func ManagedGitHookNames() []string {
	return gitHookNames
}

// hookSpec defines a git hook's name and content template (without chain call).
type hookSpec struct {
	name    string
	content string
}

// GetGitDir returns the actual git directory path by delegating to git itself.
// This handles both regular repositories and worktrees, and inherits git's
// security validation for gitdir references. Inside a commit hook (withGitDir)
// git is asked until it answers once.
func GetGitDir(ctx context.Context) (string, error) {
	memo, ok := ctx.Value(gitDirKey{}).(*gitDirMemo)
	if !ok {
		return getGitDirInPath(ctx, ".")
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.dir == "" {
		dir, err := getGitDirInPath(ctx, ".")
		if err != nil {
			return "", err // not cached: a later call asks again
		}
		memo.dir = dir
	}
	return memo.dir, nil
}

// gitDirKey holds a commit hook's git dir (withGitDir).
type gitDirKey struct{}

type gitDirMemo struct {
	mu  sync.Mutex
	dir string
}

// withGitDir gives a commit hook one successful `git rev-parse --git-dir`:
// its operation checks and marker reads and writes each need the git dir,
// which does not change while the hook runs.
func withGitDir(ctx context.Context) context.Context {
	if _, ok := ctx.Value(gitDirKey{}).(*gitDirMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, gitDirKey{}, &gitDirMemo{})
}

// hooksDirCache caches the hooks directory to avoid repeated git subprocess spawns.
// Keyed by current working directory to handle directory changes.
var (
	hooksDirMu       sync.RWMutex
	hooksDirCache    string
	hooksDirCacheDir string
)

// GetHooksDir returns the active hooks directory path.
// This respects core.hooksPath and correctly resolves to the common hooks
// directory when called from a linked worktree.
// The result is cached per working directory.
func GetHooksDir(ctx context.Context) (string, error) {
	cwd, err := os.Getwd() //nolint:forbidigo // cache key for hooks dir, same pattern as paths.WorktreeRoot()
	if err != nil {
		cwd = ""
	}

	hooksDirMu.RLock()
	if hooksDirCache != "" && hooksDirCacheDir == cwd {
		cached := hooksDirCache
		hooksDirMu.RUnlock()
		return cached, nil
	}
	hooksDirMu.RUnlock()

	result, err := getHooksDirInPath(ctx, ".")
	if err != nil {
		return "", err
	}

	hooksDirMu.Lock()
	hooksDirCache = result
	hooksDirCacheDir = cwd
	hooksDirMu.Unlock()

	return result, nil
}

// ClearHooksDirCache clears the cached hooks directory.
// This is primarily useful for testing when changing directories.
func ClearHooksDirCache() {
	hooksDirMu.Lock()
	hooksDirCache = ""
	hooksDirCacheDir = ""
	hooksDirMu.Unlock()
}

// getGitDirInPath returns the git directory for a repository at the given path.
// It delegates to `git rev-parse --git-dir` to leverage git's own validation.
func getGitDirInPath(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-dir")
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return "", errors.New("not a git repository")
	}

	gitDir := strings.TrimSpace(string(output))

	// git rev-parse --git-dir returns relative paths from the working directory,
	// so we need to make it absolute if it isn't already
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}

	return filepath.Clean(gitDir), nil
}

// getHooksDirInPath returns the active hooks directory for a repository at the given path.
// It delegates to `git rev-parse --git-path hooks` so Git resolves:
// - linked-worktree common hooks directory
// - core.hooksPath (relative or absolute)
func getHooksDirInPath(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-path", "hooks")
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return "", errors.New("not a git repository")
	}

	hooksDir := strings.TrimSpace(string(output))
	if !filepath.IsAbs(hooksDir) {
		hooksDir = filepath.Join(dir, hooksDir)
	}

	return filepath.Clean(hooksDir), nil
}

// absHooksDir absolutizes git's answer for the hooks directory. Both roots
// below anchor on the result, and every message names it.
func absHooksDir(hooksDir string) (string, error) {
	abs, err := filepath.Abs(hooksDir)
	if err != nil {
		return "", fmt.Errorf("resolve hooks directory %s: %w", hooksDir, err)
	}
	return abs, nil
}

// hooksRootForInstall anchors a root at the active hooks directory and refuses a
// symlink at the directory itself.
//
// The base is git's own answer to `git rev-parse --git-path hooks`, which is
// what makes it a trusted one: core.hooksPath may name any directory, inside
// the worktree or well outside it, and a linked worktree's hooks live in the
// common dir. No existing anchor can reach it for that reason, which is also
// why doctor needs its own check here rather than an agentSymlinkCheckPaths
// entry.
//
// Refusing a link AT the directory is what makes every hook name beneath it a
// name inside the root, which is the property the reads and the write below
// rely on. Entire never creates a symlinked hooks directory, so one is either
// the user's own arrangement -- in which case pointing core.hooksPath at the
// target says the same thing without the indirection -- or something that
// redirects every hook Entire installs somewhere it cannot see.
//
// The refusal is INSTALL-ONLY, which hooksRootForRemoval is the other half of.
// Read that function's comment before widening this one back out.
//
// A missing directory is returned unwrapped so callers can classify it with
// os.IsNotExist.
func hooksRootForInstall(hooksDir string) (*os.Root, error) {
	abs, err := absHooksDir(hooksDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, err //nolint:wrapcheck // preserve os.IsNotExist classification
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %w", abs, osroot.ErrSymlinkedPath)
	}
	return osroot.Shared(abs) //nolint:wrapcheck // preserve os.IsNotExist classification, as the doc comment promises
}

// hooksRootForRemoval anchors a root at the directory a symlinked hooks path
// points AT, instead of refusing the link the way hooksRootForInstall does.
//
// Removal is not the operation the refusal exists to prevent. Installing writes
// new content through a path it cannot verify; removing deletes files carrying
// Entire's own marker and renames back the .pre-entire backups Entire itself
// created. Both act only on files Entire put there, so following the link costs
// nothing the install-time refusal was protecting.
//
// Refusing here instead cost a great deal, which is why this exists. RemoveGitHook
// and gitHookStateInHooksDir shared hooksRootForInstall, so a symlinked hooks
// directory made `entire disable` exit non-zero forever -- there is no uninstall
// path that does not go through this function, so the user could not get out by
// running Entire at all -- while the detection half reported GitHooksAbsent,
// which sent EnsureSetup to InstallGitHook and failed every agent turn on the
// same error. A refusal a user cannot act on and cannot uninstall past is worse
// than the redirect it declines to follow.
//
// EvalSymlinks rather than Readlink: the link may be relative or chained, and
// the root has to anchor on a real directory. A missing directory is returned
// unwrapped so callers can classify it with os.IsNotExist.
func hooksRootForRemoval(hooksDir string) (*os.Root, error) {
	abs, err := absHooksDir(hooksDir)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err //nolint:wrapcheck // preserve os.IsNotExist classification
	}
	return osroot.Shared(resolved) //nolint:wrapcheck // preserve os.IsNotExist classification
}

// HooksDirLinkTarget resolves a symlinked hooks directory to the absolute
// directory it names, reporting false when it cannot be resolved (a dangling
// link, or one whose target is unreadable).
//
// Exported because doctor prints the same remedy, and it must print the same
// path: os.Readlink returns the link's raw contents, which for a relative link
// is relative to the link's own parent rather than to anywhere the user's shell
// will be. Pasting that into `git config core.hooksPath` sets a path git then
// resolves from somewhere else entirely.
func HooksDirLinkTarget(hooksDir string) (string, bool) {
	abs, err := absHooksDir(hooksDir)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	return resolved, true
}

// HooksPathCommand renders the `git config core.hooksPath <dir>` remedy with dir
// quoted so the line survives being pasted into a shell.
//
// Exported because doctor prints the same remedy, and printing it twice means
// getting the quoting right twice. A hooks directory containing a space is
// ordinary -- a macOS "Application Support" path, a Windows "C:\Users\First
// Last\..." -- and unquoted it produces `git config core.hooksPath /tmp/my
// hooks dir`, which git rejects with "error: no action specified" because it
// sees four arguments. The remedy is presented as a command to paste, so it has
// to be one.
//
// Quoted only when it needs to be, so the common clean path stays readable.
func HooksPathCommand(dir string) string {
	return "git config core.hooksPath " + ShellQuoteForDisplay(dir)
}

// ShellQuoteForDisplay quotes a value for a command line the USER will paste. It
// is not for building an argv -- nothing here is executed, and a path that
// reaches an exec goes as a separate argument instead (see docs/development/git-safety.md's
// "Never Put a Dynamic Value on a cmd.exe Line").
//
// The POSIX branch delegates to shellQuote, this file's existing quoter for the
// #!/bin/sh hooks it generates, rather than repeating the escaping: single
// quoting is total, since the only character with meaning inside a single-quoted
// string is the closing quote. Windows shells have no equivalent, so double
// quotes are used there, which is what cmd.exe and PowerShell both accept for a
// path.
//
// Quoted only when it has to be, so the ordinary path stays readable.
func ShellQuoteForDisplay(s string) string {
	if s != "" && !strings.ContainsFunc(s, needsShellQuote) {
		return s
	}
	if runtime.GOOS == goosWindows {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return shellQuote(s)
}

// needsShellQuote reports a rune that is not safe bare in a shell word. An
// allowlist, so a character nobody has considered is quoted rather than passed
// through.
//
// A backslash is literal only on Windows, where it separates path components.
// A POSIX shell reads it as an escape and drops it, and a trailing one joins
// the next pasted line onto this one.
func needsShellQuote(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	case r == '\\':
		return runtime.GOOS != goosWindows
	}
	return !strings.ContainsRune(`_@%+=:,./-`, r)
}

// symlinkedHooksDirError explains a refusal from hooksRootForInstall in terms of
// the one setting that can produce it.
//
// The unresolvable branch names no target at all rather than a placeholder: the
// remedy is a command the user pastes, and `git config core.hooksPath its target`
// is worse than no command, because it looks like one.
func symlinkedHooksDirError(hooksDir string, err error) error {
	const refusal = "Entire will not install hooks through a link, because everything it writes there would land somewhere it cannot verify.\n"
	abs, absErr := absHooksDir(hooksDir)
	if absErr != nil {
		abs = hooksDir
	}
	target, ok := HooksDirLinkTarget(hooksDir)
	if !ok {
		return fmt.Errorf("git resolves the hooks directory to %s, which is a symlink Entire cannot resolve\n"+
			refusal+
			"Find where the path is set, then point git at a real directory:\n"+
			"  git config --show-origin --get-all core.hooksPath\n"+
			"%w", abs, err)
	}
	return fmt.Errorf("git resolves the hooks directory to %s, which is a symlink to %s\n"+
		refusal+
		"Point git at the target directly instead:\n"+
		"  %s\n"+
		"or replace the link with a real directory: %w", abs, target, HooksPathCommand(target), err)
}

// hookClassification is what is sitting at a managed hook's path.
type hookClassification int

const (
	// hookAbsent: nothing is there.
	hookAbsent hookClassification = iota
	// hookOurs: a regular file carrying Entire's marker.
	hookOurs
	// hookForeign: something that is not Entire's -- a script another tool or
	// the user wrote, or a symlink, which Entire never installs.
	hookForeign
)

// classifyExistingHook reports what is at name inside root.
//
// Every outcome is identified POSITIVELY and an unrecognised read error is
// returned rather than folded into one of them. That is not style. The previous
// expression was
//
//	foreign := errors.Is(err, osroot.ErrSymlinkedPath) || (err == nil && !hasMarker)
//
// which is false for a hook that exists but cannot be READ -- a mode-0600 hook
// owned by another user, say. "Not foreign" meant no backup, and the write that
// followed is a temp-file-and-rename, which needs no permission on the target at
// all: rename(2) only needs the directory writable. So an unreadable hook was
// silently destroyed. The in-place truncating write this code replaced failed
// loudly with EACCES and left the file alone, so the atomic write -- correct for
// refusing to follow a symlink -- turned a loud failure into data loss.
//
// The caller must therefore treat a returned error as "something is there and I
// could not tell what", and write nothing.
func classifyExistingHook(root *os.Root, name string) (hookClassification, error) {
	data, err := osroot.ReadFileNoFollow(root, name)
	switch {
	case err == nil:
		if strings.Contains(string(data), entireHookMarker) {
			return hookOurs, nil
		}
		return hookForeign, nil
	case errors.Is(err, osroot.ErrSymlinkedPath):
		// Entire never installs a link, so it belongs to the user or another
		// tool: foreign, and backed up and chained to like any other.
		return hookForeign, nil
	case errors.Is(err, fs.ErrNotExist):
		return hookAbsent, nil
	default:
		return hookAbsent, err //nolint:wrapcheck // callers add the hook name and the remedy
	}
}

// unclassifiableHookError refuses to replace a hook that could not be read.
func unclassifiableHookError(hooksDir, name string, err error) error {
	return fmt.Errorf("cannot read the existing %s hook to tell whether it is Entire's: %w\n"+
		"Entire will not replace a hook it cannot classify. The install writes by atomic rename, "+
		"which would replace the file whether or not it is readable, so there would be no backup and no warning.\n"+
		"Check what is there and fix its permissions, or move it aside yourself:\n"+
		"  ls -l %s", name, err, filepath.Join(hooksDir, name))
}

// hookFileExists reports whether name exists directly inside root. It lstats, so
// a symlink counts as present: a link at a hook path is still something that
// must not be silently overwritten.
func hookFileExists(root *os.Root, name string) bool {
	_, err := root.Lstat(name)
	return err == nil
}

// GitHookState describes .git/hooks relative to what InstallGitHook writes today.
//
// Deliberately the same vocabulary as agent.HookConfigState: there are two hook
// surfaces (git hooks and per-agent configs) and one set of words for "ours and
// current" vs "ours but stale" vs "not ours". A single bool cannot serve both
// questions callers ask — EnsureSetup needs "are these current", while uninstall
// needs "is there anything of ours to remove", and a stale hook answers those
// differently.
type GitHookState int

const (
	// GitHooksAbsent means there is no complete set of Entire git hooks: one is
	// missing, or a foreign hook sits at one of our paths. A partial set reads
	// Absent, which is what the predicate has always reported.
	GitHooksAbsent GitHookState = iota
	// GitHooksCurrent means every managed hook is ours and in the shape this
	// version writes.
	GitHooksCurrent
	// GitHooksOutdated means the hooks are ours but at least one is a shape we no
	// longer write. Today that means running Entire from the working tree, which
	// is broken as well as stale — the path it names is gone.
	GitHooksOutdated
)

// CheckGitHookState reports the state of the active hooks directory.
func CheckGitHookState(ctx context.Context) GitHookState {
	hooksDir, err := GetHooksDir(ctx)
	if err != nil {
		return GitHooksAbsent
	}
	return gitHookStateInHooksDir(hooksDir)
}

// CheckGitHookStateInDir reports the state for a specific repo directory, for
// callers that must not depend on the working directory.
func CheckGitHookStateInDir(ctx context.Context, repoDir string) GitHookState {
	hooksDir, err := getHooksDirInPath(ctx, repoDir)
	if err != nil {
		return GitHooksAbsent
	}
	return gitHookStateInHooksDir(hooksDir)
}

// HooksDirInWorktree reports whether the active hooks directory lies in the
// working tree outside the git directory: a core.hooksPath such as .githooks/
// that the repository tracks. Installing there edits files the team shares,
// so only an explicit `entire enable` may do it.
func HooksDirInWorktree(ctx context.Context) bool {
	hooksDir, worktree, commonDir, ok := resolvedHooksDirs(ctx)
	return ok && paths.IsSubpath(worktree, hooksDir) && !paths.IsSubpath(commonDir, hooksDir)
}

// HooksDirOutsideGitDir reports whether the active hooks directory lies
// outside the repository's git directory: a core.hooksPath either tracked in
// the working tree (see HooksDirInWorktree) or elsewhere, such as a global
// ~/.githooks that every repository on the machine runs. Either way it is not
// this repository's own, so only an explicit `entire enable` may install there.
func HooksDirOutsideGitDir(ctx context.Context) bool {
	hooksDir, _, commonDir, ok := resolvedHooksDirs(ctx)
	return ok && !paths.IsSubpath(commonDir, hooksDir)
}

// resolvedHooksDirs returns the active hooks directory, worktree root, and git
// common directory, each absolute with symlinks resolved.
func resolvedHooksDirs(ctx context.Context) (hooksDir, worktree, commonDir string, ok bool) {
	hooksDir, err := GetHooksDir(ctx)
	if err != nil {
		return "", "", "", false
	}
	worktree, err = paths.WorktreeRoot(ctx)
	if err != nil {
		return "", "", "", false
	}
	commonDir, err = gitdir.CommonDir(ctx)
	if err != nil {
		return "", "", "", false
	}
	hooksDir, err = absHooksDir(hooksDir)
	if err != nil {
		return "", "", "", false
	}
	// git and the process CWD can spell one directory differently (macOS
	// /var vs /private/var), so compare resolved paths.
	return resolvedPath(hooksDir), resolvedPath(worktree), resolvedPath(commonDir), true
}

// resolvedPath resolves symlinks in p. A leaf that does not exist yet (a fresh
// repository has no hooks directory) keeps its name under its resolved parent.
func resolvedPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(parent, filepath.Base(p))
	}
	return p
}

// IsGitHookInstalled reports whether a CURRENT set of Entire git hooks is
// installed. Callers that need to tell "none" from "ours but stale" — uninstall,
// doctor — must use CheckGitHookState instead, or they will treat a stale hook as
// if it were not there.
func IsGitHookInstalled(ctx context.Context) bool {
	return CheckGitHookState(ctx) == GitHooksCurrent
}

// IsGitHookInstalledInDir checks if a current set of Entire CLI hooks is installed
// in the given repo directory. Useful for tests that must not change cwd.
func IsGitHookInstalledInDir(ctx context.Context, repoDir string) bool {
	return CheckGitHookStateInDir(ctx, repoDir) == GitHooksCurrent
}

// AnyGitHookInstalled reports whether Entire git hooks are present at all,
// current or not. This is what uninstall needs: a stale hook is still ours, and
// still ours to remove.
func AnyGitHookInstalled(ctx context.Context) bool {
	return CheckGitHookState(ctx) != GitHooksAbsent
}

// ReinstallGitHooks rewrites the managed git hooks that are missing or out of
// date, using this repo's hook settings — the same pair EnsureSetup runs,
// exported so callers outside this package cannot open-code it and silently
// drop absolute_git_hook_path.
//
// An Entire hook that is current stays as it is even when its text differs from
// what this version writes: it carries entireHookMarker, so InstallGitHook would
// replace it without a backup, and the difference may be lines the user added.
// Skipping it also skips refreshing copies another tool moved aside, which is
// safe: such a copy only runs from that tool's wrapper, and a wrapper in the
// hook's place lacks the marker, so the hook reads Absent and is reinstalled.
// The exception is entire-brain's pre-push wrapper, which reads as current as
// the copy it runs; a stale copy is rewritten in place and the wrapper is left
// alone.
func ReinstallGitHooks(ctx context.Context) (int, error) {
	return installGitHooks(ctx, true, hookSettingsFromConfig(ctx), true)
}

// legacyGitHookLaunchers are the markers of a git hook that runs Entire from the
// working tree instead of the installed binary — the two shapes local-dev mode
// wrote over time. Retained for DETECTION ONLY: a hook naming either must be
// treated as needing reinstallation.
//
// Such a hook is actively broken, not merely outdated. It carries
// entireHookMarker, so a marker-only check reports it as installed and nothing
// ever replaces it. `scripts/entire-dev` no longer exists, and `go run` on a
// single file cannot build a package split across several — so both fail, and a
// repo-relative prefix gets no availability guard to swallow it. pre-push
// deliberately propagates exit codes, so the older of these forms was one
// missing `|| true` away from rejecting every `git push`.
//
// Matching these two rather than "anything unexpected" is deliberate: neither
// can appear in a hook this version generates (which emits only bare `entire` or
// a quoted absolute path), and they are the same forms the agents match in their
// entireHookPrefixes.
var legacyGitHookLaunchers = []string{"scripts/entire-dev", "go run "}

// bareEntireHookCmd is the default hook command prefix: the entire binary
// resolved through PATH at hook runtime.
const bareEntireHookCmd = "entire"

// gitHookStateInHooksDir classifies the hooks in the given directory. A hook that
// is present but still invokes a removed local-dev launcher reads Outdated, not
// Current, which is what makes EnsureSetup reinstall it rather than leaving a
// broken hook in place forever.
func gitHookStateInHooksDir(hooksDir string) GitHookState {
	// ForRemoval: this is a read, and reporting GitHooksAbsent for a symlinked
	// hooks directory is what sent EnsureSetup to InstallGitHook on every agent
	// turn, to fail on a refusal only `entire enable` should ever hit. Seeing
	// through the link reports what is actually installed there.
	root, err := hooksRootForRemoval(hooksDir)
	if err != nil {
		return GitHooksAbsent
	}
	outdated := false
	for _, hook := range gitHookNames {
		switch hookStateIn(root, hook) {
		case GitHooksAbsent:
			return GitHooksAbsent
		case GitHooksOutdated:
			outdated = true
		case GitHooksCurrent:
		}
	}
	if outdated {
		return GitHooksOutdated
	}
	return GitHooksCurrent
}

// hookStateIn classifies one managed hook in root, as gitHookStateInHooksDir
// does for the set.
func hookStateIn(root *os.Root, hook string) GitHookState {
	// NoFollow: a hook that is a symlink is not one Entire wrote, whatever is at
	// the far end. Reporting Absent is what sends EnsureSetup to InstallGitHook,
	// which backs the link up and chains to it.
	data, err := osroot.ReadFileNoFollow(root, hook)
	if err != nil {
		return GitHooksAbsent
	}
	content := string(data)
	if !strings.Contains(content, entireHookMarker) {
		// Brain's wrapper runs Entire's hook from its moved copy, so classify that.
		moved, ok := brainChainedEntireHook(root, hook, content)
		if !ok {
			return GitHooksAbsent
		}
		content = moved
	}
	if entireHookLineRunsFromWorkingTree(content) {
		return GitHooksOutdated
	}
	if hook == prePushHook && isPrePushBeforeRefList(content) {
		// Predates passing git's ref list to Entire.
		return GitHooksOutdated
	}
	return GitHooksCurrent
}

// The entire-brain plugin puts its pre-push hook in front of the one it finds,
// moving that to <hook>.pre-entire-brain, and its hook ends by exec'ing the copy
// with git's stdin and arguments. Entire's hook there still runs as it did, so
// the set reads as current as that copy is, and EnsureSetup does not back
// Brain's hook up and wrap it on the next turn.
const (
	brainHookMarker   = "# entire-brain push hook"
	brainBackupSuffix = ".pre-entire-brain"
	brainChainLine    = `backup="$0` + brainBackupSuffix + `"`
	brainExecLine     = `if [ -x "$backup" ]; then exec "$backup" "$@"; fi`
)

// brainWrapperPattern is the whole pre-push hook entire-brain writes, with
// only the path to its plugin binary left open, single-quoted as Brain's
// shellSingleQuote writes it (an embedded quote closes the quoting, adds an
// escaped quote and reopens it). Matching it whole is
// what makes the chain count: a wrapper with any line added, removed or
// changed (an early exit, the chain inside a condition, another backup=)
// reads as another tool's hook, which Entire re-wraps as it does on main.
var brainWrapperPattern = regexp.MustCompile(`\A#!/bin/sh
` + regexp.QuoteMeta(brainHookMarker) + `
# Tells the local entire-brain plugin that a push is transferring this
# repo's commits, so it uploads its fact store \(detached, best-effort\)\.
if \[ -x ('(?:[^'\n]|'\\'')+') \]; then
  ('(?:[^'\n]|'\\'')+') memory notify --event push </dev/null >/dev/null 2>&1 &
fi
# Chain: run the pre-existing hook with the original stdin and arguments;
# its exit code decides the push, exactly as before\.
` + regexp.QuoteMeta(brainChainLine) + `
` + regexp.QuoteMeta(brainExecLine) + `
\z`)

// isBrainWrapper reports whether content is exactly Brain's wrapper, for one
// plugin path (see brainWrapperPattern).
func isBrainWrapper(content string) bool {
	m := brainWrapperPattern.FindStringSubmatch(content)
	return m != nil && m[1] == m[2]
}

// isBrainWrapperFile reports whether name in root is a regular file (read
// NoFollow) holding exactly Brain's wrapper, whatever its mode.
func isBrainWrapperFile(root *os.Root, name string) bool {
	data, err := osroot.ReadFileNoFollow(root, name)
	return err == nil && isBrainWrapper(string(data))
}

// brainChainedEntireHook returns the content of pre-push.pre-entire-brain when
// hook is pre-push (the only hook Brain wraps), content is Brain's wrapper and
// git can run it, and the copy it runs is Entire's hook that the wrapper's
// [ -x ] guard lets run. Like hook, the copy is read NoFollow. Windows has no
// execute bit to check, so there both only have to be regular files.
func brainChainedEntireHook(root *os.Root, hook, content string) (string, bool) {
	if hook != prePushHook || !isBrainWrapper(content) {
		return "", false
	}
	moved := hook + brainBackupSuffix
	if !isRunnableHookFile(root, hook) || !isRunnableHookFile(root, moved) {
		return "", false
	}
	data, err := osroot.ReadFileNoFollow(root, moved)
	if err != nil || !strings.Contains(string(data), entireHookMarker) {
		return "", false
	}
	return string(data), true
}

// withCurrentEntireLine returns content, a pre-push hook the user edited, with
// its one line that runs Entire's pre-push handler replaced by the one in
// current, and the user's lines as they are. That line has to be, exactly, one
// Entire wrote (see isEntirePrePushLine), not continued from or onto another
// line. It reports false when content has no such line, more than one, or
// another line that is not a comment and runs Entire's handler (in a condition
// of the user's, say), since then replacing the line would change what the
// user wrote, or which line is Entire's is a guess.
func withCurrentEntireLine(content, current string) (string, bool) {
	const runsEntire = ` hooks git pre-push "$1"`
	var line string
	for l := range strings.Lines(current) {
		if strings.Contains(l, runsEntire) {
			line = strings.TrimSuffix(l, "\n")
			break
		}
	}
	if line == "" {
		return "", false
	}
	lines := strings.SplitAfter(content, "\n")
	at := -1
	for i, l := range lines {
		text := strings.TrimSuffix(l, "\n")
		if !strings.Contains(text, runsEntire) || strings.HasPrefix(strings.TrimSpace(text), "#") {
			continue
		}
		continued := strings.HasSuffix(text, `\`) || (i > 0 && strings.HasSuffix(strings.TrimSuffix(lines[i-1], "\n"), `\`))
		if at >= 0 || continued || !isEntirePrePushLine(text) {
			return "", false
		}
		at = i
	}
	if at < 0 {
		return "", false
	}
	end := ""
	if strings.HasSuffix(lines[at], "\n") {
		end = "\n"
	}
	lines[at] = line + end
	return strings.Join(lines, ""), true
}

// isEntirePrePushLine reports whether line is exactly a line Entire's pre-push
// hook has run its handler with: today's, for any command prefix, or one from
// before the ref list (see isPrePushBeforeRefList).
func isEntirePrePushLine(line string) bool {
	if _, rest, ok := strings.Cut(line, PrePushStdinRefsEnv+"=1 "); ok {
		if prefix, _, ok := strings.Cut(rest, ` hooks git pre-push "$1" < "$_entire_refs"`); ok && line == prePushHookLine(prefix) {
			return true
		}
	}
	return isPrePushBeforeRefList(prePushHeaderBeforeRefList + line + "\n")
}

// isCurrentPrePushHook reports whether content is exactly the pre-push hook
// Entire writes today, chained to a backup or not, for the prefix its own line
// runs. Like isPrePushBeforeRefList, nothing looser counts.
func isCurrentPrePushHook(content string) bool {
	_, rest, ok := strings.Cut(content, PrePushStdinRefsEnv+"=1 ")
	if !ok {
		return false
	}
	prefix, _, ok := strings.Cut(rest, ` hooks git pre-push "$1" < "$_entire_refs"`)
	if !ok {
		return false
	}
	for _, spec := range buildHookSpecs(prefix) {
		if spec.name == prePushHook {
			return content == spec.content || content == generateChainedContent(spec.content, prePushHook)
		}
	}
	return false
}

// isRunnableHookFile reports whether name in root is a regular file (not
// followed if it is a symlink) that this process may execute, which is what
// git and a [ -x ] guard need: not just any execute bit, but one the kernel
// grants us (see canExecuteHook). Windows has no execute bit, so there it only
// has to be a regular file.
func isRunnableHookFile(root *os.Root, name string) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return canExecuteHook(root, name)
}

// entireHookLineRunsFromWorkingTree reports whether the hook's OWN Entire
// invocation names a legacy launcher.
//
// Scoped to the invocation line, not the whole file. A user may hand-edit a hook
// Entire installed to append their own steps, and one of those steps containing
// `go run ` must not make the file read as ours-but-stale: InstallGitHook only
// backs up a hook that does NOT carry entireHookMarker, so a hand-edited hook is
// rewritten with no backup and a false positive here would silently discard their
// additions. Every generated invocation contains `hooks git `, so keying on that
// line separates Entire's command from anything around it.
func entireHookLineRunsFromWorkingTree(content string) bool {
	for line := range strings.SplitSeq(content, "\n") {
		if !strings.Contains(line, "hooks git ") {
			continue
		}
		for _, launcher := range legacyGitHookLaunchers {
			if strings.Contains(line, launcher) {
				return true
			}
		}
	}
	return false
}

// These are the texts of the pre-push hooks Entire released before it passed
// git's ref list: the header, then one Entire line, then (when a user's hook
// was backed up) the chain to it. prePushSimpleChainBeforeRefList is the chain
// v0.4.3 through v0.11.4 wrote; prePushChainBeforeRefList is the one from
// v0.11.5 on. They are frozen copies, not rebuilt from today's generators, so
// changing those cannot change which hooks count as Entire's own old one.
const (
	prePushHeaderBeforeRefList      = "#!/bin/sh\n# Entire CLI hooks\n# Pre-push hook: push session logs alongside user's push\n# $1 is the remote name (e.g., \"origin\")\n"
	prePushSimpleChainBeforeRefList = `# Chain: run pre-existing hook
_entire_hook_dir="$(dirname "$0")"
if [ -x "$_entire_hook_dir/pre-push.pre-entire" ]; then
    "$_entire_hook_dir/pre-push.pre-entire" "$@"
fi
`
	prePushChainBeforeRefList = `_entire_status=$?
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
)

// isPrePushBeforeRefList reports whether a pre-push hook is exactly one Entire
// wrote before it passed git's ref list, for any prefix it could have used.
// Nothing looser counts: InstallGitHook replaces a hook carrying Entire's
// marker without a backup, so a hook with the user's own changes must not read
// Outdated.
func isPrePushBeforeRefList(content string) bool {
	body, ok := strings.CutPrefix(content, prePushHeaderBeforeRefList)
	if !ok {
		return false
	}
	line, rest, ok := strings.Cut(body, "\n")
	if !ok || (rest != "" && rest != prePushSimpleChainBeforeRefList && rest != prePushChainBeforeRefList) {
		return false
	}
	// v0.3.0 through v0.5.6 ran Entire with no availability test.
	if prefix, ok := strings.CutSuffix(line, ` hooks git pre-push "$1" || true`); ok {
		return isPrePushPrefixBeforeRefList(prefix)
	}
	line, ok = strings.CutPrefix(line, "if ")
	if !ok {
		return false
	}
	line, ok = strings.CutSuffix(line, "; else :; fi")
	if !ok {
		return false
	}
	// v0.6.x ignored Entire's exit status inside the test as well.
	line = strings.TrimSuffix(line, " || true")
	line, ok = strings.CutSuffix(line, ` hooks git pre-push "$1"`)
	if !ok {
		return false
	}
	test, prefix, ok := strings.Cut(line, "; then ")
	if !ok || !isPrePushPrefixBeforeRefList(prefix) {
		return false
	}
	if prefix == bareEntireHookCmd {
		return test == "command -v entire >/dev/null 2>&1"
	}
	return test == "[ -x "+prefix+" ]" || test == "[ -f "+prefix+" ]"
}

// isPrePushPrefixBeforeRefList reports whether prefix is one an old pre-push
// hook could have used: bare entire, or an absolute path, which was always
// single-quoted (shellQuote).
func isPrePushPrefixBeforeRefList(prefix string) bool {
	return prefix == bareEntireHookCmd ||
		(len(prefix) > 2 && strings.HasPrefix(prefix, "'") && strings.HasSuffix(prefix, "'"))
}

// buildHookSpecs returns the hook specifications for all managed hooks.
func buildHookSpecs(cmdPrefix string) []hookSpec {
	prepareCommitMsgCmd := gitHookCommand(cmdPrefix, `prepare-commit-msg "$1" "$2" 2>/dev/null || true`, false)
	commitMsgCmd := gitHookCommand(cmdPrefix, `commit-msg "$1" || true`, true)
	postCommitCmd := gitHookCommand(cmdPrefix, `post-commit 2>/dev/null || true`, false)
	postRewriteCmd := gitHookCommand(cmdPrefix, `post-rewrite "$1" 2>/dev/null || true`, false)
	// pre-push intentionally does NOT swallow exit codes — the OPF
	// rewrite returns errors when it detects a privacy-critical
	// condition (diverged remote, oversized bootstrap, CAS conflict,
	// OPF runtime failure) and the user's git push must abort.
	// Transient checkpoint-push failures (e.g. the
	// entire/checkpoints/v1 push itself failing) are NOT returned
	// from PrePush — they're logged and swallowed at the CLI level
	// so they never reach this point as non-zero exits.
	//
	// Trade-off: an unrelated `entire` crash (segfault, panic in
	// non-OPF code) ALSO aborts the user's push. This is the safer
	// failure mode — we cannot distinguish from the shell's point of
	// view whether a non-zero exit means "OPF declined to redact" or
	// "entire crashed mid-rewrite", and silently letting potentially-
	// unredacted content reach the remote would violate the contract
	// the user opted into by enabling OPF. Users hit by unrelated
	// bugs can `ENTIRE_OPF=no git push` for a one-off bypass while
	// the bug is fixed.
	prePushCmd := prePushHookLine(cmdPrefix)

	return []hookSpec{
		{
			name: "prepare-commit-msg",
			content: fmt.Sprintf(`#!/bin/sh
# %s
%s
`, entireHookMarker, prepareCommitMsgCmd),
		},
		{
			name: "commit-msg",
			content: fmt.Sprintf(`#!/bin/sh
# %s
# Commit-msg hook: strip trailer if no user content (allows aborting empty commits)
%s
`, entireHookMarker, commitMsgCmd),
		},
		{
			name: "post-commit",
			content: fmt.Sprintf(`#!/bin/sh
# %s
# Post-commit hook: condense session data if commit has Entire-Checkpoint trailer
%s
`, entireHookMarker, postCommitCmd),
		},
		{
			name: postRewriteHook,
			content: fmt.Sprintf(`#!/bin/sh
# %s
# Post-rewrite hook: remap session linkage after amend/rebase rewrites
%s
`, entireHookMarker, postRewriteCmd),
		},
		{
			name: prePushHook,
			content: fmt.Sprintf(`#!/bin/sh
# %s
# Pre-push hook: push session logs alongside user's push
# $1 is the remote name (e.g., "origin")
%s
`, entireHookMarker, prePushCmd),
		},
	}
}

// gitHookCommand wraps an invocation in an existence test, so a hook whose
// binary is missing exits cleanly instead of failing the surrounding git
// operation. Every prefix is guarded — there is no unguarded form.
func gitHookCommand(cmdPrefix, args string, warnMissing bool) string {
	invocation := fmt.Sprintf("%s hooks git %s", cmdPrefix, args)
	missingAction := ":"
	if warnMissing {
		missingAction = fmt.Sprintf("printf '%%s\\n' %s >&2 || :", shellQuote(missingEntireGitHookWarning))
	}
	return fmt.Sprintf("if %s; then %s; else %s; fi", gitHookCommandAvailableTest(cmdPrefix), invocation, missingAction)
}

// gitHookCommandAvailableTest returns the shell test that decides whether the
// hook's command can run.
//
// It always returns a test. It used to return ok=false for prefixes it could not
// classify, and gitHookCommand then emitted the invocation unguarded — a path
// that existed only for the removed local-dev launcher (a repo-relative path).
// The prefixes hookCmdPrefix can now produce are bare "entire" or a shell-quoted
// absolute path from os.Executable(), but an odd absolute form (a Windows UNC or
// extended-length path on a network share) would previously have fallen through
// and silently lost the guard, which is the one case where losing it hurts most.
// Defaulting to an executability test keeps the contract unconditional.
func gitHookCommandAvailableTest(cmdPrefix string) string {
	if cmdPrefix == bareEntireHookCmd {
		return "command -v entire >/dev/null 2>&1"
	}
	if isWindowsAbsoluteHookCommand(cmdPrefix) {
		// Git for Windows' sh has no reliable -x for native paths; -f is what
		// distinguishes "binary is there" from "it was uninstalled".
		return fmt.Sprintf("[ -f %s ]", cmdPrefix)
	}
	return fmt.Sprintf("[ -x %s ]", cmdPrefix)
}

func isWindowsAbsoluteHookCommand(cmdPrefix string) bool {
	path := strings.TrimPrefix(cmdPrefix, "'")
	if len(path) < len("C:\\") || path[1] != ':' {
		return false
	}
	driveLetter := path[0]
	if (driveLetter < 'A' || driveLetter > 'Z') && (driveLetter < 'a' || driveLetter > 'z') {
		return false
	}
	return path[2] == '\\' || path[2] == '/'
}

// InstallGitHook installs generic git hooks that delegate to `entire hook` commands.
// These hooks work with any strategy - the strategy is determined at runtime.
// If silent is true, no output is printed (except backup notifications, which always print).
// absolutePath embeds the full binary path in hooks for GUI git clients.
// Returns the number of hooks that were installed (0 if all already up to date).
//
// Hooks always invoke the "entire" binary. Git hooks written by older versions
// in local-dev mode ran a repo-relative launcher script instead; they still
// carry entireHookMarker, so the content comparison below rewrites them to the
// binary form on the next install rather than leaving them pointed at repo
// content.
func InstallGitHook(ctx context.Context, silent, absolutePath bool) (int, error) {
	return installGitHooks(ctx, silent, absolutePath, false)
}

// installGitHooks is InstallGitHook, limited to the hooks that are missing or
// out of date when onlyStale is set (see ReinstallGitHooks).
func installGitHooks(ctx context.Context, silent, absolutePath, onlyStale bool) (int, error) {
	hooksDir, err := GetHooksDir(ctx)
	if err != nil {
		return 0, err
	}

	info, statErr := os.Stat(hooksDir)
	notDir := statErr == nil && !info.IsDir()
	// ENOTDIR: a path component of hooksDir is itself a non-directory
	// (e.g. core.hooksPath=/dev/null/hooks) — same misconfiguration.
	if notDir || errors.Is(statErr, syscall.ENOTDIR) {
		return 0, fmt.Errorf("git resolves the hooks directory to %s, which is not a directory — core.hooksPath is likely set to disable git hooks\n"+
			"Entire requires git hooks to capture sessions. See where it is set with:\n"+
			"  git config --show-origin --get-all core.hooksPath\n"+
			"then unset it (git config --global --unset core.hooksPath) or override for this repo (git config core.hooksPath .git/hooks) and re-run 'entire enable'", hooksDir)
	}

	// Creating a directory is an operation on it from the outside, so this stays
	// a plain os call; the root below is opened on the result.
	if err := os.MkdirAll(hooksDir, 0o755); err != nil { //nolint:gosec // Git hooks require executable permissions
		return 0, fmt.Errorf("failed to create hooks directory: %w", err)
	}

	root, err := hooksRootForInstall(hooksDir)
	if err != nil {
		if errors.Is(err, osroot.ErrSymlinkedPath) {
			return 0, symlinkedHooksDirError(hooksDir, err)
		}
		return 0, fmt.Errorf("failed to open hooks directory %s: %w", hooksDir, err)
	}

	cmdPrefix, err := hookCmdPrefix(absolutePath)
	if err != nil {
		return 0, err
	}
	lockRoot, err := userdirs.CacheRoot()
	if err != nil {
		fmt.Fprintf(stderrWriter, "[entire] Warning: cannot open the git hooks lock directory (%v)\n", err)
		lockRoot = nil // installHooks goes ahead without the lock
	}

	specs := buildHookSpecs(cmdPrefix)
	if onlyStale {
		specs = slices.DeleteFunc(specs, func(spec hookSpec) bool {
			return hookStateIn(root, spec.name) == GitHooksCurrent
		})
	}
	installedCount, err := installHooks(ctx, lockRoot, root, hooksDir, specs, time.Now())
	if err != nil {
		return installedCount, err
	}

	if !silent {
		fmt.Println("✓ Installed git hooks (prepare-commit-msg, commit-msg, post-commit, post-rewrite, pre-push)")
		fmt.Println("  Hooks delegate to the current strategy at runtime")
	}

	return installedCount, nil
}

// installHooks writes specs into root, holding the hooks lock in lockRoot so
// concurrent installs and removals never interleave their moves.
//
// Install runs on enable and at every agent turn, and needed no per-user
// directory before the lock existed, so a lock that cannot be used at all (nil
// lockRoot, or a lock file that will not open) is warned about and skipped, as
// in removeHooks. A lock another Entire process HOLDS still stops it.
func installHooks(ctx context.Context, lockRoot, root *os.Root, hooksDir string, specs []hookSpec, now time.Time) (int, error) {
	release, err := acquireHooksLock(ctx, lockRoot, hooksDir)
	switch {
	case err == nil:
		defer release()
	case errors.Is(err, errHooksLockUnavailable):
		fmt.Fprintf(stderrWriter, "[entire] Warning: %v; installing hooks without it\n", err)
	default:
		return 0, err
	}

	if err := removeLeftoverTemps(root); err != nil {
		return 0, err
	}
	installedCount := 0
	for _, spec := range specs {
		backupName := spec.name + backupSuffix

		if err := reclaimHookFromOtherTools(ctx, root, spec.name); err != nil {
			return installedCount, err
		}

		// Brain's wrapper already runs Entire's hook from its moved copy; see
		// installBehindBrainWrapper.
		n, handled, err := installBehindBrainWrapper(ctx, root, hooksDir, spec)
		installedCount += n
		if err != nil {
			return installedCount, err
		}
		if handled {
			continue
		}

		// Back up existing non-Entire hooks. A symlinked hook is one of those:
		// Entire never installs a link, so it belongs to the user or another
		// tool. Refusing to read through it must not mean quietly replacing it,
		// and the backup keeps the link itself, which the generated chain call
		// then invokes exactly as it would a script.
		//
		// A hook that cannot be classified at all stops the install for that
		// hook rather than being treated as absent; see classifyExistingHook.
		class, classErr := classifyExistingHook(root, spec.name)
		if classErr != nil {
			return installedCount, unclassifiableHookError(hooksDir, spec.name, classErr)
		}
		if class == hookForeign {
			action, older, err := prepareHookBackup(root, spec.name, now)
			if err != nil {
				return installedCount, fmt.Errorf("failed to back up %s: %w", spec.name, err)
			}
			switch action {
			case backupCreated:
				fmt.Fprintf(stderrWriter, "[entire] Your %s hook still runs, after Entire's (moved to %s).\n",
					spec.name, filepath.Join(hooksDir, backupName))
				logging.Info(ctx, "git hook backed up", slog.String("hook", spec.name))
			case backupRotated:
				fmt.Fprintf(stderrWriter, "[entire] %s changed since Entire backed it up. The current version now runs after Entire's; the older copy was kept as %s and no longer runs.\n", spec.name, older)
				logging.Warn(ctx, "git hook backup rotated; the older copy no longer runs", slog.String("hook", spec.name), slog.String("older_copy", older))
			case backupBehindBrain:
				fmt.Fprint(stderrWriter, behindBrainNotice(root, hooksDir, spec.name, older))
				logging.Info(ctx, "git hook backup moved behind entire-brain's wrapper", slog.String("hook", spec.name), slog.String("older_copy", older))
			case backupBrainAgain:
				fmt.Fprint(stderrWriter, brainAgainNotice(root, hooksDir, spec.name, older))
				logging.Info(ctx, "entire-brain's newer wrapper replaced its older one behind Entire's hook", slog.String("hook", spec.name), slog.String("older_copy", older))
			case backupReplacedSame:
			}
		}

		moved, err := refreshMovedEntireHooks(root, spec.name, spec.content, "")
		if err != nil {
			return installedCount, fmt.Errorf("failed to update the copy of Entire's %s hook another tool moved aside: %w", spec.name, err)
		}
		if len(moved) > 0 {
			logging.Info(ctx, "updated moved copies of Entire's git hook", slog.String("hook", spec.name), slog.String("copies", strings.Join(moved, ",")))
		}

		// Chain to the backup, unless it is Entire's own hook, which would call itself.
		content := spec.content
		if hookFileExists(root, backupName) && !carriesEntireMarker(root, backupName) {
			content = generateChainedContent(spec.content, spec.name)
		}

		afterHookBackup(spec.name)
		if !hookUnchanged(root, spec.name, class) {
			return installedCount, fmt.Errorf("%w: %s changed while Entire was installing its hook; "+
				"it was left as it is, so re-run 'entire enable' to back it up and chain to it",
				errHookChangedDuringInstall, filepath.Join(hooksDir, spec.name))
		}

		written, err := writeHookFile(root, spec.name, content)
		if err != nil {
			return installedCount, fmt.Errorf("failed to install %s hook: %w", spec.name, err)
		}
		if written {
			installedCount++
		}
	}
	return installedCount, nil
}

// reclaimHookFromOtherTools takes name back from pre-commit, prek or another
// hook manager that moved Entire's hook aside, telling the user when it did.
func reclaimHookFromOtherTools(ctx context.Context, root *os.Root, name string) error {
	reclaimed, err := reclaimFromPreCommit(root, name)
	if err != nil {
		return fmt.Errorf("failed to take %s back from pre-commit or prek: %w", name, err)
	}
	if reclaimed {
		fmt.Fprintf(stderrWriter, "[entire] pre-commit or prek had moved Entire's %s hook to %s%s; Entire's hook is back and runs that manager's hook after it.\n", name, name, legacySuffix)
		logging.Info(ctx, "git hook reclaimed from pre-commit or prek", slog.String("hook", name))
	}
	wrapped, err := reclaimFromWrappers(root, name)
	if err != nil {
		return fmt.Errorf("failed to take %s back from the hook manager that moved it: %w", name, err)
	}
	if wrapped.changed() {
		var older []string
		if len(wrapped.placeholder) > 0 {
			older = olderCopiesOf(root, name)
		}
		fmt.Fprint(stderrWriter, wrapped.notice(name, older))
		logging.Info(ctx, "git hook reclaimed from a hook manager's wrapper", slog.String("hook", name),
			slog.String("user_hook_copies", strings.Join(wrapped.userHook, ",")),
			slog.String("placeholder_copies", strings.Join(wrapped.placeholder, ",")))
	}
	return nil
}

// installBehindBrainWrapper handles a hook path that holds Brain's wrapper.
// It reports handled=false when spec.name is not Brain's wrapper chained to
// Entire's hook, and the count of hook files it wrote.
//
// Brain's wrapper already runs Entire's hook from its moved copy: write
// Entire's hook there, chained to the user's backup as it would be at
// the hook path, and leave the wrapper alone. Backing the wrapper up to
// .pre-entire would leave the copy orphaned, since Brain's chain is
// relative to $0. Other moved copies are refreshed first: the
// backup the copy chains to may be a wrapper that runs one of them.
//
// The copy itself is only rewritten when it reads Outdated or is exactly
// a hook Entire writes today. In one the user added lines to, only
// Entire's own line is brought up to date: the user's lines are not
// drift (see isPrePushBeforeRefList), and the copy is the only place
// they run.
func installBehindBrainWrapper(ctx context.Context, root *os.Root, hooksDir string, spec hookSpec) (int, bool, error) {
	data, err := osroot.ReadFileNoFollow(root, spec.name)
	if err != nil {
		return 0, false, nil //nolint:nilerr // an unreadable hook path is not Brain's wrapper; the generic install handles it
	}
	copied, ok := brainChainedEntireHook(root, spec.name, string(data))
	if !ok {
		return 0, false, nil
	}
	brainCopy := spec.name + brainBackupSuffix
	moved, err := refreshMovedEntireHooks(root, spec.name, spec.content, brainCopy)
	if err != nil {
		return 0, true, fmt.Errorf("failed to update the copy of Entire's %s hook another tool moved aside: %w", spec.name, err)
	}
	if len(moved) > 0 {
		logging.Info(ctx, "updated moved copies of Entire's git hook", slog.String("hook", spec.name), slog.String("copies", strings.Join(moved, ",")))
	}
	if hookStateIn(root, spec.name) != GitHooksOutdated && !isCurrentPrePushHook(copied) {
		return updateEditedBrainCopy(ctx, root, hooksDir, spec, brainCopy, copied)
	}
	content := spec.content
	if hookFileExists(root, spec.name+backupSuffix) && !carriesEntireMarker(root, spec.name+backupSuffix) {
		content = generateChainedContent(spec.content, spec.name)
	}
	if err := brainCopyUnchanged(root, hooksDir, brainCopy, copied); err != nil {
		return 0, true, err
	}
	written, err := writeHookFile(root, brainCopy, content)
	if err != nil {
		return 0, true, fmt.Errorf("failed to update the copy of Entire's %s hook that entire-brain runs: %w", spec.name, err)
	}
	if !written {
		return 0, true, nil
	}
	logging.Info(ctx, "updated Entire's git hook behind entire-brain's wrapper", slog.String("hook", spec.name), slog.String("copy", brainCopy))
	return 1, true, nil
}

// updateEditedBrainCopy brings only Entire's line up to date in a copy behind
// Brain's wrapper that the user added lines to.
//
// Reached only by `entire enable` and `entire configure`: an agent turn
// reinstalls only hooks that read Outdated, and this copy reads Current.
// Leaving Entire's line as it was would keep an older one that ignores
// Entire's exit status (`|| true`), or another command prefix than the one
// asked for, while the install reports success. A copy that reads Outdated
// (its Entire line runs the removed local-dev launcher) is rewritten whole by
// installBehindBrainWrapper, as on main.
func updateEditedBrainCopy(ctx context.Context, root *os.Root, hooksDir string, spec hookSpec, brainCopy, copied string) (int, bool, error) {
	updated, ok := withCurrentEntireLine(copied, spec.content)
	if !ok {
		fmt.Fprintf(stderrWriter, "[entire] Warning: %s has changes of your own and Entire could not find the one line there that runs it, so Entire's %s hook in it was not updated. To update it, remove your changes from it and re-run 'entire enable'.\n",
			filepath.Join(hooksDir, brainCopy), spec.name)
		logging.Warn(ctx, "left an edited copy of Entire's git hook behind entire-brain's wrapper as it is", slog.String("hook", spec.name), slog.String("copy", brainCopy))
		return 0, true, nil
	}
	// The copy holds the user's own lines, so it keeps the access they gave
	// it: a 0700 copy stays private instead of turning world-readable.
	perm := fs.FileMode(0o755)
	if info, err := root.Lstat(brainCopy); err == nil {
		perm = info.Mode().Perm() | 0o700
	}
	if err := brainCopyUnchanged(root, hooksDir, brainCopy, copied); err != nil {
		return 0, true, err
	}
	written, err := writeHookFileMode(root, brainCopy, updated, perm)
	if err != nil {
		return 0, true, fmt.Errorf("failed to update the copy of Entire's %s hook that entire-brain runs: %w", spec.name, err)
	}
	if !written {
		return 0, true, nil
	}
	fmt.Fprintf(stderrWriter, "[entire] Updated the line that runs Entire in %s; the lines you added there are kept.\n", filepath.Join(hooksDir, brainCopy))
	logging.Info(ctx, "updated Entire's line in an edited copy of its git hook behind entire-brain's wrapper", slog.String("hook", spec.name), slog.String("copy", brainCopy))
	return 1, true, nil
}

// behindBrainNotice tells the user that Entire's hook runs in front of
// entire-brain's wrapper again, and where their own hook went (see
// moveBehindBrainWrapper). A wrapper that cannot run skips the user's hook
// too, as it did while it was at the hook path, so the notice says how to
// make it run; a user hook that cannot run stays skipped, as it was. older
// names the copy of what was already where the user's hook went, if anything.
func behindBrainNotice(root *os.Root, hooksDir, hook, older string) string {
	backup := hook + backupSuffix
	wrapper := filepath.Join(hooksDir, backup)
	behind := filepath.Join(hooksDir, backup+brainBackupSuffix)
	var b strings.Builder
	fmt.Fprintf(&b, "[entire] Entire's %s hook could not run behind entire-brain's, so it runs first again, then entire-brain's (moved to %s), "+
		"then your own %s hook (moved to %s, where entire-brain's hook runs it).\n", hook, wrapper, hook, behind)
	writeBrainSkipped(&b, root, hooksDir, hook)
	if older != "" {
		fmt.Fprintf(&b, "[entire] The hook that was already at %s was kept as %s and no longer runs.\n", behind, filepath.Join(hooksDir, older))
	}
	return b.String()
}

// brainAgainNotice tells the user that Entire's hook runs in front of
// entire-brain's wrapper again after Brain installed its wrapper a second time
// (see brainWrapperBackedUpAgain): the newer wrapper took the older one's place
// behind Entire's hook, and the user's hook, if any, stays where it runs it.
func brainAgainNotice(root *os.Root, hooksDir, hook, older string) string {
	backup := hook + backupSuffix
	var b strings.Builder
	fmt.Fprintf(&b, "[entire] Entire's %s hook could not run behind entire-brain's, so it runs first again, then entire-brain's (moved to %s)",
		hook, filepath.Join(hooksDir, backup))
	if hookFileExists(root, backup+brainBackupSuffix) {
		fmt.Fprintf(&b, ", then your own %s hook (still at %s)", hook, filepath.Join(hooksDir, backup+brainBackupSuffix))
	}
	fmt.Fprintf(&b, ". entire-brain's older hook was kept as %s and no longer runs.\n", filepath.Join(hooksDir, older))
	writeBrainSkipped(&b, root, hooksDir, hook)
	return b.String()
}

// writeBrainSkipped adds what stays skipped behind entire-brain's wrapper
// backed up in <hook>.pre-entire: a wrapper that cannot run skips the user's
// hook too, as it did at the hook path, so it says how to make it run; a user
// hook that cannot run stays skipped, as it was.
func writeBrainSkipped(b *strings.Builder, root *os.Root, hooksDir, hook string) {
	backup := hook + backupSuffix
	if !isRunnableHookFile(root, backup) {
		fmt.Fprintf(b, "[entire] entire-brain's hook is not executable, so it is skipped, and so is the hook behind it. To run it again: chmod +x %s\n",
			ShellQuoteForDisplay(filepath.Join(hooksDir, backup)))
	}
	if behind := backup + brainBackupSuffix; hookFileExists(root, behind) && !isRunnableHookFile(root, behind) {
		fmt.Fprintf(b, "[entire] Your own %s hook is not executable, so it is skipped too, as it was before.\n", hook)
	}
}

// brainCopyUnchanged reports an error when the copy Brain runs is no longer
// what install read and classified, as hookUnchanged does for the hook path:
// another tool replaced it while Entire was installing, so it is left as it is.
func brainCopyUnchanged(root *os.Root, hooksDir, brainCopy, read string) error {
	afterHookBackup(brainCopy)
	data, err := osroot.ReadFileNoFollow(root, brainCopy)
	if err == nil && string(data) == read {
		return nil
	}
	return fmt.Errorf("%w: %s changed while Entire was updating it; "+
		"it was left as it is, so re-run 'entire enable' to update it",
		errHookChangedDuringInstall, filepath.Join(hooksDir, brainCopy))
}

// writeHookFile writes a hook file if it doesn't exist or has different content.
// Returns true if the file was written, false if it already had the same content.
//
// The write is a temp-file-and-rename rather than an in-place truncate, because
// a rename REPLACES a symlink sitting at the hook path instead of writing
// through it to whatever it names. (osroot.OpenFileNoFollow is the wrong tool
// here: it rejects O_TRUNC by design, precisely so that truncating writes go
// through an atomic rename like this one.) The 0o755 is applied to the temp file
// before the rename, so the hook lands executable regardless of umask.
func writeHookFile(root *os.Root, name, content string) (bool, error) {
	// Git hooks must be executable (0o755)
	return writeHookFileMode(root, name, content, 0o755)
}

// writeHookFileMode is writeHookFile with the mode the written file gets.
func writeHookFileMode(root *os.Root, name, content string, perm fs.FileMode) (bool, error) {
	// Check if file already exists with same content
	existing, err := osroot.ReadFileNoFollow(root, name)
	if err == nil && string(existing) == content {
		return false, nil // Already up to date
	}

	if err := jsonutil.WriteFileAtomicIn(root, name, []byte(content), perm); err != nil {
		return false, fmt.Errorf("failed to write hook file %s: %w", name, err)
	}
	return true, nil
}

// RemoveGitHook removes all Entire CLI git hooks from the repository.
// If a .pre-entire backup exists, it is restored.
// Returns the number of hooks removed.
func RemoveGitHook(ctx context.Context) (int, error) {
	res, err := RemoveGitHookDetailed(ctx)
	return res.Removed, err
}

// GitHookRemoval reports what RemoveGitHookDetailed did.
type GitHookRemoval struct {
	// Removed is the number of Entire hooks removed.
	Removed int
	// Restored names the hooks whose .pre-entire backup was put back.
	Restored []string
	// Older names the rotated copies (<hook>.pre-entire.<timestamp>) left in
	// place: they no longer run, and uninstall does not delete user files.
	Older []string
}

// RemoveGitHookDetailed is RemoveGitHook, also reporting which backups were
// restored, for the caller to show the user.
func RemoveGitHookDetailed(ctx context.Context) (GitHookRemoval, error) {
	hooksDir, err := GetHooksDir(ctx)
	if err != nil {
		return GitHookRemoval{}, err
	}

	// ForRemoval: uninstall must be able to finish on a repo install refused.
	// See hooksRootForRemoval for why following the link is safe here and not
	// in InstallGitHook.
	root, err := hooksRootForRemoval(hooksDir)
	if err != nil {
		if os.IsNotExist(err) {
			return GitHookRemoval{}, nil // no hooks directory, so nothing of ours in it
		}
		return GitHookRemoval{}, fmt.Errorf("failed to open hooks directory %s: %w", hooksDir, err)
	}

	lockRoot, err := userdirs.CacheRoot()
	if err != nil {
		fmt.Fprintf(stderrWriter, "[entire] Warning: cannot open the git hooks lock directory (%v)\n", err)
		lockRoot = nil // removeHooks goes ahead without the lock
	}
	return removeHooks(ctx, lockRoot, root, hooksDir, restoreMovedHooks)
}

// removeHooks is RemoveGitHookDetailed on an opened hooks root, under the hooks
// lock. restore is restoreMovedHooks; tests pass a failing one.
//
// Uninstall is cleanup and must finish, so a lock that cannot be used at all
// (nil lockRoot, or a lock file that will not open) is warned about and
// skipped. A lock another Entire process HOLDS still stops it: going ahead
// would interleave with the moves the lock serializes, and a retry succeeds.
func removeHooks(ctx context.Context, lockRoot, root *os.Root, hooksDir string, restore func(*os.Root, string) error) (GitHookRemoval, error) {
	release, err := acquireHooksLock(ctx, lockRoot, hooksDir)
	switch {
	case err == nil:
		defer release()
	case errors.Is(err, errHooksLockUnavailable):
		fmt.Fprintf(stderrWriter, "[entire] Warning: %v; removing hooks without it\n", err)
	default:
		return GitHookRemoval{}, err
	}

	var res GitHookRemoval
	var removeErrors []string

	for _, hook := range gitHookNames {
		backupName := hook + backupSuffix

		// Remove the hook if it contains our marker. A symlink at the path is
		// present but never ours, so it is left alone and, like any other
		// foreign hook, blocks the backup from being restored over it.
		//
		// A hook that cannot be read is treated as present-and-not-ours, which
		// is the safe direction on this path too: classifying it as absent let
		// the backup be renamed OVER it below, destroying it exactly as the
		// install did. Warn and leave both files alone -- uninstall is cleanup
		// and must still finish, so this is not an error.
		class, classErr := classifyExistingHook(root, hook)
		if classErr != nil {
			fmt.Fprintf(os.Stderr, "[entire] Warning: cannot read %s to tell whether it is Entire's (%v); leaving it and any %s%s backup in place\n",
				hook, classErr, hook, backupSuffix)
			continue
		}
		hookIsOurs := class == hookOurs
		hookExists := class != hookAbsent

		if err := restore(root, hook); err != nil {
			removeErrors = append(removeErrors, fmt.Sprintf("restore copies of %s: %v", hook, err))
			continue // leave this hook's files as they are, so a retry can finish
		}
		// pre-commit reinstalled over Entire's hook: its wrapper is at the path
		// and an identical copy in the backup is redundant.
		if class == hookForeign && sameHookFile(root, hook, backupName) {
			if err := root.Remove(backupName); err != nil {
				removeErrors = append(removeErrors, fmt.Sprintf("%s: %v", backupName, err))
			}
		}

		if hookIsOurs {
			if err := osroot.RemoveNoSymlinks(root, hook); err != nil {
				removeErrors = append(removeErrors, fmt.Sprintf("%s: %v", hook, err))
				continue
			}
			res.Removed++
		}

		if err := restoreHookBackup(root, hook, hookExists && !hookIsOurs, &res); err != nil {
			removeErrors = append(removeErrors, err.Error())
		}
	}

	if older, err := olderHookCopies(root); err == nil {
		res.Older = older
	}
	if len(removeErrors) > 0 {
		return res, fmt.Errorf("failed to remove hooks: %s", strings.Join(removeErrors, "; "))
	}
	return res, nil
}

// restoreHookBackup puts hook's .pre-entire backup back at hook for
// removeHooks, recording it in res, unless foreign: a non-Entire hook is
// there, which the backup must not overwrite. Once entire-brain's wrapper is
// back at hook, put back here or installed again by Brain (removeHooks has
// then dropped its redundant backup), the user's hook a re-wrap kept behind
// it has only its new name left.
func restoreHookBackup(root *os.Root, hook string, foreign bool, res *GitHookRemoval) error {
	backupName := hook + backupSuffix
	if hookFileExists(root, backupName) {
		if foreign {
			fmt.Fprintf(stderrWriter, "[entire] Warning: %s was modified since install; backup %s%s left in place\n", hook, hook, backupSuffix)
			return nil
		}
		if err := root.Rename(backupName, hook); err != nil {
			return fmt.Errorf("restore %s%s: %w", hook, backupSuffix, err)
		}
		res.Restored = append(res.Restored, hook)
	}
	if err := dropUserHookBehindBrainWrapper(root, hook); err != nil {
		return fmt.Errorf("%s%s%s: %w", hook, backupSuffix, brainMovedSuffix, err)
	}
	return nil
}

// generateChainedContent appends a chain call to the base hook content,
// so the pre-existing hook (backed up to .pre-entire) is called after our hook.
func generateChainedContent(baseContent, hookName string) string {
	if hookName == postRewriteHook {
		return generatePostRewriteChainedContent(baseContent)
	}
	if hookName == prePushHook {
		// pre-push is the one hook whose failure must stop git (an OPF decline;
		// see buildHookSpecs). The script's exit status is its last command's,
		// so without this a succeeding chained hook would let the push through.
		baseContent += "_entire_status=$?\nif [ \"$_entire_status\" -ne 0 ]; then exit \"$_entire_status\"; fi\n"
	}

	return baseContent + chainCall(hookName, "")
}

// chainCall runs <hook>.pre-entire, with stdin as redirect gives it. When
// pre-commit's or prek's wrapper ran this hook as <hook>.legacy and is itself
// the backup, calling it again would trip that manager's migration-mode guard, so
// the user's hook Entire kept for .legacy (see reclaimFromPreCommit) runs
// instead.
//
// The chain also sets a per-hook guard before calling out and skips it when the
// guard is already set. Any other hook manager that moves Entire's hook aside
// and runs it from its own wrapper becomes the backup on the next install, so
// without the guard Entire -> wrapper -> Entire -> ... never ends. The cost: a
// git command run by the chained hook does not chain that same hook again.
func chainCall(hookName, redirect string) string {
	backup := hookName + backupSuffix
	keep := hookName + keepSuffix
	guard := "ENTIRE_CHAINING_" + strings.ToUpper(strings.ReplaceAll(hookName, "-", "_"))
	return fmt.Sprintf(`%s
_entire_hook_dir="$(dirname "$0")"
if [ -z "${%s:-}" ]; then
    %s=1
    export %s
    if { [ -n "${PRE_COMMIT_RUNNING_LEGACY:-}" ] && grep -q '^%s' "$_entire_hook_dir/%s" 2>/dev/null; } ||
        { [ -n "${PREK_RUNNING_LEGACY:-}" ] && grep -q '^%s' "$_entire_hook_dir/%s" 2>/dev/null; }; then
        if [ -x "$_entire_hook_dir/%s" ]; then
            "$_entire_hook_dir/%s" "$@"%s
        fi
    elif [ -x "$_entire_hook_dir/%s" ]; then
        "$_entire_hook_dir/%s" "$@"%s
    fi
fi
`, chainComment, guard, guard, guard, preCommitHeader, backup, prekHeader, backup, keep, keep, redirect, backup, backup, redirect)
}

func generatePostRewriteChainedContent(baseContent string) string {
	const original = `hooks git post-rewrite "$1" 2>/dev/null || true`
	const replacement = `hooks git post-rewrite "$1" < "$_entire_stdin" 2>/dev/null || true`

	replayPrefix := `#!/bin/sh
_entire_stdin="$(mktemp "${TMPDIR:-/tmp}/entire-post-rewrite.XXXXXX")"
cat > "$_entire_stdin"
trap 'rm -f "$_entire_stdin"' EXIT
`

	body := strings.TrimPrefix(baseContent, "#!/bin/sh\n")
	body = strings.Replace(body, original, replacement, 1)

	return replayPrefix + body + "\n" + chainCall(postRewriteHook, ` < "$_entire_stdin"`)
}

// PrePushStdinRefsEnv, set to 1, tells `entire hooks git pre-push` to read the
// refs being pushed from stdin. Set to 0, it says the hook line could not save
// them, which is not the same as an old hook that never passes them. It is an environment variable rather than a
// flag so that an older entire binary run by a newer script (a downgrade, or a
// second install earlier on PATH) ignores it instead of failing every push.
// prePushHookLine sets it. Entire's own script from before it is outdated (see
// isPrePushBeforeRefList); any other line without it, such as a hand-copied
// hook-manager line or a hook the user edited, is left as it is.
const PrePushStdinRefsEnv = "ENTIRE_PRE_PUSH_STDIN_REFS"

// prePushRefsNotSavedMessage is what the pre-push line prints when it stops a
// push whose ref list it read but could not save.
const prePushRefsNotSavedMessage = "[entire] could not save git's pre-push ref list (is TMPDIR full?); stopping the push so the hooks after Entire don't run without it"

// prePushHookLine is the pre-push invocation, as one line so a hook manager
// such as Husky can paste it into a script with other commands. Entire reads
// git's ref list from stdin (PrePushStdinRefsEnv), and so does whatever runs
// after it, typically `git lfs pre-push`. The line therefore saves the list,
// gives Entire the copy, and points the script's stdin back at the copy for
// the commands after it. Entire's failure ends the script there: a later
// command's exit status must not decide the push and lose an abort from Entire.
//
// When the temp file cannot be created, nothing has read git's stdin yet, so
// Entire runs without the list and is told why (PrePushStdinRefsEnv=0). When writing it fails,
// cat has already consumed stdin, so the commands after Entire would get an
// empty list (for `git lfs pre-push`, a push without its objects); the push
// stops instead.
//
// There is no trap to remove the copy if the push is interrupted: a hook
// manager pastes this line into its own script, where a trap would replace the
// script's. A leftover copy holds only ref names and commit IDs.
func prePushHookLine(cmdPrefix string) string {
	withRefs := fmt.Sprintf(`%s=1 %s hooks git pre-push "$1" < "$_entire_refs"`, PrePushStdinRefsEnv, cmdPrefix)
	withoutRefs := fmt.Sprintf(`%s=0 %s hooks git pre-push "$1" < /dev/null`, PrePushStdinRefsEnv, cmdPrefix)
	// Without Entire installed the line does nothing, stdin included.
	return fmt.Sprintf(`if %s; then `, gitHookCommandAvailableTest(cmdPrefix)) +
		`if _entire_refs="$(mktemp "${TMPDIR:-/tmp}/entire-pre-push.XXXXXX" 2>/dev/null)"; then ` +
		`if cat > "$_entire_refs"; then ` +
		withRefs + ` || { _entire_status=$?; rm -f "$_entire_refs"; exit "$_entire_status"; }; ` +
		`exec < "$_entire_refs"; rm -f "$_entire_refs"; ` +
		`else rm -f "$_entire_refs"; ` +
		`printf '%s\n' ` + shellQuote(prePushRefsNotSavedMessage) + ` >&2; exit 1; fi; ` +
		`else ` + withoutRefs + ` || exit $?; fi; fi`
}

// hookCmdPrefix returns the command prefix for hook scripts and warning messages.
// When absolutePath is true, resolves the full binary path via os.Executable()
// and returns an error if resolution fails. This is needed for GUI git clients
// (Xcode, Tower, etc.) that don't source shell profiles.
//
// The prefix always names a binary outside the repository — either bare
// "entire" resolved through PATH or an absolute path inlined at install time.
// Never derive it from repository content: a repo-relative prefix lets whatever
// the working tree contains run on every git operation.
func hookCmdPrefix(absolutePath bool) (string, error) {
	if absolutePath {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("--absolute-git-hook-path: failed to resolve binary path: %w", err)
		}
		resolved, err := resolveHookExePath(exe, filepath.EvalSymlinks, runtime.GOOS)
		if err != nil {
			return "", err
		}
		return shellQuote(resolved), nil
	}
	return bareEntireHookCmd, nil
}

// resolveHookExePath resolves exe through symlinks for embedding as an absolute
// path in a git hook. On Windows, filepath.EvalSymlinks can fail when a path
// component is an NTFS directory junction rather than a plain symlink — notably
// Scoop's `…\scoop\apps\<app>\current\` junction, which yields "The system
// cannot find the path specified" (issue #1424). The unresolved os.Executable()
// path is itself a valid, launchable absolute path (and on Scoop the stable
// `current\` junction path is actually preferable, since it survives version
// updates that repoint the junction), so on Windows we fall back to it rather
// than failing the hook install outright. Off Windows, an EvalSymlinks failure
// is unexpected and still surfaced as an error.
func resolveHookExePath(exe string, evalSymlinks func(string) (string, error), goos string) (string, error) {
	resolved, err := evalSymlinks(exe)
	if err != nil {
		if goos == "windows" {
			return exe, nil
		}
		return "", fmt.Errorf("--absolute-git-hook-path: failed to resolve symlinks for %s: %w", exe, err)
	}
	return resolved, nil
}

// shellQuote wraps a string in single quotes for safe use in #!/bin/sh scripts.
// Handles paths containing spaces, apostrophes, or other shell metacharacters
// (e.g., /Users/John O'Brien/bin/entire).
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// hookSettingsFromConfig loads hook-related settings from .entire/settings.json.
// Returns absoluteHookPath. On error, it defaults to false.
func hookSettingsFromConfig(ctx context.Context) (absoluteHookPath bool) {
	s, err := settings.Load(ctx)
	if err != nil {
		return false
	}
	return s.AbsoluteGitHookPath
}
