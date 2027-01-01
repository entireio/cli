package strategy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

const (
	inlineHookBegin = "# BEGIN Entire CLI hooks"
	inlineHookEnd   = "# END Entire CLI hooks"
	wrappedHookHead = "#!/bin/sh\n# " + entireHookMarker + "\n"
)

// indexGitHooks checks only the managed paths, without walking the worktree or
// refreshing the index. Keep the current repository selectors, including any
// GIT_INDEX_FILE deliberately set by the caller.
func indexGitHooks(ctx context.Context, hooksDir string, specs []hookSpec) error {
	if len(specs) == 0 {
		return nil
	}
	worktree, err := paths.WorktreeRoot(ctx)
	if errors.Is(err, paths.ErrNoWorkTree) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve worktree for tracked hooks: %w", err)
	}
	dir, top := resolvedPath(hooksDir), resolvedPath(worktree)
	if !paths.IsSubpath(top, dir) {
		return nil
	}
	common, err := gitdir.CommonDir(ctx)
	if err != nil {
		return fmt.Errorf("resolve git common directory for hooks: %w", err)
	}
	if paths.IsSubpath(resolvedPath(common), dir) {
		return nil
	}

	args := []string{"ls-files", "--full-name", "--stage", "-z", "--"}
	byPath := make(map[string]*hookSpec, len(specs))
	for i := range specs {
		rel, err := filepath.Rel(top, filepath.Join(dir, specs[i].name))
		if err != nil {
			return fmt.Errorf("resolve hook path: %w", err)
		}
		name := filepath.ToSlash(rel)
		args = append(args, ":(top,literal)"+name)
		byPath[name] = &specs[i]
	}
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return fmt.Errorf("read tracked git hooks: %w", err)
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		meta, name, _ := strings.Cut(entry, "\t")
		if spec := byPath[name]; spec != nil {
			mode, _, _ := strings.Cut(meta, " ")
			if !strings.HasSuffix(meta, " 0") {
				mode = "unmerged"
			}
			spec.indexMode = mode
		}
	}
	return nil
}

// installTrackedHook handles project hooks before the backup-and-chain path
// can move them. A standalone Entire wrapper keeps its existing install path.
func installTrackedHook(root *os.Root, spec hookSpec) (handled, written bool, err error) {
	if spec.indexMode != "" && spec.indexMode != "100644" && spec.indexMode != "100755" {
		return skipTrackedHook(spec.name)
	}
	info, err := root.Lstat(spec.name)
	if errors.Is(err, fs.ErrNotExist) {
		return true, false, nil
	}
	if err != nil {
		return true, false, fmt.Errorf("stat %s hook: %w", spec.name, err)
	}
	if !info.Mode().IsRegular() {
		return skipTrackedHook(spec.name)
	}
	data, err := osroot.ReadFileNoFollow(root, spec.name)
	if err != nil {
		return true, false, unclassifiableHookError(root.Name(), spec.name, err)
	}
	content := string(data)
	if strings.HasPrefix(content, wrappedHookHead) || strings.HasPrefix(content, strings.ReplaceAll(wrappedHookHead, "\n", "\r\n")) {
		return false, false, nil
	}
	original, err := stripInlineHook(content)
	if err != nil {
		return true, false, fmt.Errorf("read %s hook: %w", spec.name, err)
	}
	head, project, hasNewline := strings.Cut(original, "\n")
	if !shellHookShebang(head) {
		return skipTrackedHook(spec.name)
	}
	eol := "\n"
	if strings.HasSuffix(head, "\r") {
		head = strings.TrimSuffix(head, "\r")
		eol = "\r\n"
	}
	body := strings.TrimPrefix(spec.content, wrappedHookHead)
	if spec.name == postRewriteHook {
		body = inlinePostRewriteBody(body)
	}
	block := inlineHookBegin + "\n" + body + inlineHookEnd + "\n"
	if !hasNewline {
		// An end marker at EOF records that the original shebang had no LF.
		block = strings.TrimSuffix(block, "\n")
	}
	updated := head + eol + strings.ReplaceAll(block, "\n", eol) + project
	if updated == content {
		return true, false, nil
	}
	if err := jsonutil.WriteFileAtomicIn(root, spec.name, []byte(updated), info.Mode().Perm()); err != nil {
		return true, false, fmt.Errorf("update tracked %s hook: %w", spec.name, err)
	}
	return true, true, nil
}

func skipTrackedHook(name string) (handled, written bool, err error) {
	fmt.Fprintf(stderrWriter, "[entire] Skipping tracked %s hook. Entire can only edit a regular shell script with a resolved index entry.\n", name)
	return true, false, nil
}

func shellHookShebang(line string) bool {
	shebang, ok := strings.CutPrefix(line, "#!")
	fields := strings.Fields(shebang)
	if !ok || len(fields) == 0 {
		return false
	}
	if path.Base(fields[0]) == "env" {
		fields = fields[1:]
		if len(fields) > 0 && fields[0] == "-S" {
			fields = fields[1:]
		}
	}
	if len(fields) == 0 {
		return false
	}
	switch path.Base(fields[0]) {
	case "sh", "bash", "dash", "ash", "ksh", "mksh", "zsh":
		return true
	default:
		return false
	}
}

func hasInlineHook(content string) bool {
	_, _, begin := findHookMarker(content, inlineHookBegin)
	_, _, end := findHookMarker(content, inlineHookEnd)
	return begin || end
}

func findHookMarker(content, marker string) (start, end int, found bool) {
	for line := range strings.Lines(content) {
		end = start + len(line)
		if strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r") == marker {
			return start, end, true
		}
		start = end
	}
	return 0, 0, false
}

func stripInlineHook(content string) (string, error) {
	start, _, begin := findHookMarker(content, inlineHookBegin)
	endStart, end, closed := findHookMarker(content, inlineHookEnd)
	switch {
	case !begin && !closed:
		return content, nil
	case !begin || !closed || start >= endStart:
		return "", errors.New("incomplete Entire inline hook markers")
	}
	project := content[:start] + content[end:]
	if !strings.HasSuffix(content[endStart:end], "\n") && strings.Count(project, "\n") == 1 {
		project = strings.TrimSuffix(strings.TrimSuffix(project, "\n"), "\r")
	}
	return project, nil
}

func removeInlineHook(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("stat hook: %w", err)
	}
	data, err := osroot.ReadFileNoFollow(root, name)
	if err != nil {
		return fmt.Errorf("read hook: %w", err)
	}
	original, err := stripInlineHook(string(data))
	if err != nil || original == string(data) {
		return err
	}
	if err := jsonutil.WriteFileAtomicIn(root, name, []byte(original), info.Mode().Perm()); err != nil {
		return fmt.Errorf("remove inline block: %w", err)
	}
	return nil
}

// post-rewrite also passes a ref list on stdin. Replay it for the rest of the
// script without installing an EXIT trap in the project's hook.
func inlinePostRewriteBody(body string) string {
	return `if _entire_stdin="$(mktemp "${TMPDIR:-/tmp}/entire-post-rewrite.XXXXXX")"; then
if cat > "$_entire_stdin"; then
` + strings.Replace(body, postRewriteInvocation, postRewriteInvocationReplay, 1) +
		`exec < "$_entire_stdin"
fi
rm -f "$_entire_stdin"
fi
`
}
