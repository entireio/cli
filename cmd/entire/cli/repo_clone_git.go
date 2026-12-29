package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/telemetry"
)

// cloneRemoteName is the remote a clone sets up, as `git clone` names it by
// default.
const cloneRemoteName = "origin"

// gitRemoteAddVerb is the subcommand of `git remote add`. It is a constant
// because goconst counts the "add" literal across the package.
const gitRemoteAddVerb = "add"

// gitDirName is the repository directory inside a clone's working tree.
const gitDirName = ".git"

// cloneExcludedRefspec keeps the checkpoints branch out of a clone and out of
// every later `git fetch origin`. Entire fetches checkpoint history itself, with
// explicit refspecs that a configured negative refspec does not block, so the
// working clone never needs it.
const cloneExcludedRefspec = "^refs/heads/" + paths.MetadataBranchName

// cloneMinGitMajor and cloneMinGitMinor are the oldest git a clone supports.
// Negative refspecs need 2.29. The floor is 2.39 so that the oldest git still
// shipped by supported distributions, such as Debian bookworm, is the one tested.
const (
	cloneMinGitMajor = 2
	cloneMinGitMinor = 39
)

// runGitClone clones cloneURL into targetDir without the checkpoints branch.
//
// `git clone` cannot do this: it ignores negative refspecs during its initial
// fetch, so the branch and its objects would be downloaded anyway. Instead it
// initialises the repository, configures the remote with the exclusion, fetches
// once and checks out the remote's default branch.
//
// The children's stdio is wired through so git-remote-entire's auth prompts and
// fetch progress reach the user. Failures of git itself are wrapped as a
// SilentError: git already printed its own diagnostics.
func runGitClone(ctx context.Context, cmd *cobra.Command, cloneURL, targetDir string) error {
	if err := checkCloneGitVersion(telemetry.GitVersion(ctx)); err != nil {
		return err
	}
	if targetDir == "" {
		dir, err := cloneTargetDir(cloneURL)
		if err != nil {
			return err
		}
		targetDir = dir
	}
	created, err := claimCloneTarget(targetDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Cloning %s into %s\n", gitremote.RedactCredentialsInText(cloneURL), targetDir)

	g := cloneGit{ctx: ctx, cmd: cmd, dir: targetDir}
	if err := g.initAndFetch(cloneURL, ""); err != nil {
		// A remote whose object format differs from the local default fails
		// the fetch, because `git init` cannot know it. Ask the remote only
		// now, so the usual clone pays no extra round trip. An empty remote
		// does not fail the fetch, and is left to finishWithoutBranches.
		listing, listErr := g.query("ls-remote", cloneRemoteName)
		format := objectFormatOf(listing)
		if listErr != nil || format == "" || format == g.localObjectFormat() {
			discardFailedClone(cmd, targetDir, created)
			return NewSilentError(fmt.Errorf("git clone failed: %w", err))
		}
		if err := emptyGitDir(targetDir); err != nil {
			discardFailedClone(cmd, targetDir, created)
			return err
		}
		if err := g.initAndFetch(cloneURL, format); err != nil {
			discardFailedClone(cmd, targetDir, created)
			return NewSilentError(fmt.Errorf("git clone failed: %w", err))
		}
	}
	if !g.fetchedAnyBranch() {
		return g.finishWithoutBranches(cloneURL, created)
	}
	return g.checkoutDefaultBranch()
}

// checkCloneGitVersion refuses git older than the supported floor, before
// anything is created. An unknown version is let through: git itself then
// reports whatever it cannot do.
func checkCloneGitVersion(version string) error {
	var major, minor int
	if _, err := fmt.Sscanf(version, "%d.%d", &major, &minor); err != nil {
		return nil //nolint:nilerr // an unparseable version is not a reason to refuse
	}
	if major > cloneMinGitMajor || (major == cloneMinGitMajor && minor >= cloneMinGitMinor) {
		return nil
	}
	return fmt.Errorf("entire repo clone needs git %d.%d or newer, found %s", cloneMinGitMajor, cloneMinGitMinor, version)
}

// cloneTargetDir names the directory a clone lands in when none is given: the
// last path segment of the URL without a ".git" suffix, as `git clone` picks it.
// Errors name the URL without credentials, and never wrap url.Parse's error,
// which quotes the URL verbatim.
func cloneTargetDir(cloneURL string) (string, error) {
	errNoName := fmt.Errorf("cannot derive a directory name from %q; pass [target-dir]", gitremote.RedactCredentialsInText(cloneURL))
	u, err := url.Parse(cloneURL)
	if err != nil {
		return "", errNoName
	}
	p := strings.TrimRight(u.Path, "/")
	p = strings.TrimSuffix(p, "/.git")
	p = strings.TrimSuffix(p, gitDirSuffix)
	name := path.Base(p)
	if p == "" || name == "." || name == ".." || name == "/" || filepath.Base(name) != name {
		return "", errNoName
	}
	return name, nil
}

// claimCloneTarget takes the clone target for this clone alone, refusing one
// that exists and is not an empty directory, as `git clone` does. It reports
// whether it created the target directory itself, which decides how much a
// failed clone removes.
func claimCloneTarget(dir string) (bool, error) {
	created, err := prepareCloneTarget(dir)
	if err != nil {
		return false, err
	}
	if err := claimGitDir(dir); err != nil {
		if created && !errors.Is(err, errCloneTargetTaken) {
			_ = os.Remove(dir) // best effort: the directory is still empty
		}
		return false, err
	}
	return created, nil
}

// prepareCloneTarget creates the target, or checks that an existing one is an
// empty directory. Two clones can both pass this check, which is why
// claimGitDir decides which of them owns the target.
func prepareCloneTarget(dir string) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return false, fmt.Errorf("cannot create the parent of %s: %w", dir, err)
	}
	err := os.Mkdir(dir, 0o750)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return false, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	empty, err := isEmptyDir(dir)
	if err != nil {
		return false, fmt.Errorf("cannot use %s as the clone target: %w", dir, err)
	}
	if !empty {
		return false, cloneTargetTakenError(dir)
	}
	return false, nil
}

