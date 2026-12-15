package cli

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// git status shows every dirty file in the worktree, not which session
// changed it. A turn end, and a foreground task's completion, use it to find
// edits no transcript names (shell commands), and statusClaim narrows what
// they take from it to what the turn or task could have changed (#3011).
//
// Every rule here leaves a file in the claim when it cannot tell, as main
// does by claiming every dirty file: a wrong guess over-claims, the way main
// always has, rather than losing a change main would have saved.

// statusClaim is what a turn end or a foreground task completion needs to
// narrow git status's view of its changes.
type statusClaim struct {
	repoRoot  string
	sessionID string

	// related are sessions whose activity is not another session's turn:
	// the parent of a subagent that runs as a session of its own.
	related []string

	// forTask marks a foreground task's completion, for which the session's
	// own subagent sessions are other tasks' work.
	forTask bool

	// capturedAt is when the prompt-start or task-launch baseline was
	// captured; zero when unknown, or when the overlap rule is off.
	capturedAt time.Time

	// dirtyTracked is the baseline's DirtyTrackedFileStats.
	dirtyTracked map[string]UntrackedFileStat

	// named are the files the transcript names, repo-relative.
	named []string

	// agent are the same names as the agent wrote them.
	agent agentPaths
}

// agentPaths are the file paths a transcript names, as the agent wrote them,
// and the directory the agent ran in.
type agentPaths struct {
	paths []string
	cwd   string
}

// narrow returns the files of modified, created and deleted (git status's
// view, repo-relative) that the turn or task can claim:
//
//   - A tracked file that was already dirty when the baseline was captured,
//     and whose stat still matches, is left out: it was not changed since.
//   - While another session in the worktree was active at some point since
//     the capture (strategy.OtherSessionActiveSince), only files the
//     transcript names (namedThroughFilesystem) are kept. Either session
//     could have changed any other file git status lists, and taking it would
//     link this session to the other's commit and show its prompt as that
//     commit's intent. A shell edit made during such an overlap is therefore
//     claimed by neither session, the same trade the background-task path
//     makes (unrecordedNewFilesSinceLaunch). If the other sessions cannot be
//     read, the overlap is assumed.
func (c statusClaim) narrow(ctx context.Context, modified, created, deleted []string) (claimedModified, claimedCreated, claimedDeleted []string) {
	modified = c.withoutUnchangedDirty(modified)
	deleted = c.withoutUnchangedDirty(deleted)
	if c.capturedAt.IsZero() {
		return modified, created, deleted
	}
	exact := make(map[string]struct{}, len(c.named))
	for _, file := range c.named {
		exact[file] = struct{}{}
	}
	if countUnnamed(exact, modified, created, deleted) == 0 {
		return modified, created, deleted
	}
	logCtx := logging.WithComponent(ctx, "lifecycle")
	overlapped, err := strategy.OtherSessionActiveSince(ctx, c.repoRoot, c.sessionID, c.related, c.capturedAt, c.forTask)
	if err != nil {
		logging.Warn(logCtx, "cannot read other sessions in the worktree; claiming only files the transcript names",
			slog.String("error", err.Error()))
		overlapped = true
	}
	if !overlapped {
		return modified, created, deleted
	}
	named := c.namedThroughFilesystem(exact, modified, created, deleted)
	claimedModified = onlyNamed(modified, named)
	claimedCreated = onlyNamed(created, named)
	claimedDeleted = onlyNamed(deleted, named)
	logging.Info(logCtx, "another session was active in the worktree; not claiming files only git status shows",
		slog.Int("files", countUnnamed(named, modified, created, deleted)))
	return claimedModified, claimedCreated, claimedDeleted
}

// withoutUnchangedDirty drops the files the baseline recorded as already
// dirty whose stat still matches.
func (c statusClaim) withoutUnchangedDirty(files []string) []string {
	if len(c.dirtyTracked) == 0 {
		return files
	}
	var kept []string
	for _, file := range files {
		if before, dirty := c.dirtyTracked[file]; dirty {
			if now, ok := statTrackedFile(c.repoRoot, file); ok && now == before {
				continue
			}
		}
		kept = append(kept, file)
	}
	return kept
}

// namedThroughFilesystem returns which of modified, created and deleted the
// transcript names. That is each file in exact, and each one that an agent
// path matching no listed file reaches on the filesystem: a transcript can
// spell a file otherwise than git status does, in another case or Unicode
// form where the filesystem ignores them (the macOS and Windows defaults),
// through a symlink to a directory (alias/data.txt for real/data.txt), or
// through a symlink to the file (AGENTS.md -> CLAUDE.md). Rather than model
// those rules, it asks the filesystem whether the two names open the same file
// (os.SameFile). A name is lstat'ed first, so a link git status lists (a new
// or retargeted one, the session's own change) matches as itself and not as
// the file it leads to, which may be another session's. Only a link that
// matches no listed file is followed.
//
// A deleted file opens nothing, so the filesystem cannot match its other
// spellings. A listed deletion counts as named when some unmatched name opens
// nothing either: that over-claims a deletion only when the transcript names
// a file that is gone.
//
// The agent's paths can lie outside the worktree (a cwd spelled in another
// case than the repository root, for one), so they are lstat'ed directly;
// only their stat is read, never their content.
func (c statusClaim) namedThroughFilesystem(exact map[string]struct{}, modified, created, deleted []string) map[string]struct{} {
	named := make(map[string]struct{}, len(exact))
	for file := range exact {
		named[file] = struct{}{}
	}
	names := c.agent.unmatched(c.repoRoot, modified, created, deleted)
	if len(names) == 0 {
		return named
	}
	listed := c.lstatUnnamed(named, modified, created)
	opensNothing := false
	for _, name := range names {
		info, err := os.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			opensNothing = true
			continue
		}
		if err != nil {
			continue
		}
		if matchListed(info, listed, named) || info.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		target, err := os.Stat(name)
		if errors.Is(err, fs.ErrNotExist) {
			opensNothing = true
			continue
		}
		if err == nil {
			matchListed(target, listed, named)
		}
	}
	if opensNothing {
		for _, file := range deleted {
			named[file] = struct{}{}
		}
	}
	return named
}

