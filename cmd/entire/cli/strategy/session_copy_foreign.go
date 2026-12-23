package strategy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/redact"
)

// A session copy holds every turn after the link, including turns the
// session ran in other repositories. Those turns are redacted with the other
// repository's rules too, in a child running there (the redact package holds
// one configuration per process), before the copy's own repository's rules
// apply: the union of both repositories' rules and the user's. A turn whose
// repository's rules cannot be applied is left out of the copy.

// SessionCopyRedactCmdName is the hidden command that redacts JSONL lines
// from stdin with the rules of the repository it runs in.
const SessionCopyRedactCmdName = "__session_ref_redact"

// maxForeignRepositories bounds the children one copy write runs; turns in
// further repositories are left out.
const maxForeignRepositories = 8

// foreignRedactTimeout bounds one child.
const foreignRedactTimeout = 2 * time.Minute

// redactInRepo redacts lines with the rules of the repository dir is in and
// returns them with that rule set's fingerprint; tests replace it.
var redactInRepo = redactInRepoChild

func redactInRepoChild(ctx context.Context, dir string, lines []byte) ([]byte, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, "", fmt.Errorf("find the entire binary: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, foreignRedactTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, SessionCopyRedactCmdName)
	cmd.Dir = dir
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	cmd.Stdin = bytes.NewReader(lines)
	out, err := cmd.Output()
	if err != nil {
		return nil, "", fmt.Errorf("redact with another repository's rules: %w", err)
	}
	ruleset, rest, ok := bytes.Cut(out, []byte("\n"))
	if !ok || len(ruleset) == 0 {
		return nil, "", errors.New("redact with another repository's rules: no rule set fingerprint")
	}
	return rest, string(ruleset), nil
}

// RedactWithThisRepository is the hidden command's work: it redacts data, a
// session's JSONL lines, with the rules of the repository the process runs
// in, failing closed when a rule or scanner cannot be loaded. It returns the
// lines and the fingerprint of the rules applied.
func RedactWithThisRepository(ctx context.Context, data []byte) ([]byte, string, error) {
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		return nil, "", fmt.Errorf("not in a repository: %w", err)
	}
	if err := EnsureRedactionConfigured(ctx); err != nil {
		return nil, "", fmt.Errorf("redaction: %w", err)
	}
	if err := RedactionRulesUnloaded(); err != nil {
		return nil, "", fmt.Errorf("redaction rules not applied: %w", err)
	}
	redacted, err := redactSessionJSONLBytes(ctx, data)
	if err != nil {
		return nil, "", err
	}
	return redacted.Bytes(), redact.ConfigFingerprint(), nil
}

// redactForeignTurns returns data with the lines of turns run in a
// repository other than the copy's (own worktrees, ownCommonDir) redacted
// with that repository's rules too. A line's turn runs where its cwd says
// (lineCwd), or where the line before it ran. Lines whose directory cannot
// be checked, or whose repository's rules cannot be applied, are dropped.
//
// The result for the session's complete lines is kept per copy (cache, see
// foreignCache): a later write whose data starts with the same bytes reuses
// it and sends each other repository only its new lines, so a session is not
// re-sent whole on every write, and a child that fails later cannot change
// lines already written. The kept result stops before the first line a child
// failed on, or whose folder exists but could not be checked, so those
// lines are tried again. Every write still asks each
// other repository for its current rule set; a changed one redoes the whole
// session.
func redactForeignTurns(ctx context.Context, data []byte, own []string, ownCommonDir string, cache foreignCache) []byte {
	ownKey := foreignOwnKey(own, ownCommonDir)
	if entry, ok := cache.load(data, ownKey); ok {
		if out, next, ok := redactForeignFrom(ctx, data, own, ownCommonDir, ownKey, entry); ok {
			cache.store(next)
			return out
		}
	}
	out, next, _ := redactForeignFrom(ctx, data, own, ownCommonDir, ownKey, foreignCacheEntry{})
	cache.store(next)
	return out
}