// errCloneTargetTaken marks a target that is no longer free for this clone.
var errCloneTargetTaken = errors.New("not an empty directory")

func cloneTargetTakenError(dir string) error {
	return fmt.Errorf("destination path %q already exists and is %w", dir, errCloneTargetTaken)
}

// claimGitDir creates the target's .git. That is the claim: only one process
// can create it, so of two clones racing for the same path only one goes on,
// and the loser removes nothing.
func claimGitDir(dir string) error {
	gitDir := filepath.Join(dir, gitDirName)
	err := os.Mkdir(gitDir, 0o750)
	if errors.Is(err, fs.ErrExist) {
		return cloneTargetTakenError(dir)
	}
	if err != nil {
		return fmt.Errorf("cannot create %s: %w", gitDir, err)
	}
	return nil
}

func isEmptyDir(dir string) (bool, error) {
	f, err := os.Open(dir) //nolint:gosec // G304: the clone target the user named, which git clone would also take
	if err != nil {
		return false, err //nolint:wrapcheck // the caller adds the context
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return false, err //nolint:wrapcheck // the caller adds the context
}

// emptyGitDir removes everything inside the claimed .git, but not .git
// itself, so the clone keeps its claim on the target.
func emptyGitDir(dir string) error {
	gitDir := filepath.Join(dir, gitDirName)
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return fmt.Errorf("cannot reset %s: %w", gitDir, err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(gitDir, e.Name())); err != nil {
			return fmt.Errorf("cannot reset %s: %w", gitDir, err)
		}
	}
	return nil
}

// discardFailedClone removes what a failed clone left behind: the whole
// directory when the clone created it, only its .git when the user supplied
// an empty directory.
func discardFailedClone(cmd *cobra.Command, dir string, created bool) {
	target := dir
	if !created {
		target = filepath.Join(dir, gitDirName)
	}
	if err := os.RemoveAll(target); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not remove %s: %v\n", target, err)
	}
}

// cloneGit runs git for one clone. Every command targets the new repository
// explicitly, so inherited repository selectors such as GIT_DIR are stripped:
// left in place they would point `git init` and the rest at another repository.
type cloneGit struct {
	ctx context.Context
	cmd *cobra.Command
	dir string
}

// run executes a git command whose output belongs to the user.
func (g cloneGit) run(args ...string) error {
	return g.runWithStderr(g.cmd.ErrOrStderr(), args...)
}