// lstatUnnamed lstats each file of the lists that is present in the worktree
// and not in named.
func (c statusClaim) lstatUnnamed(named map[string]struct{}, lists ...[]string) map[string]fs.FileInfo {
	listed := make(map[string]fs.FileInfo)
	for _, files := range lists {
		for _, file := range files {
			if _, ok := named[file]; ok {
				continue
			}
			if info, err := lstatWorktreeFile(c.repoRoot, file); err == nil {
				listed[file] = info
			}
		}
	}
	return listed
}

// matchListed adds to named each listed file that info is the same file as,
// and reports whether there was one.
func matchListed(info fs.FileInfo, listed map[string]fs.FileInfo, named map[string]struct{}) bool {
	matched := false
	for file, listedInfo := range listed {
		if os.SameFile(info, listedInfo) {
			named[file] = struct{}{}
			matched = true
		}
	}
	return matched
}

// unmatched returns the agent's paths, placed by agentAbsPath, whose
// repo-relative form is none of the listed files. A path with a ".." is
// returned in any case: its repo-relative form is cleaned lexically, but after
// a symlink to a directory the filesystem takes ".." from the link's target.
func (a agentPaths) unmatched(repoRoot string, lists ...[]string) []string {
	listed := make(map[string]struct{})
	for _, files := range lists {
		for _, file := range files {
			listed[file] = struct{}{}
		}
	}
	var names []string
	for _, p := range a.paths {
		if p == "" {
			continue
		}
		if rel := normalizeToolUsePaths([]string{p}, a.cwd, repoRoot); len(rel) == 1 && !hasDotDot(p) {
			if _, ok := listed[rel[0]]; ok {
				continue
			}
		}
		names = append(names, agentAbsPath(p, a.cwd, repoRoot))
	}
	return names
}

// hasDotDot reports whether p has a ".." element.
func hasDotDot(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..")
}

// agentAbsPath places p, a path an agent wrote, where the agent's tools
// opened it: a relative path under cwd, the directory the agent ran in (the
// repository root when the event names none). An absolute or rooted path is
// kept, with the drive letter an MSYS spelling leaves out on Windows
// (paths.WithDriveLetter). It joins without cleaning, so the OS resolves a
// ".." after a symlink as the agent's tools did, from the link's target.
func agentAbsPath(p, cwd, repoRoot string) string {
	base := cwd
	if base == "" {
		base = repoRoot
	}
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" || os.IsPathSeparator(p[0]) {
		return paths.WithDriveLetter(p, base)
	}
	if base == "" || os.IsPathSeparator(base[len(base)-1]) {
		return base + p
	}
	return base + string(filepath.Separator) + p
}

// countUnnamed counts the files of the lists not in named.
func countUnnamed(named map[string]struct{}, lists ...[]string) int {
	n := 0
	for _, files := range lists {
		for _, file := range files {
			if _, ok := named[file]; !ok {
				n++
			}
		}
	}
	return n
}

// onlyNamed returns the files of all that are in named, in all's order.
func onlyNamed(all []string, named map[string]struct{}) []string {
	var kept []string
	for _, file := range all {
		if _, ok := named[file]; ok {
			kept = append(kept, file)
		}
	}
	return kept
}

// statusClaim returns the statusClaim for the turn this state began. A nil
// state has no baseline, and narrows nothing. A turn that follows an
// unfinished one (AfterUnfinishedTurn) skips the overlap rule: the edits it
// saves can be that turn's, made before this turn's capture.
func (s *PrePromptState) statusClaim(repoRoot, sessionID string, named []string, agent agentPaths, related ...string) statusClaim {
	if s == nil {
		return statusClaim{}
	}
	c := newStatusClaim(repoRoot, sessionID, s.Timestamp, s.DirtyTrackedFileStats, named, agent, related)
	if s.AfterUnfinishedTurn {
		c.capturedAt = time.Time{}
	}
	return c
}

// statusClaim returns the statusClaim for the task this state began. A nil
// state has no baseline, and narrows nothing.
func (s *PreTaskState) statusClaim(repoRoot, sessionID string, named []string, agent agentPaths) statusClaim {
	if s == nil {
		return statusClaim{}
	}
	c := newStatusClaim(repoRoot, sessionID, s.Timestamp, s.DirtyTrackedFileStats, named, agent, nil)
	c.forTask = true
	return c
}

func newStatusClaim(repoRoot, sessionID, timestamp string, dirtyTracked map[string]UntrackedFileStat, named []string, agent agentPaths, related []string) statusClaim {
	c := statusClaim{
		repoRoot:     repoRoot,
		sessionID:    sessionID,
		capturedAt:   parseCaptureTime(timestamp),
		dirtyTracked: dirtyTracked,
		named:        named,
		agent:        agent,
	}
	for _, id := range related {
		if id != "" {
			c.related = append(c.related, id)
		}
	}
	return c
}

// parseCaptureTime parses a pre-prompt or pre-task Timestamp; zero when it is
// empty or malformed.
func parseCaptureTime(timestamp string) time.Time {
	t, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return time.Time{}
	}
	return t
}
