package strategy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	// upgradeTrunkChain is set when the installed hook was stale only through
	// an outdated Trunk chain. installHooks then checks the hook again under
	// the hooks lock and replaces just that chain, so lines the user added to
	// Entire's hook survive the upgrade.
	upgradeTrunkChain bool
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
	// longer write: a hook that still runs Entire from the working tree, an old
	// pre-push that does not pass git's ref list, or a chain to Trunk's launcher
	// that still executes it under the backup's name or needs grep to avoid that.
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
// is present but in a shape we no longer write — a removed local-dev launcher,
// an old pre-push, or a Trunk chain that would still misroute the launcher —
// reads Outdated, not Current, so EnsureSetup reinstalls it rather than leaving
// a broken hook in place.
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
	state, _ := classifyEntireHook(root, hook)
	return state
}

// classifyEntireHook is hookStateIn, and also returns the outdated Trunk chain
// block when that block is the only thing stale in the hook, so
// ReinstallGitHooks can replace just the block.
func classifyEntireHook(root *os.Root, hook string) (GitHookState, string) {
	// NoFollow: a hook that is a symlink is not one Entire wrote, whatever is at
	// the far end. Reporting Absent is what sends EnsureSetup to InstallGitHook,
	// which backs the link up and chains to it.
	data, err := osroot.ReadFileNoFollow(root, hook)
	if err != nil {
		return GitHooksAbsent, ""
	}
	return classifyEntireHookContent(root, hook, string(data))
}

// classifyEntireHookContent is classifyEntireHook for content already read
// from hook.
func classifyEntireHookContent(root *os.Root, hook, content string) (GitHookState, string) {
	if !strings.Contains(content, entireHookMarker) {
		return GitHooksAbsent, ""
	}
	if entireHookLineRunsFromWorkingTree(content) {
		return GitHooksOutdated, ""
	}
	if hook == prePushHook && isPrePushBeforeRefList(content) {
		// Predates passing git's ref list to Entire.
		return GitHooksOutdated, ""
	}
	if block := outdatedTrunkChain(root, hook, content); block != "" {
		return GitHooksOutdated, block
	}
	return GitHooksCurrent, ""
}

// outdatedTrunkChain returns the chain block in content that an earlier
// version wrote and that runs Trunk's launcher wrongly, when <hook>.pre-entire
// is Trunk's launcher; otherwise "". Those chains either execute the launcher
// as <hook>.pre-entire, which Trunk refuses with exit 2, aborting the commit
// or push, or need grep on PATH to avoid that.
//
// The check is Trunk-specific and only reads the backup for a hook that holds
// one of those blocks exactly as generated, once. A chain that is not Trunk's,
// or one the user changed by hand (say, to source the backup themselves),
// stays Current. Lines the user added outside the block are kept:
// ReinstallGitHooks replaces only the block (see trunkChainUpgrade).
func outdatedTrunkChain(root *os.Root, hook, content string) string {
	for _, block := range legacyTrunkChainCalls(hook) {
		if strings.Count(content, block) != 1 {
			continue
		}
		if backupHasTrunkCallback(root, hook) {
			return block
		}
		return ""
	}
	return ""
}

// legacyTrunkChainCalls are the chain blocks earlier versions wrote for hook.
// They differ from chainCall in the branch that runs the backup outside a hook
// manager's legacy pass: the first two execute the backup directly, the last
// identifies Trunk's launcher with grep -qxF. Releases before prek's wrapper
// was recognised also test only pre-commit's legacy pass; later ones test
// both, as chainCall does.
func legacyTrunkChainCalls(hook string) []string {
	redirect := chainRedirect(hook)
	backup := hook + backupSuffix
	direct := preSourcingBackupCall(backup) + redirect + "\n"
	return []string{
		chainCallWithLegacyPass(hook, redirect, preCommitOnlyLegacyPassTest(backup), direct),
		chainCallWith(hook, redirect, direct),
		chainCallWith(hook, redirect, regularExecutableBackup(backup)+grepTrunkProbe(backup)+"\n"+sourceOrRunBackup(hook, redirect)),
	}
}

// preSourcingBackupCall is the branch chainCall wrote before it sourced
// Trunk's launcher, exactly as generated: the elif that executes the backup
// directly, without its redirect.
func preSourcingBackupCall(backup string) string {
	return fmt.Sprintf("    elif [ -x \"$_entire_hook_dir/%[1]s\" ]; then\n        \"$_entire_hook_dir/%[1]s\" \"$@\"", backup)
}

