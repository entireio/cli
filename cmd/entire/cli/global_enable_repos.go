package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// Bounds of the repository scan `entire enable --global` runs, so a home
// directory with a large tree stays quick.
const (
	repoScanMaxDepth = 4
	repoScanMaxDirs  = 20000
	repoScanMaxRepos = 2000
)

// repoScanSkipDirs are directory names the scan never enters: package
// caches and system trees that hold no repositories of the user's own.
var repoScanSkipDirs = map[string]bool{
	"node_modules": true, "vendor": true, "Library": true, "Applications": true,
	"Pictures": true, "Music": true, "Movies": true, "go": true,
}

// findGitRepos returns the working trees of the git repositories beneath
// base, at most repoScanMaxDepth levels down. It follows no symbolic link,
// skips hidden directories and repoScanSkipDirs, does not look inside a
// repository it found, and stops at repoScanMaxDirs directories or
// repoScanMaxRepos repositories (truncated reports that).
func findGitRepos(base string) (repos []string, truncated bool) {
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	visited := 0
	type dir struct {
		rel   string
		depth int
	}
	queue := []dir{{rel: ".", depth: 0}}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		if visited++; visited > repoScanMaxDirs {
			return repos, true
		}
		entries, err := osroot.ReadDirNoSymlinks(root, d.rel)
		if err != nil {
			continue
		}
		if isGitWorktree(entries) {
			repos = append(repos, filepath.Join(base, filepath.FromSlash(d.rel)))
			if len(repos) >= repoScanMaxRepos {
				return repos, true
			}
			continue
		}
		if d.depth >= repoScanMaxDepth {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 || strings.HasPrefix(name, ".") || repoScanSkipDirs[name] {
				continue
			}
			queue = append(queue, dir{rel: path.Join(d.rel, name), depth: d.depth + 1})
		}
	}
	return repos, false
}

// isGitWorktree reports whether a directory listing is a repository's working
// tree: it holds .git, a directory or a linked worktree's file.
func isGitWorktree(entries []os.DirEntry) bool {
	for _, e := range entries {
		if e.Name() == ".git" && e.Type()&os.ModeSymlink == 0 {
			return true
		}
	}
	return false
}

// repoHookInstall is what installRepoHooks did.
type repoHookInstall struct {
	installed []string // repositories whose hooks it installed or updated
	shared    []string // recorded repositories it left alone: their hooks folder is tracked or shared
	truncated bool
}

// installRepoHooks installs Entire's git hooks in each repository beneath
// base that the recording rule records (global enable, the org rule and the
// user's repos and folder entries), so a session started outside any
// repository links the commits its agent makes in them. Only the hooks are
// written; the rest of a repository's setup still happens the first time an
// agent or `entire` runs there. A repository whose hooks folder lies outside
// its git directory (tracked, or a global core.hooksPath that would carry the
// hooks into every repository) is left alone. Repositories the rule turns off
// are never touched.
func installRepoHooks(ctx context.Context, base string) repoHookInstall {
	var result repoHookInstall
	repos, truncated := findGitRepos(base)
	result.truncated = truncated
	for _, repo := range repos {
		s, err := settings.Load(settings.WithWorktreeRoot(ctx, repo))
		if err != nil || !s.Enabled {
			continue
		}
		// Already installed (`entire enable` there, wherever its hooks
		// folder is): nothing to do or report.
		if strategy.IsGitHookInstalledInDir(ctx, repo) {
			continue
		}
		if strategy.HooksDirSharedInDir(ctx, repo) {
			result.shared = append(result.shared, repo)
			continue
		}
		if _, err := strategy.InstallGitHooksInDir(ctx, repo); err != nil {
			logging.Debug(logging.WithComponent(ctx, "global-enable"), "could not install git hooks",
				slog.String("repo", repo), slog.String("error", err.Error()))
			continue
		}
		result.installed = append(result.installed, repo)
	}
	return result
}

// reportRepoHookInstall says what installRepoHooks did.
func reportRepoHookInstall(w io.Writer, base string, r repoHookInstall) {
	switch n := len(r.installed); {
	case n > 0:
		fmt.Fprintf(w, "Installed Entire's git hooks in %s under %s, so sessions started outside a repository link their commits there.\n",
			plural(n, "repository", "repositories"), displayHomePath(base))
	default:
		fmt.Fprintf(w, "Entire's git hooks are already in every recorded repository under %s.\n", displayHomePath(base))
	}
	if n := len(r.shared); n > 0 {
		fmt.Fprintf(w, "Left %s alone whose git hooks folder is outside the repository (tracked, or set by core.hooksPath); run `entire enable` in one to install them there.\n",
			plural(n, "repository", "repositories"))
	}
	if r.truncated {
		fmt.Fprintf(w, "Stopped looking for repositories after %d folders; repositories it did not reach get the hooks the first time an agent runs in them.\n", repoScanMaxDirs)
	}
}
