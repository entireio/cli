package strategy

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/worktreedir"
)

// TrackedSpellings rewrites each of files (repo-relative) that git tracks in
// another case to git's spelling, and drops the duplicates that leaves,
// keeping the first occurrence's place.
//
// An agent's transcript or hook reports paths as the agent spelled them. On a
// case-insensitive filesystem (the macOS and Windows default) an agent that
// writes readme.md changes the tracked README.md, but a session that records
// readme.md never matches a commit of README.md: after that commit the
// session keeps readme.md pending for good, and the turn end that merges git
// status's README.md records both.
//
// A path is rewritten only when git tracks it under one spelling, in the
// index and HEAD alike (gitrepo.TrackedPathsIgnoringCase). With a case-only
// rename staged, the next commit can carry either spelling, so the path
// keeps the agent's. The spelling git tracks must also open the same file:
// each directory where the two differ finds its entries ignoring case
// (worktreedir.CaseProbe), and in a directory that respects case two
// hard-linked names are two entries git tracks apart. Neither spelling may
// pass through a symlinked directory, which git does not commit through. A file that exists is
// rewritten only to a spelling the index tracks, since after a staged
// deletion the file on disk is a new one. A deleted file has nothing left to
// open: it is rewritten when git's spelling is gone too, HEAD's included.
// Where no directory on a reported path ignores case, nothing changes and git
// is not asked, since readme.md and README.md are two files there. If git
// cannot answer, the files are returned as they are.
//
// It reads repoRoot's own index; see trackedSpellingsInCommit for a commit
// hook's.
func TrackedSpellings(ctx context.Context, repoRoot string, files []string) []string {
	return trackedSpellingsOf(ctx, repoRoot, gitrepo.OwnIndex, files)[0]
}

// trackedSpellingsInCommit is TrackedSpellings for paths matched against the
// commit an enclosing commit hook prepares: it reads the index holding that
// commit (the hook's GIT_INDEX_FILE) where repoRoot is the hook's worktree. A
// path-limited commit or a user's own GIT_INDEX_FILE can stage spellings that
// repoRoot's own index does not hold.
func trackedSpellingsInCommit(ctx context.Context, repoRoot string, files []string) []string {
	return trackedSpellingsOf(ctx, repoRoot, commitIndexFor(ctx, repoRoot), files)[0]
}

// commitIndexFor returns gitrepo.HookIndex when a git hook names an index and
// repoRoot is that hook's worktree, else gitrepo.OwnIndex: the hook's index
// belongs to its own worktree, and a commit hook also condenses sessions whose
// home is a sibling worktree.
func commitIndexFor(ctx context.Context, repoRoot string) gitrepo.LookupIndex {
	if os.Getenv("GIT_INDEX_FILE") == "" {
		return gitrepo.OwnIndex
	}
	hookRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return gitrepo.OwnIndex
	}
	hook, hookErr := os.Stat(hookRoot)
	root, rootErr := os.Stat(repoRoot)
	if hookErr != nil || rootErr != nil || !os.SameFile(hook, root) {
		return gitrepo.OwnIndex
	}
	return gitrepo.HookIndex
}

// trackedSpellingsOf is TrackedSpellings for several lists, with one git
// query for all of them, reading the index that index selects.
func trackedSpellingsOf(ctx context.Context, repoRoot string, index gitrepo.LookupIndex, lists ...[]string) [][]string {
	var all []string
	for _, list := range lists {
		all = append(all, list...)
	}
	if len(all) == 0 {
		return lists
	}
	worktree, err := worktreedir.OpenAt(repoRoot)
	if err != nil {
		return lists
	}
	cases := worktreedir.NewCaseProbe(repoRoot)
	if !anyDirectoryIgnoresCase(cases, all) {
		return lists
	}
	tracked, err := gitrepo.TrackedPathsIgnoringCase(ctx, repoRoot, all, index)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "checkpoint"), "could not read git's spelling of reported paths; keeping them as reported",
			slog.String("error", err.Error()))
		return lists
	}
	spellings := make(map[string]string, len(all))
	var present []string
	for _, file := range all {
		if _, done := spellings[file]; done {
			continue
		}
		spelling := trackedSpelling(worktree, cases, repoRoot, file, tracked[strings.ToLower(file)])
		spellings[file] = spelling
		if spelling != file && existsIn(worktree, repoRoot, file) {
			present = append(present, file)
		}
	}
	if len(present) > 0 {
		keepIndexedSpellings(ctx, repoRoot, index, spellings, present)
	}
	spelled := make([][]string, len(lists))
	for i, list := range lists {
		seen := make(map[string]struct{}, len(list))
		out := make([]string, 0, len(list))
		for _, file := range list {
			file = spellings[file]
			if _, dup := seen[file]; dup {
				continue
			}
			seen[file] = struct{}{}
			out = append(out, file)
		}
		spelled[i] = out
	}
	return spelled
}

