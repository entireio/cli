package review

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	reviewtypes "github.com/entireio/cli/cmd/entire/cli/review/types"
)

// maxScopeDiffBytes and maxScopeListedFiles bound what ScopeDiff puts in a
// prompt, so a large change still leaves the model room to read files.
const (
	maxScopeDiffBytes   = 256 * 1024
	maxScopeListedFiles = 200
)

// minFileDiffBytes is the least of a file's diff worth showing in a diff that is
// cut, and maxTextProbe how many files git calls binary are looked at to see
// whether they hold text, none larger than maxTextProbeBytes.
const (
	minFileDiffBytes  = 1024
	maxTextProbe      = 200
	maxTextProbeBytes = 1 << 20
)

// scopeDiffArgs make git print its own diff whatever the repository or the user
// configured. External diff and textconv programs are for reading at a terminal,
// and .gitmodules can leave out a submodule's change. Unlike `git diff`,
// diff-index never writes the user's index.
var scopeDiffArgs = []string{"diff-index", "--find-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--submodule=short", "--ignore-submodules=dirty"}

// lfsPointer finds the text Git LFS commits in place of a file, in a file's diff.
// Any path can be stored that way, with a line in .gitattributes. When the file
// changes, only this line and the size do.
var lfsPointer = regexp.MustCompile(`(?m)^[-+ ]oid sha256:`)

// ScopeDiff renders the changes a review covers as a prompt section, for an
// agent that cannot run git during a review: the diff of the working tree
// against the merge base with baseRef, and the names of untracked files. It
// is "" when nothing changed. omitted says what the section leaves out, in words
// for the user; the section itself tells the reviewer.
//
// The diff is repository content, so it is enclosed in markers it cannot
// contain: they carry a random value.
func ScopeDiff(ctx context.Context, repoRoot, baseRef string) (section, omitted string, err error) {
	base, err := runGit(ctx, repoRoot, "merge-base", "--end-of-options", baseRef, "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("find where the branch left %s: %w", baseRef, err)
	}
	base = strings.TrimSpace(base)
	diff, err := runGit(ctx, repoRoot, append(slices.Clone(scopeDiffArgs), "--patch", base, "--")...)
	if err != nil {
		return "", "", fmt.Errorf("diff against %s: %w", baseRef, err)
	}
	hiddenText, binary, err := binaryChanges(ctx, repoRoot, base)
	if err != nil {
		return "", "", err
	}
	out, err := runGit(ctx, repoRoot, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", "", fmt.Errorf("list untracked files: %w", err)
	}
	untracked := splitNUL(out)
	files := append(splitFileDiffs(diff), hiddenText...)
	if len(files) == 0 && len(binary) == 0 && len(untracked) == 0 {
		return "", "", nil
	}

	var b strings.Builder
	b.WriteString("You may not be able to run git here, so the changes in scope follow. Read the files themselves for context.")
	var omissions, pointers []string
	for _, file := range files {
		if lfsPointer.MatchString(file) {
			pointers = append(pointers, fileDiffName(file))
		}
	}
	if len(files) > 0 {
		shown, cut := cutFileDiffs(files, maxScopeDiffBytes)
		marker := rand.Text()
		fmt.Fprintf(&b, "\n\n----- begin diff %s -----\n%s----- end diff %s -----", marker, shown, marker)
		if len(cut) > 0 {
			fmt.Fprintf(&b, "\n\nThe diff is cut off: it does not show all of the change to %d of %d files. Read them, and say in your report that you did not see all of the diff. Files cut:\n", len(cut), len(files))
			writeFileList(&b, cut)
			omissions = append(omissions, fmt.Sprintf("the diff is too large, and %d of %d changed files are cut", len(cut), len(files)))
		}
	}
	if len(binary) > 0 {
		b.WriteString("\n\nThese files changed too, but git takes them for binary, so their change is not shown. Read each one that could hold code or settings, and name in your report those whose change you could not check:\n")
		writeFileList(&b, binary)
		omissions = append(omissions, fmt.Sprintf("the changes to %s git takes for binary are not shown", pluralFiles(len(binary))))
	}
	if len(pointers) > 0 {
		b.WriteString("\n\nThese files are stored with Git LFS, so the diff shows only a pointer and not what changed. Read each one that could hold code or settings, and say in your report that you did not see its change:\n")
		writeFileList(&b, pointers)
		omissions = append(omissions, fmt.Sprintf("the changes to %s stored with Git LFS are not shown", pluralFiles(len(pointers))))
	}
	if len(untracked) > 0 {
		b.WriteString("\n\nNew files git does not track yet, also in scope. Read each one:\n")
		writeFileList(&b, untracked)
	}
	return b.String(), strings.Join(omissions, "; "), nil
}

// addScopeDiff puts the changes in scope in cfg for a reviewer that cannot run
// git, and tells the user if they do not all fit.
func addScopeDiff(ctx context.Context, errOut io.Writer, name string, reviewer reviewtypes.AgentReviewer, repoRoot string, cfg *reviewtypes.RunConfig) error {
	r, ok := reviewer.(interface{ NeedsScopeDiff() bool })
	if !ok || !r.NeedsScopeDiff() || cfg.ScopeBaseRef == "" {
		return nil
	}
	section, omitted, err := ScopeDiff(ctx, repoRoot, cfg.ScopeBaseRef)
	if err != nil {
		return err
	}
	cfg.ScopeDiff = section
	if omitted != "" {
		fmt.Fprintf(errOut, "Warning: %s cannot run git and is not given every change: %s. It is told to read those files and to report what it could not check.\n", name, omitted)
	}
	return nil
}