// redactForeignFrom redacts data after the prefix entry covers, reusing the
// entry's output for that prefix, and returns the output and the entry to
// keep. It reports false, having redacted nothing to keep, when another
// repository's rules changed since entry was kept.
func redactForeignFrom(ctx context.Context, data []byte, own []string, ownCommonDir, ownKey string, entry foreignCacheEntry) ([]byte, foreignCacheEntry, bool) {
	lines := splitLinesKeepEnds(data[entry.SourceBytes:])
	// The source's own line lengths: redaction changes the lines in place.
	sourceLen := make([]int, len(lines))
	for i, line := range lines {
		sourceLen[i] = len(line)
	}
	owner, dirOf, firstLine, unchecked := lineOwners(ctx, lines, own, ownCommonDir, entry.Cur, entry.Repos)
	// A folder that could not be checked may be checkable later: nothing
	// from its first line on is kept.
	failedAt := unchecked
	rulesets := map[string]string{}
	for commonDir, dir := range dirOf {
		ruleset, failed, ok := redactLinesOf(ctx, lines, owner, commonDir, dir)
		if !ok {
			failedAt = min(failedAt, failed)
			continue
		}
		if prev, seen := entry.Repos[commonDir]; seen && prev.Ruleset != ruleset && entry.SourceBytes > 0 {
			return nil, foreignCacheEntry{}, false
		}
		rulesets[commonDir] = ruleset
	}
	var out bytes.Buffer
	out.Write(entry.Out)
	next := foreignCacheEntry{OwnKey: ownKey, SourceBytes: entry.SourceBytes, Cur: entry.Cur, Repos: map[string]foreignRepo{}}
	for commonDir, r := range entry.Repos {
		next.Repos[commonDir] = r
	}
	kept := out.Len()
	for i, line := range lines {
		if owner[i] != dropLine {
			out.Write(line)
		}
		// Keep only complete lines before the first failure.
		if i < failedAt && bytes.HasSuffix(line, []byte("\n")) {
			kept = out.Len()
			next.SourceBytes += sourceLen[i]
			next.Cur = owner[i]
		} else {
			failedAt = min(failedAt, i)
		}
	}
	for commonDir, dir := range dirOf {
		r := foreignRepo{Dir: dir, Ruleset: rulesets[commonDir]}
		if prev, seen := entry.Repos[commonDir]; seen && r.Ruleset == "" {
			r.Ruleset = prev.Ruleset
		}
		if _, seen := entry.Repos[commonDir]; !seen && (firstLine[commonDir] >= failedAt || r.Ruleset == "") {
			continue
		}
		next.Repos[commonDir] = r
	}
	next.Out = append([]byte(nil), out.Bytes()[:kept]...)
	next.SourceHash = hashHex(data[:next.SourceBytes])
	return out.Bytes(), next, true
}

// lineOwners returns, per line, "" for a line kept as is, a common dir for a
// line of another repository, or dropLine; for each other repository's
// common dir, a directory in it; the first line each repository not in
// known owns; and the first line whose folder could not be checked
// (classifyCwd) but still exists, or len(lines). The first line without a cwd belongs to
// cur, the turn the lines before them ran in; known are the repositories
// those lines already counted. Turns in repositories past
// maxForeignRepositories are dropped.
func lineOwners(ctx context.Context, lines [][]byte, own []string, ownCommonDir, cur string, known map[string]foreignRepo) ([]string, map[string]string, map[string]int, int) {
	owner := make([]string, len(lines))
	dirOf := map[string]string{}
	for commonDir, r := range known {
		dirOf[commonDir] = r.Dir
	}
	firstLine := map[string]int{}
	unchecked := len(lines)
	cache := map[string]string{}
	for i, line := range lines {
		if cwd, ok := lineCwd(line); ok {
			_, capped := cache[cwd]
			cur = classifyCwd(ctx, cwd, own, ownCommonDir, cache)
			if cur == dropLine && !capped && !folderGone(cwd) {
				unchecked = min(unchecked, i)
			}
			_, seen := dirOf[cur]
			switch {
			case cur == "" || cur == dropLine || seen:
			case len(dirOf) >= maxForeignRepositories:
				cache[cwd] = dropLine
				cur = dropLine
			default:
				dirOf[cur] = cwd
				firstLine[cur] = i
			}
		}
		owner[i] = cur
	}
	return owner, dirOf, firstLine, unchecked
}

// folderGone reports whether cwd no longer exists: unlike a folder git
// cannot read, it does not come back, so its lines are kept as left out.
func folderGone(cwd string) bool {
	_, err := os.Stat(cwd)
	return errors.Is(err, fs.ErrNotExist)
}