// runWithStderr executes a git command with its stderr sent to stderr. Stdin
// and stdout stay the user's, because git-remote-entire may prompt.
func (g cloneGit) runWithStderr(stderr io.Writer, args ...string) error {
	c := exec.CommandContext(g.ctx, "git", args...)
	c.Env = gitrepo.EnvWithoutRepoOverrides()
	c.Stdin = g.cmd.InOrStdin()
	c.Stdout = g.cmd.OutOrStdout()
	c.Stderr = stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("git %s: %w", gitSubcommand(args), err)
	}
	return nil
}

// query executes a read-only git command inside the new repository and returns
// its trimmed stdout. Its stderr is discarded: callers decide what a failure
// means.
func (g cloneGit) query(args ...string) (string, error) {
	c := exec.CommandContext(g.ctx, "git", append([]string{"-C", g.dir}, args...)...)
	c.Env = gitrepo.EnvWithoutRepoOverrides()
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", gitSubcommand(args), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitSubcommand names a git invocation for an error message without its
// arguments, which may include the clone URL.
func gitSubcommand(args []string) string {
	for len(args) > 1 && (args[0] == "-C" || args[0] == "-c") {
		args = args[2:]
	}
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

// initAndFetch creates the repository, configures its remote with the
// checkpoints exclusion and fetches it. An empty format keeps git's default.
// --tags matches `git clone`, which fetches every tag.
//
// A fetch lists every branch and tag it creates, which a clone never does.
// -q would hide that list but also turns git's local progress meter off, so
// the list is filtered out of stderr instead. With stderr no longer a
// terminal from git's side, --progress asks for the meter where `git clone`
// would show it. fetch.unpackLimit=1 keeps every fetched pack whole, as a clone
// does. A small pack is otherwise unpacked by a command that only shows
// progress on a real terminal.
func (g cloneGit) initAndFetch(cloneURL, format string) error {
	initArgs := []string{"init", "-q"}
	if format != "" {
		initArgs = append(initArgs, "--object-format="+format)
	}
	setup := [][]string{
		append(initArgs, "--", g.dir),
		{"-C", g.dir, "remote", gitRemoteAddVerb, cloneRemoteName, cloneURL},
		{"-C", g.dir, "config", "--add", "remote." + cloneRemoteName + ".fetch", cloneExcludedRefspec},
	}
	for _, args := range setup {
		if err := g.run(args...); err != nil {
			return err
		}
	}
	fetch := []string{"-C", g.dir, "-c", "fetch.unpackLimit=1", "fetch", "--tags", "--no-write-fetch-head"}
	if interactive.IsTerminalWriter(g.cmd.ErrOrStderr()) {
		fetch = append(fetch, "--progress")
	}
	filter := &refUpdateFilter{dst: g.cmd.ErrOrStderr()}
	err := g.runWithStderr(filter, append(fetch, cloneRemoteName)...)
	if flushErr := filter.Flush(); err == nil && flushErr != nil {
		return flushErr
	}
	return err
}

// objectFormatOf reads a remote's object format from the length of the first
// object name an ls-remote listed. It is empty when the listing names none.
func objectFormatOf(listing string) string {
	oid, _, _ := strings.Cut(listing, "\t")
	switch len(oid) {
	case 40:
		return "sha1"
	case 64:
		return "sha256"
	default:
		return ""
	}
}

func (g cloneGit) localObjectFormat() string {
	format, err := g.query("rev-parse", "--show-object-format")
	if err != nil {
		return ""
	}
	return format
}

func (g cloneGit) fetchedAnyBranch() bool {
	refs, err := g.query("for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/"+cloneRemoteName+"/")
	return err != nil || refs != ""
}

// finishWithoutBranches handles a fetch that brought no branches. Only a
// remote with no branches at all is empty: it has nothing to leave out, and
// only `git clone` learns its unborn default branch, so git clone sets the
// repository up. A remote whose only branch is the excluded checkpoints branch
// must not reach git clone, which would download it. Its repository is kept
// with nothing checked out. This costs a round trip, but only on this rare path.
func (g cloneGit) finishWithoutBranches(cloneURL string, created bool) error {
	heads, err := g.query("ls-remote", "--heads", cloneRemoteName)
	if err != nil {
		discardFailedClone(g.cmd, g.dir, created)
		return fmt.Errorf("could not list the remote's branches: %w", err)
	}
	if heads == "" {
		return g.cloneEmpty(cloneURL, created)
	}
	fmt.Fprintf(g.cmd.ErrOrStderr(), "warning: the remote has no branches besides %s, so nothing was checked out.\n", paths.MetadataBranchName)
	return nil
}

// cloneEmpty clones an empty remote with `git clone`, so the result is
// whatever the installed git makes of it. Git records the unborn default
// branch, and warns that the repository is empty. Only newer git also takes
// the remote's object format; older git keeps its own default. git clone wants a target with no .git, so it clones into a directory
// inside the claimed .git, whose contents then move up into it. The claim is
// never given up. The exclusion is added afterwards so later fetches honour it.
func (g cloneGit) cloneEmpty(cloneURL string, created bool) error {
	if err := g.adoptEmptyClone(cloneURL); err != nil {
		discardFailedClone(g.cmd, g.dir, created)
		return err
	}
	if err := g.run("-C", g.dir, "config", "--add", "remote."+cloneRemoteName+".fetch", cloneExcludedRefspec); err != nil {
		return NewSilentError(fmt.Errorf("cloned into %s, but excluding %s failed: %w", g.dir, paths.MetadataBranchName, err))
	}
	return g.checkoutLateCommit()
}

// adoptEmptyClone clones without a checkout, because the staged working tree
// is thrown away. Only the repository moves into the target.
func (g cloneGit) adoptEmptyClone(cloneURL string) error {
	if err := emptyGitDir(g.dir); err != nil {
		return err
	}
	gitDir := filepath.Join(g.dir, gitDirName)
	staging := filepath.Join(gitDir, "entire-clone")
	if err := g.run("clone", "-q", "--no-checkout", "--origin", cloneRemoteName, "--", cloneURL, staging); err != nil {
		return NewSilentError(fmt.Errorf("git clone failed: %w", err))
	}
	stagedGitDir := filepath.Join(staging, gitDirName)
	entries, err := os.ReadDir(stagedGitDir)
	if err != nil {
		return fmt.Errorf("cannot read the cloned repository: %w", err)
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(stagedGitDir, e.Name()), filepath.Join(gitDir, e.Name())); err != nil {
			return fmt.Errorf("cannot move the cloned repository into place: %w", err)
		}
	}
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("cannot remove %s: %w", staging, err)
	}
	return nil
}