func pluralFiles(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

// binaryChanges looks at the changed files whose diff git does not print. A
// branch can cause that for any file, with a line in .gitattributes or a NUL
// byte in the file. Those without a NUL byte come back as text diffs, and the
// names of the others in binary.
func binaryChanges(ctx context.Context, repoRoot, base string) (text []string, binary []string, err error) {
	out, err := runGit(ctx, repoRoot, append(slices.Clone(scopeDiffArgs), "--numstat", "-z", base, "--")...)
	if err != nil {
		return nil, nil, fmt.Errorf("list binary changes: %w", err)
	}
	// Each entry is "added TAB deleted TAB path", with "-" twice for a file git
	// takes for binary. For a rename the path is empty, and the old and the new
	// one follow.
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	probed := 0
	for i := 0; i < len(fields); i++ {
		stat, name, _ := strings.Cut(fields[i], "\t")
		deleted, name, _ := strings.Cut(name, "\t")
		names := []string{name}
		if name == "" && i+2 < len(fields) {
			names = fields[i+1 : i+3]
			i += 2
		}
		if stat != "-" || deleted != "-" {
			continue
		}
		probed++
		if probed <= maxTextProbe {
			// Names are not patterns.
			diffNames := func(arg string) (string, error) {
				args := append([]string{"--literal-pathspecs"}, scopeDiffArgs...)
				return runGit(ctx, repoRoot, append(append(args, "--patch", arg, base, "--"), names...)...)
			}
			diff, err := diffNames("--no-text")
			if err != nil {
				return nil, nil, fmt.Errorf("diff %q: %w", names, err)
			}
			if len(splitFileDiffs(diff)) == 0 {
				continue // only its timestamp changed
			}
			if smallEnoughToProbe(ctx, repoRoot, base, names) {
				if diff, err = diffNames("--text"); err != nil {
					return nil, nil, fmt.Errorf("diff %q as text: %w", names, err)
				}
				if !strings.Contains(diff, "\x00") {
					text = append(text, splitFileDiffs(diff)...)
					continue
				}
			}
		}
		binary = append(binary, names[len(names)-1])
	}
	return text, binary, nil
}

func smallEnoughToProbe(ctx context.Context, repoRoot, base string, names []string) bool {
	for _, name := range names {
		if info, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(name))); err == nil && info.Size() > maxTextProbeBytes {
			return false
		}
		out, err := runGit(ctx, repoRoot, "cat-file", "-s", base+":"+name)
		if err != nil {
			continue // not in the base
		}
		if size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64); err != nil || size > maxTextProbeBytes {
			return false
		}
	}
	return true
}

const fileDiffHeader = "diff --git "

// splitFileDiffs splits a diff into one part per file. Every line of a file's
// content starts with a space, a sign or a backslash, so it cannot look like the
// header of the next one. A part that is only a header is left out: diff-index
// prints that for a file whose timestamp changed and nothing else.
func splitFileDiffs(diff string) []string {
	var files []string
	for diff != "" {
		end := len(diff)
		if next := strings.Index(diff[1:], "\n"+fileDiffHeader); next >= 0 {
			end = next + 2
		}
		file := strings.TrimSuffix(diff[:end], "\n") + "\n"
		if strings.Count(file, "\n") > 1 {
			files = append(files, file)
		}
		diff = diff[end:]
	}
	return files
}

// fileDiffName returns the paths in a file diff's header line.
func fileDiffName(file string) string {
	header, _, _ := strings.Cut(strings.TrimPrefix(file, fileDiffHeader), "\n")
	return header
}

// cutFileDiffs joins the diffs and keeps them within limit. Every file gets its
// share, so that large ones cannot push a small one out. cut names the files
// that are not shown in full, by the paths in their header line.
func cutFileDiffs(files []string, limit int) (shown string, cut []string) {
	share := fairShare(files, limit)
	var b strings.Builder
	for _, file := range files {
		part := cutAtLine(file, max(min(share, limit-b.Len()), 0))
		if len(part) < len(file) {
			cut = append(cut, fileDiffName(file))
			if part != "" && !strings.HasSuffix(part, "\n") {
				part = cutAtLine(part, len(part)-1) + "\n"
			}
		}
		b.WriteString(part)
	}
	return b.String(), cut
}

// fairShare returns the most bytes a file may take so that all fit in limit:
// what small files leave over goes to the larger ones. With too many files for
// minFileDiffBytes each, the last ones get nothing.
func fairShare(files []string, limit int) int {
	sizes := make([]int, len(files))
	for i, file := range files {
		sizes[i] = len(file)
	}
	slices.Sort(sizes)
	for i, size := range sizes {
		if share := limit / (len(sizes) - i); size > share {
			return max(share, minFileDiffBytes)
		}
		limit -= size
	}
	return math.MaxInt // all fit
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