// redactLinesOf redacts, in place, the lines owned by commonDir with the
// rules of the repository dir is in, and returns that rule set's
// fingerprint. If it cannot, it marks those lines dropLine and returns the
// first of them (or len(lines) when it had none) and false.
func redactLinesOf(ctx context.Context, lines [][]byte, owner []string, commonDir, dir string) (string, int, bool) {
	var batch bytes.Buffer
	var idx []int
	for i, o := range owner {
		if o == commonDir {
			batch.Write(withNewline(lines[i]))
			idx = append(idx, i)
		}
	}
	out, ruleset, err := redactInRepo(ctx, dir, batch.Bytes())
	redactedLines := splitLinesKeepEnds(out)
	if err == nil && len(redactedLines) != len(idx) {
		err = errors.New("the child returned a different number of lines")
	}
	if err != nil {
		logging.Warn(logging.WithComponent(ctx, "session-copy"), "turns in another repository left out of a session copy",
			slog.Int("lines", len(idx)), slog.String("error", err.Error()))
		for _, i := range idx {
			owner[i] = dropLine
		}
		if len(idx) == 0 {
			return "", len(lines), false
		}
		return "", idx[0], false
	}
	for k, i := range idx {
		// A last line without a newline keeps having none.
		if !bytes.HasSuffix(lines[i], []byte("\n")) {
			redactedLines[k] = bytes.TrimSuffix(redactedLines[k], []byte("\n"))
		}
		lines[i] = redactedLines[k]
	}
	return ruleset, 0, true
}

// dropLine marks a line left out of the copy.
const dropLine = "\x00drop"

// classifyCwd says where a turn in cwd ran: "" for the copy's own
// repository or a directory in no repository, another repository's common
// dir, or dropLine when cwd cannot be checked (it no longer exists, or git
// fails on it other than with its discovery verdict of no repository). A
// folder in one of the copy's own worktrees is still checked, since a
// separate repository can be nested there (a submodule, a gitignored clone);
// only a worktree's root, or a folder in one that no longer exists, is taken
// as the copy's own without asking git; one that cannot be read is left out.
func classifyCwd(ctx context.Context, cwd string, own []string, ownCommonDir string, cache map[string]string) string {
	if v, ok := cache[cwd]; ok {
		return v
	}
	v := ""
	switch info, statErr := os.Stat(cwd); {
	case slices.ContainsFunc(own, func(root string) bool { return filepath.Clean(root) == filepath.Clean(cwd) }):
	case errors.Is(statErr, fs.ErrNotExist) && insideAny(cwd, own):
	case statErr != nil || !info.IsDir():
		v = dropLine
	default:
		cd, err := gitdir.CommonDirForPath(ctx, cwd)
		if err != nil {
			// Only git's discovery verdict means a folder in no repository;
			// any other failure (a .git file pointing nowhere included)
			// cannot say where the turn ran.
			if !paths.NoRepositoryFound(err) {
				v = dropLine
			}
			break
		}
		if cd = resolvedPath(cd); cd != resolvedPath(ownCommonDir) {
			v = cd
		}
	}
	cache[cwd] = v
	return v
}

// lineCwd returns the directory a JSONL line records its turn running in:
// its top-level cwd, or for the Codex rollout lines that carry it
// (session_meta, turn_context) the payload's cwd.
func lineCwd(line []byte) (string, bool) {
	if cwd, ok := topLevelCwd(line); ok {
		return cwd, true
	}
	return codex.RolloutLineCwd(line)
}

// topLevelCwd returns a line's top-level cwd field (Claude Code and agents
// shaped like it).
func topLevelCwd(line []byte) (string, bool) {
	if !bytes.Contains(line, []byte(`"cwd"`)) {
		return "", false
	}
	var obj struct {
		Cwd *string `json:"cwd"`
	}
	if json.Unmarshal(bytes.TrimRight(line, "\r\n"), &obj) != nil || obj.Cwd == nil || *obj.Cwd == "" {
		return "", false
	}
	return *obj.Cwd, true
}

// splitLinesKeepEnds splits data into lines, each keeping its newline.
func splitLinesKeepEnds(data []byte) [][]byte {
	var lines [][]byte
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			lines = append(lines, data)
			break
		}
		lines, data = append(lines, data[:i+1]), data[i+1:]
	}
	return lines
}

func withNewline(line []byte) []byte {
	if bytes.HasSuffix(line, []byte("\n")) {
		return line
	}
	return append(append([]byte(nil), line...), '\n')
}