// checkoutLateCommit fills the working tree when the remote gained a commit
// between the branch listing and the clone. A remote that is still empty has
// an unborn HEAD and nothing to check out.
func (g cloneGit) checkoutLateCommit() error {
	_, err := g.query("rev-parse", "-q", "--verify", "HEAD")
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cloned into %s, but could not read its HEAD: %w", g.dir, err)
	}
	if err := g.run("-C", g.dir, "checkout", "-q", "-f"); err != nil {
		return NewSilentError(fmt.Errorf("cloned into %s, but checking out its files failed: %w", g.dir, err))
	}
	return nil
}

// errDefaultIsExcluded reports a remote whose default branch is the excluded
// checkpoints branch, which the clone never fetches.
var errDefaultIsExcluded = errors.New("the remote's default branch is excluded")

// checkoutDefaultBranch checks out a local branch tracking the remote's default
// branch. Git 2.48 and newer record that branch as origin/HEAD during the fetch.
// Older git does not, so only then is it asked for, at the cost of one more
// round trip. Git also leaves origin/HEAD out when the default branch is the
// excluded checkpoints branch. Such a clone keeps its other branches with
// nothing checked out.
func (g cloneGit) checkoutDefaultBranch() error {
	head, err := g.remoteHead()
	if err != nil {
		head, err = g.askRemoteHead()
	}
	if errors.Is(err, errDefaultIsExcluded) {
		fmt.Fprintf(g.cmd.ErrOrStderr(), "warning: the remote's default branch is %s, which is not cloned, so nothing was checked out. Use git switch to check out another branch.\n", paths.MetadataBranchName)
		return nil
	}
	if err != nil {
		return err
	}
	if err := g.run("-C", g.dir, "switch", "-q", "--track", head); err != nil {
		return NewSilentError(fmt.Errorf("cloned into %s, but checking out %s failed: %w", g.dir, head, err))
	}
	return nil
}