// grepTrunkProbe is the line the grep-based chain used to identify Trunk's
// launcher, exactly as generated.
func grepTrunkProbe(backup string) string {
	return "        if grep -qxF " + shellQuote(trunkHookCallback) + ` "$_entire_hook_dir/` + backup + `" 2>/dev/null; then`
}

// trunkChainUpgrade reads hook again, under the hooks lock, and returns what
// installHooks should write to upgrade its Trunk chain: the hook with its
// outdated chain block replaced by the current chain and every other line
// kept, or the hook unchanged when it is already Current, as when another
// setup upgraded it first. It reports false when the hook is now stale for
// another reason, and installHooks then writes the hook it generates.
func trunkChainUpgrade(root *os.Root, hook string) (string, bool) {
	data, err := osroot.ReadFileNoFollow(root, hook)
	if err != nil {
		return "", false
	}
	content := string(data)
	state, block := classifyEntireHookContent(root, hook, content)
	switch {
	case block != "":
		return strings.Replace(content, block, chainCall(hook, chainRedirect(hook)), 1), true
	case state == GitHooksCurrent:
		return content, true
	}
	return "", false
}

// maxTrunkCallbackBackup is well above Trunk's launcher (about 1.5KiB) and
// bounds the classification read so a huge or growing file cannot exhaust
// memory during CheckGitHookState.
const maxTrunkCallbackBackup = 1 << 20

// backupHasTrunkCallback reports whether <hook>.pre-entire contains
// trunkHookCallback as a whole line, the same match the chain uses. Only a
// regular file in the hooks directory is read, through the root and
// no-follow. A symlinked backup is not followed, since git hooks are not a
// symlink exception; that install keeps the old chain until entire enable
// rewrites every hook. A FIFO or device is not read either, so it cannot hang
// an agent-turn setup check.
func backupHasTrunkCallback(root *os.Root, hook string) bool {
	name := hook + backupSuffix
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxTrunkCallbackBackup {
		return false
	}
	f, err := osroot.OpenNoFollow(root, name)
	if err != nil {
		return false
	}
	defer f.Close()
	return fileHasTrunkCallback(f)
}

func fileHasTrunkCallback(f *os.File) bool {
	data, err := io.ReadAll(io.LimitReader(f, maxTrunkCallbackBackup+1))
	if err != nil || int64(len(data)) > maxTrunkCallbackBackup {
		return false
	}
	return linesContainTrunkCallback(data)
}

func linesContainTrunkCallback(data []byte) bool {
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == trunkHookCallback {
			return true
		}
	}
	return false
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
		specs = staleHookSpecs(root, specs)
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
// staleHookSpecs keeps the specs whose installed hooks are not Current. A
// hook that is stale only through an outdated Trunk chain keeps the rest of
// its file: its spec is marked, and installHooks replaces just the chain.
func staleHookSpecs(root *os.Root, specs []hookSpec) []hookSpec {
	stale := make([]hookSpec, 0, len(specs))
	for _, spec := range specs {
		state, block := classifyEntireHook(root, spec.name)
		if state == GitHooksCurrent {
			continue
		}
		spec.upgradeTrunkChain = block != ""
		stale = append(stale, spec)
	}
	return stale
}

