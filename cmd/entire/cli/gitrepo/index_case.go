package gitrepo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
)

// LookupIndex selects the index a case-ignoring path lookup reads.
type LookupIndex int

const (
	// OwnIndex reads repoRoot's own index, whatever index an enclosing hook
	// names.
	OwnIndex LookupIndex = iota
	// HookIndex reads the index an enclosing git hook names in
	// GIT_INDEX_FILE, the one holding the commit git prepares, or repoRoot's
	// own when none is named. Use it only where repoRoot is that hook's
	// worktree.
	HookIndex
)

// TrackedPathsIgnoringCase returns the paths git's index or HEAD tracks that
// equal one of paths (relative to repoRoot) when case is ignored, grouped by
// their lower-cased form (strings.ToLower), from `git ls-files -z --cached
// --with-tree=HEAD` calls with literal, case-insensitive pathspecs. A path
// tracked under its own spelling is returned too. A case-only rename staged
// in the index returns both spellings: HEAD's and the index's. An unborn HEAD
// adds nothing. Bounded by PathClassificationBudget on top of the caller's
// context.
//
// index says which index it reads (LookupIndex).
func TrackedPathsIgnoringCase(ctx context.Context, repoRoot string, paths []string, index LookupIndex) (map[string][]string, error) {
	return pathsIgnoringCase(ctx, repoRoot, paths, index, true)
}

// IndexPathsIgnoringCase is TrackedPathsIgnoringCase for the index alone: a
// path whose deletion is staged is not returned, nor HEAD's spelling of a
// staged case-only rename.
func IndexPathsIgnoringCase(ctx context.Context, repoRoot string, paths []string, index LookupIndex) (map[string][]string, error) {
	return pathsIgnoringCase(ctx, repoRoot, paths, index, false)
}

func pathsIgnoringCase(ctx context.Context, repoRoot string, paths []string, index LookupIndex, withHead bool) (map[string][]string, error) {
	found := make(map[string][]string)
	if len(paths) == 0 {
		return found, nil
	}
	ctx, cancel := context.WithTimeout(ctx, PathClassificationBudget)
	defer cancel()

	for start := 0; start < len(paths); start += pathClassificationChunk {
		chunk := paths[start:min(start+pathClassificationChunk, len(paths))]
		out, err := lsFilesIgnoringCase(ctx, repoRoot, chunk, index, withHead)
		if err != nil && withHead {
			if unborn, checkErr := headIsUnborn(ctx, repoRoot); checkErr == nil && unborn {
				withHead = false
				out, err = lsFilesIgnoringCase(ctx, repoRoot, chunk, index, withHead)
			}
		}
		if err != nil {
			return found, err
		}
		groupIgnoringCase(found, out)
	}
	return found, nil
}

// groupIgnoringCase adds each NUL-separated name in out to found under its
// lower-cased form, once.
func groupIgnoringCase(found map[string][]string, out []byte) {
	for _, name := range bytes.Split(out, []byte{0}) {
		if len(name) == 0 {
			continue
		}
		key := strings.ToLower(string(name))
		if !slices.Contains(found[key], string(name)) {
			found[key] = append(found[key], string(name))
		}
	}
}

// lsFilesIgnoringCase lists the paths of the index that index selects
// matching paths ignoring case, with HEAD's added when withHead is set.
func lsFilesIgnoringCase(ctx context.Context, repoRoot string, paths []string, index LookupIndex, withHead bool) ([]byte, error) {
	args := make([]string, 0, len(paths)+5)
	args = append(args, "ls-files", "-z", "--cached")
	if withHead {
		args = append(args, "--with-tree=HEAD")
	}
	args = append(args, "--")
	for _, path := range paths {
		args = append(args, ":(literal,icase)"+path)
	}
	cmd := worktreeGitCommand(ctx, repoRoot, args...)
	if hookIndex := os.Getenv("GIT_INDEX_FILE"); index == HookIndex && hookIndex != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+hookIndex)
	}
	// Per-pathspec magic: an inherited GIT_LITERAL_PATHSPECS would make git
	// read ":(literal,icase)" as part of the name.
	cmd.Env = slices.DeleteFunc(withoutPathspecMagicEnv(cmd.Env), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, "GIT_LITERAL_PATHSPECS")
	})
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	return out, nil
}