// askRemoteHead asks the remote for its default branch and records it as
// origin/HEAD. A remote that does not name it is left to `git remote set-head
// --auto`, whose diagnostics then reach the user.
func (g cloneGit) askRemoteHead() (string, error) {
	errUnknown := func(err error) error {
		return fmt.Errorf("cloned into %s, but could not determine the remote's default branch: %w", g.dir, err)
	}
	listing, err := g.query("ls-remote", "--symref", cloneRemoteName, "HEAD")
	if err != nil {
		return "", errUnknown(err)
	}
	target := defaultBranchOf(listing)
	switch target {
	case paths.MetadataBranchName:
		return "", errDefaultIsExcluded
	case "":
		target = "--auto"
	}
	if err := g.run("-C", g.dir, "remote", "set-head", cloneRemoteName, target); err != nil {
		return "", NewSilentError(errUnknown(err))
	}
	head, err := g.remoteHead()
	if err != nil {
		return "", errUnknown(err)
	}
	return head, nil
}

// defaultBranchOf reads the branch HEAD points at from `ls-remote --symref`
// output, whose symref line reads "ref: refs/heads/<branch>\tHEAD". It is
// empty when the remote names no such branch.
func defaultBranchOf(listing string) string {
	for _, line := range strings.Split(listing, "\n") {
		symref, isSymref := strings.CutPrefix(line, "ref: ")
		if !isSymref {
			continue
		}
		target, name, _ := strings.Cut(symref, "\t")
		if name != "HEAD" {
			continue
		}
		if branch, isBranch := strings.CutPrefix(target, "refs/heads/"); isBranch {
			return branch
		}
	}
	return ""
}

func (g cloneGit) remoteHead() (string, error) {
	head, err := g.query("symbolic-ref", "--quiet", "--short", "refs/remotes/"+cloneRemoteName+"/HEAD")
	if err == nil && head == "" {
		err = errors.New("refs/remotes/" + cloneRemoteName + "/HEAD is empty")
	}
	return head, err
}

// refUpdatePrefixes open the lines of a fetch's ref-update summary: the
// "From <url>" header and one " * [new branch] ..." line per created ref.
var refUpdatePrefixes = [][]byte{[]byte("From "), []byte(" * ")}

type filterState int

const (
	lineUndecided filterState = iota
	linePassing
	lineDropping
)

// refUpdateFilter forwards git's stderr without the ref-update summary. Each
// line is judged on its first bytes, and forwarded as soon as it cannot be a
// summary line, so progress redraws and unterminated prompts are not held
// back. A localised git translates the header but not the " * " lines, so at
// worst the header shows.
type refUpdateFilter struct {
	dst     io.Writer
	pending []byte
	state   filterState
}

func (f *refUpdateFilter) Write(p []byte) (int, error) {
	out := make([]byte, 0, len(p))
	for _, b := range p {
		endOfLine := b == '\n' || b == '\r'
		switch f.state {
		case lineDropping:
			if b == '\n' {
				f.state = lineUndecided
			}
		case linePassing:
			out = append(out, b)
			if endOfLine {
				f.state = lineUndecided
			}
		case lineUndecided:
			f.pending = append(f.pending, b)
			switch {
			case matchesRefUpdatePrefix(f.pending):
				f.pending = f.pending[:0]
				f.state = lineDropping
			case !endOfLine && couldBeRefUpdate(f.pending):
			default:
				out = append(out, f.pending...)
				f.pending = f.pending[:0]
				if !endOfLine {
					f.state = linePassing
				}
			}
		}
	}
	if _, err := f.dst.Write(out); err != nil {
		return 0, fmt.Errorf("write git output: %w", err)
	}
	return len(p), nil
}

// Flush forwards a line start still held back when git exits.
func (f *refUpdateFilter) Flush() error {
	if len(f.pending) == 0 {
		return nil
	}
	_, err := f.dst.Write(f.pending)
	f.pending = f.pending[:0]
	if err != nil {
		return fmt.Errorf("write git output: %w", err)
	}
	return nil
}

func matchesRefUpdatePrefix(line []byte) bool {
	for _, prefix := range refUpdatePrefixes {
		if bytes.Equal(line, prefix) {
			return true
		}
	}
	return false
}

func couldBeRefUpdate(line []byte) bool {
	for _, prefix := range refUpdatePrefixes {
		if bytes.HasPrefix(prefix, line) {
			return true
		}
	}
	return false
}