// keepIndexedSpellings undoes the rewrite of each of files, which exist, to a
// spelling the index does not track. HEAD alone is not enough for a file on
// disk: with README.md's deletion staged, a readme.md written since is a new,
// untracked file that git keeps apart from the deletion, and naming it
// README.md would let committing the deletion take it out of the session. If
// git cannot answer, files keep their spelling.
func keepIndexedSpellings(ctx context.Context, repoRoot string, index gitrepo.LookupIndex, spellings map[string]string, files []string) {
	targets := make([]string, 0, len(files))
	for _, file := range files {
		targets = append(targets, spellings[file])
	}
	indexed, err := gitrepo.IndexPathsIgnoringCase(ctx, repoRoot, targets, index)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "checkpoint"), "could not read the index's spelling of reported paths; keeping them as reported",
			slog.String("error", err.Error()))
	}
	for _, file := range files {
		if spelling := spellings[file]; err != nil || !slices.Contains(indexed[strings.ToLower(spelling)], spelling) {
			spellings[file] = file
		}
	}
}

// entryCases is what TrackedSpellings asks of a worktreedir.CaseProbe, so
// that a test can stand in for a directory that ignores case.
type entryCases interface {
	IgnoresCase(dir string) bool
	SameEntry(file, spelling string) bool
}

// trackedSpelling returns tracked's one spelling (git's spellings of file,
// ignoring case) when file names it, or file itself.
func trackedSpelling(worktree *os.Root, cases entryCases, repoRoot, file string, tracked []string) string {
	if len(tracked) != 1 || tracked[0] == file || !cases.SameEntry(tracked[0], file) {
		return file
	}
	spelling := tracked[0]
	named, err := lstatIn(worktree, repoRoot, file)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := lstatIn(worktree, repoRoot, spelling); errors.Is(err, fs.ErrNotExist) {
			return spelling
		}
		return file
	}
	if err != nil {
		return file
	}
	if info, err := lstatIn(worktree, repoRoot, spelling); err == nil && os.SameFile(named, info) {
		return spelling
	}
	return file
}

// lstatIn lstats file beneath worktree, refusing a symlink among its parent
// directories (osroot.ErrSymlinkedPath), which os.Root would follow.
func lstatIn(worktree *os.Root, repoRoot, file string) (fs.FileInfo, error) {
	name, err := worktreedir.Name(repoRoot, file)
	if err != nil {
		return nil, err //nolint:wrapcheck // callers only test for success and fs.ErrNotExist
	}
	return osroot.LstatNoSymlinks(worktree, name) //nolint:wrapcheck // callers only test for success and fs.ErrNotExist
}

// existsIn reports whether lstatIn finds file.
func existsIn(worktree *os.Root, repoRoot, file string) bool {
	_, err := lstatIn(worktree, repoRoot, file)
	return err == nil
}

// anyDirectoryIgnoresCase reports whether a directory on the path to one of
// files, from the one holding it up to the worktree root, finds its entries
// under a name in another case. Where none does, a spelling in another case
// is another file, and git need not be asked. The directory holding the file
// alone does not tell: on Windows, SRC/App.go in a root that ignores case
// opens src/App.go even when src/ respects case.
func anyDirectoryIgnoresCase(cases entryCases, files []string) bool {
	for _, file := range files {
		for dir := path.Dir(file); ; dir = path.Dir(dir) {
			if cases.IgnoresCase(dir) {
				return true
			}
			if dir == "." || dir == "/" {
				break
			}
		}
	}
	return false
}
