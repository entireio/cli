package strategy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// redactInRepo redacts lines with the rules of the repository dir is in;
// tests replace it.
var redactInRepo = redactInRepoChild

func redactInRepoChild(ctx context.Context, dir string, lines []byte) ([]byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the entire binary: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, foreignRedactTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, SessionCopyRedactCmdName)
	cmd.Dir = dir
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	cmd.Stdin = bytes.NewReader(lines)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("redact with another repository's rules: %w", err)
	}
	return out, nil
}

// RedactWithThisRepository is the hidden command's work: it redacts data, a
// session's JSONL lines, with the rules of the repository the process runs
// in, failing closed when a rule or scanner cannot be loaded.
func RedactWithThisRepository(ctx context.Context, data []byte) ([]byte, error) {
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		return nil, fmt.Errorf("not in a repository: %w", err)
	}
	if err := EnsureRedactionConfigured(ctx); err != nil {
		return nil, fmt.Errorf("redaction: %w", err)
	}
	if err := RedactionRulesUnloaded(); err != nil {
		return nil, fmt.Errorf("redaction rules not applied: %w", err)
	}
	redacted, err := redactSessionJSONLBytes(ctx, data)
	if err != nil {
		return nil, err
	}
	return redacted.Bytes(), nil
}

// redactForeignTurns returns data with the lines of turns run in a
// repository other than the copy's (own worktrees, ownCommonDir) redacted
// with that repository's rules too. A line's turn runs where its cwd says
// (lineCwd), or where the line before it ran. Lines whose directory cannot
// be checked, or whose repository's rules cannot be applied, are dropped.
func redactForeignTurns(ctx context.Context, data []byte, own []string, ownCommonDir string) []byte {
	lines := splitLinesKeepEnds(data)
	owner, dirOf := lineOwners(ctx, lines, own, ownCommonDir)
	if len(dirOf) == 0 && !slices.Contains(owner, dropLine) {
		return data
	}
	for commonDir, dir := range dirOf {
		redactLinesOf(ctx, lines, owner, commonDir, dir)
	}
	var out bytes.Buffer
	for i, line := range lines {
		if owner[i] != dropLine {
			out.Write(line)
		}
	}
	return out.Bytes()
}

// lineOwners returns, per line, "" for a line kept as is, a common dir for a
// line of another repository, or dropLine; and for each other repository's
// common dir, a directory in it. Turns in repositories past
// maxForeignRepositories are dropped.
func lineOwners(ctx context.Context, lines [][]byte, own []string, ownCommonDir string) ([]string, map[string]string) {
	owner := make([]string, len(lines))
	dirOf := map[string]string{}
	cache := map[string]string{}
	cur := ""
	for i, line := range lines {
		if cwd, ok := lineCwd(line); ok {
			cur = classifyCwd(ctx, cwd, own, ownCommonDir, cache)
			_, seen := dirOf[cur]
			switch {
			case cur == "" || cur == dropLine || seen:
			case len(dirOf) >= maxForeignRepositories:
				cache[cwd] = dropLine
				cur = dropLine
			default:
				dirOf[cur] = cwd
			}
		}
		owner[i] = cur
	}
	return owner, dirOf
}

// redactLinesOf redacts, in place, the lines owned by commonDir with the
// rules of the repository dir is in, or marks them dropLine if it cannot.
func redactLinesOf(ctx context.Context, lines [][]byte, owner []string, commonDir, dir string) {
	var batch bytes.Buffer
	var idx []int
	for i, o := range owner {
		if o == commonDir {
			batch.Write(withNewline(lines[i]))
			idx = append(idx, i)
		}
	}
	out, err := redactInRepo(ctx, dir, batch.Bytes())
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
		return
	}
	for k, i := range idx {
		// A last line without a newline keeps having none.
		if !bytes.HasSuffix(lines[i], []byte("\n")) {
			redactedLines[k] = bytes.TrimSuffix(redactedLines[k], []byte("\n"))
		}
		lines[i] = redactedLines[k]
	}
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
// as the copy's own without asking git.
func classifyCwd(ctx context.Context, cwd string, own []string, ownCommonDir string, cache map[string]string) string {
	if v, ok := cache[cwd]; ok {
		return v
	}
	v := ""
	switch info, statErr := os.Stat(cwd); {
	case slices.ContainsFunc(own, func(root string) bool { return filepath.Clean(root) == filepath.Clean(cwd) }):
	case statErr != nil && insideAny(cwd, own):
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