// installedHookContent is the hook installHooks writes for spec: the
// installed hook with only its outdated Trunk chain replaced when spec is
// marked for that, else spec's hook chained to the backup, unless the backup
// is Entire's own hook, which would call itself.
func installedHookContent(root *os.Root, spec hookSpec) string {
	if spec.upgradeTrunkChain {
		if content, ok := trunkChainUpgrade(root, spec.name); ok {
			return content
		}
	}
	backupName := spec.name + backupSuffix
	if hookFileExists(root, backupName) && !carriesEntireMarker(root, backupName) {
		return generateChainedContent(spec.content, spec.name)
	}
	return spec.content
}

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

		reclaimed, err := reclaimFromPreCommit(root, spec.name)
		if err != nil {
			return installedCount, fmt.Errorf("failed to take %s back from pre-commit or prek: %w", spec.name, err)
		}
		if reclaimed {
			fmt.Fprintf(stderrWriter, "[entire] pre-commit or prek had moved Entire's %s hook to %s%s; Entire's hook is back and runs that manager's hook after it.\n", spec.name, spec.name, legacySuffix)
			logging.Info(ctx, "git hook reclaimed from pre-commit or prek", slog.String("hook", spec.name))
		}
		wrapped, err := reclaimFromWrappers(root, spec.name)
		if err != nil {
			return installedCount, fmt.Errorf("failed to take %s back from the hook manager that moved it: %w", spec.name, err)
		}
		if wrapped.changed() {
			var older []string
			if len(wrapped.placeholder) > 0 {
				older = olderCopiesOf(root, spec.name)
			}
			fmt.Fprint(stderrWriter, wrapped.notice(spec.name, older))
			logging.Info(ctx, "git hook reclaimed from a hook manager's wrapper", slog.String("hook", spec.name),
				slog.String("user_hook_copies", strings.Join(wrapped.userHook, ",")),
				slog.String("placeholder_copies", strings.Join(wrapped.placeholder, ",")))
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
			case backupReplacedSame:
			}
		}

		moved, err := refreshMovedEntireHooks(root, spec.name, spec.content)
		if err != nil {
			return installedCount, fmt.Errorf("failed to update the copy of Entire's %s hook another tool moved aside: %w", spec.name, err)
		}
		if len(moved) > 0 {
			logging.Info(ctx, "updated moved copies of Entire's git hook", slog.String("hook", spec.name), slog.String("copies", strings.Join(moved, ",")))
		}

		content := installedHookContent(root, spec)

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
	// Check if file already exists with same content
	existing, err := osroot.ReadFileNoFollow(root, name)
	if err == nil && string(existing) == content {
		return false, nil // Already up to date
	}

	// Git hooks must be executable (0o755)
	if err := jsonutil.WriteFileAtomicIn(root, name, []byte(content), 0o755); err != nil {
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

		// Restore .pre-entire backup if it exists
		if hookFileExists(root, backupName) {
			if hookExists && !hookIsOurs {
				// A non-Entire hook is present — don't overwrite it with the backup
				fmt.Fprintf(stderrWriter, "[entire] Warning: %s was modified since install; backup %s%s left in place\n", hook, hook, backupSuffix)
			} else {
				if err := root.Rename(backupName, hook); err != nil {
					removeErrors = append(removeErrors, fmt.Sprintf("restore %s%s: %v", hook, backupSuffix, err))
				} else {
					res.Restored = append(res.Restored, hook)
				}
			}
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
//
// A backup that is Trunk's launcher is sourced rather than executed; see
// trunkHookCallback. The chain only runs a regular executable (or a link to
// one): an executable FIFO passes [ -x ], and on macOS exec of that FIFO
// blocks waiting for a writer, hanging the commit or push. The same [ -f ]
// check keeps the launcher probe from opening the FIFO. The launcher is
// identified by a whole-line comparison in /bin/bash, not grep, so a PATH
// that lacks grep cannot fall through to executing it as <hook>.pre-entire.
// The scan reads at most 64KiB (Trunk's launcher is under 2KiB) so a compiled
// or otherwise large backup is not read to EOF before it runs.
func chainCall(hookName, redirect string) string {
	backup := hookName + backupSuffix
	return chainCallWith(hookName, redirect, regularExecutableBackup(backup)+`        if /bin/bash --norc -c 'LC_ALL=C IFS= read -r -d "" -n 65536 _entire_data < "$1" || true
            _entire_nl="
"
            if [ "${#_entire_data}" -eq 65536 ]; then
                case "$_entire_data" in
                *"$_entire_nl") ;;
                *"$_entire_nl"*) _entire_data="${_entire_data%"$_entire_nl"*}" ;;
                *) exit 1 ;;
                esac
            fi
            while IFS= read -r _entire_line || [ -n "$_entire_line" ]; do
                if [ "$_entire_line" = "$2" ]; then
                    exit 0
                fi
            done <<< "$_entire_data"
            exit 1' bash "$_entire_hook_dir/`+backup+`" `+shellQuote(trunkHookCallback)+`; then
`+sourceOrRunBackup(hookName, redirect))
}

// chainCallWith is the chain block with branch as the elif that runs the
// backup outside a hook manager's legacy pass. Earlier versions differ from
// chainCall in that branch, and before prek's wrapper was recognised also in
// the legacy-pass test; see legacyTrunkChainCalls.
func chainCallWith(hookName, redirect, branch string) string {
	return chainCallWithLegacyPass(hookName, redirect, legacyPassTest(hookName+backupSuffix), branch)
}

// chainCallWithLegacyPass is chainCallWith with pass as the test that sends
// the chain to the hook Entire kept for .legacy.
func chainCallWithLegacyPass(hookName, redirect, pass, branch string) string {
	keep := hookName + keepSuffix
	guard := "ENTIRE_CHAINING_" + strings.ToUpper(strings.ReplaceAll(hookName, "-", "_"))
	return fmt.Sprintf(`%s
_entire_hook_dir="$(dirname "$0")"
if [ -z "${%s:-}" ]; then
    %s=1
    export %s
    if %s; then
        if [ -x "$_entire_hook_dir/%s" ]; then
            "$_entire_hook_dir/%s" "$@"%s
        fi
%s    fi
fi
`, chainComment, guard, guard, guard, pass, keep, keep, redirect, branch)
}

// legacyPassTest is true when pre-commit's or prek's wrapper is running this
// hook as <hook>.legacy and is itself the backup.
func legacyPassTest(backup string) string {
	return fmt.Sprintf(`{ [ -n "${PRE_COMMIT_RUNNING_LEGACY:-}" ] && grep -q '^%s' "$_entire_hook_dir/%s" 2>/dev/null; } ||
        { [ -n "${PREK_RUNNING_LEGACY:-}" ] && grep -q '^%s' "$_entire_hook_dir/%s" 2>/dev/null; }`, preCommitHeader, backup, prekHeader, backup)
}

// preCommitOnlyLegacyPassTest is legacyPassTest as the chain wrote it before
// it recognised prek's wrapper, exactly as generated.
func preCommitOnlyLegacyPassTest(backup string) string {
	return fmt.Sprintf(`[ -n "${PRE_COMMIT_RUNNING_LEGACY:-}" ] && grep -q '^%s' "$_entire_hook_dir/%s" 2>/dev/null`, preCommitHeader, backup)
}

// regularExecutableBackup opens the branch that runs the backup, entered only
// for a regular executable file, so an executable FIFO cannot hang the hook.
func regularExecutableBackup(backup string) string {
	return fmt.Sprintf("    elif [ -f \"$_entire_hook_dir/%[1]s\" ] && [ -x \"$_entire_hook_dir/%[1]s\" ]; then\n", backup)
}

// sourceOrRunBackup closes the branch that runs the backup: Trunk's launcher
// is sourced under the hook's own name, and any other backup runs as its own
// program.
func sourceOrRunBackup(hookName, redirect string) string {
	backup := hookName + backupSuffix
	return fmt.Sprintf(`            /bin/bash --norc -c '_entire_saved_hook=$1; shift; . "$_entire_saved_hook"' "$_entire_hook_dir/%s" "$_entire_hook_dir/%s" "$@"%s
        else
            "$_entire_hook_dir/%s" "$@"%s
        fi
`, hookName, backup, redirect, backup, redirect)
}

// trunkHookCallback is the last line of the launcher Trunk writes for every git
// hook it manages. The launcher tells Trunk which hook is running by its own
// file name (${0##*/}), and finds Trunk's tools in the parent of the directory
// it runs from (dirname "${BASH_SOURCE[0]}"/..).
//
// Executed as <hook>.pre-entire, it asks Trunk for a callback of that name,
// which Trunk refuses with exit 2, aborting the commit or push. A link named
// <hook> in another directory would fix the name but not the directory. So the
// chain sources the launcher with $0 set to the hook's own path, in the
// /bin/bash --norc its #! names (not bash from PATH, which a GUI git client may
// not have): ${0##*/} is <hook>, BASH_SOURCE still names the backup in the
// hooks directory, and the exit status and EXIT trap stay the launcher's.
//
// Only a backup with this exact line is sourced. Any other may be another
// language or depend on its own path, so it is executed as before.
const trunkHookCallback = `TRUNK_LAUNCHER_QUIET=true "${trunk}" git-hooks callback "${0##*/}" -- "$@"`

// chainRedirect is what hook's chain feeds the backup on stdin: post-rewrite
// replays the stdin it saved, and every other hook passes its own through.
func chainRedirect(hook string) string {
	if hook == postRewriteHook {
		return ` < "$_entire_stdin"`
	}
	return ""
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

	return replayPrefix + body + "\n" + chainCall(postRewriteHook, chainRedirect(postRewriteHook))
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
