package review

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"unicode/utf8"
)

// maxScopeDiffBytes and maxScopeListedFiles bound what ScopeDiff puts in a
// prompt, so a large change still leaves the model room to read files.
const (
	maxScopeDiffBytes   = 256 * 1024
	maxScopeListedFiles = 200
)

// ScopeDiff renders the changes a review covers as a prompt section, for an
// agent that cannot run git during a review: the diff of the working tree
// against the merge base with baseRef, and the names of untracked files. It
// says so when it leaves anything out. It returns "" when nothing changed.
//
// The diff is repository content, so it is enclosed in markers it cannot
// contain: they carry a random value.
func ScopeDiff(ctx context.Context, repoRoot, baseRef string) (string, error) {
	base, err := runGit(ctx, repoRoot, "merge-base", "--end-of-options", baseRef, "HEAD")
	if err != nil {
		return "", fmt.Errorf("find where the branch left %s: %w", baseRef, err)
	}
	// The user's external diff and textconv programs are for reading at a
	// terminal; the prompt takes git's own output.
	diff, err := runGit(ctx, repoRoot, "--no-optional-locks", "diff", "--no-ext-diff", "--no-textconv", "--no-color", strings.TrimSpace(base), "--")
	if err != nil {
		return "", fmt.Errorf("diff against %s: %w", baseRef, err)
	}
	out, err := runGit(ctx, repoRoot, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", fmt.Errorf("list untracked files: %w", err)
	}
	untracked := splitNUL(out)
	if strings.TrimSpace(diff) == "" && len(untracked) == 0 {
		return "", nil
	}

	var b strings.Builder
	b.WriteString("You may not be able to run git here, so the changes in scope follow. Read the files themselves for context.")
	marker := rand.Text()
	if strings.TrimSpace(diff) != "" {
		shown := cutAtLine(diff, maxScopeDiffBytes)
		fmt.Fprintf(&b, "\n\n----- begin diff %s -----\n%s", marker, shown)
		if !strings.HasSuffix(shown, "\n") {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "----- end diff %s -----", marker)
		if len(shown) < len(diff) {
			names, err := runGit(ctx, repoRoot, "--no-optional-locks", "diff", "--name-only", "-z", strings.TrimSpace(base), "--")
			if err != nil {
				return "", fmt.Errorf("list changed files: %w", err)
			}
			fmt.Fprintf(&b, "\n\nThe diff is cut off: it shows %d of %d bytes. Say in your report that you did not see all of it. All changed files:\n", len(shown), len(diff))
			writeFileList(&b, splitNUL(names))
		}
	}
	if len(untracked) > 0 {
		b.WriteString("\n\nNew files git does not track yet, also in scope. Read each one:\n")
		writeFileList(&b, untracked)
	}
	return b.String(), nil
}

// writeFileList writes one quoted path per line: a file name can hold a line
// break, which would otherwise read as prompt text.
func writeFileList(b *strings.Builder, files []string) {
	for i, file := range files {
		if i == maxScopeListedFiles {
			fmt.Fprintf(b, "- and %d more\n", len(files)-i)
			return
		}
		fmt.Fprintf(b, "- %q\n", file)
	}
}

// cutAtLine returns at most limit bytes of s, ending at a line break when
// there is one and never inside a character.
func cutAtLine(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[:i+1]
	}
	for len(s) > 0 {
		if r, size := utf8.DecodeLastRuneInString(s); r != utf8.RuneError || size > 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}
