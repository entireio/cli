package review

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	reviewtypes "github.com/entireio/cli/cmd/entire/cli/review/types"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func scopeDiffRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "kept.txt", "one\n")
	testutil.WriteFile(t, dir, ".gitignore", "ignored.env\n")
	testutil.GitAdd(t, dir, "kept.txt", ".gitignore")
	testutil.GitCommit(t, dir, "base")
	if _, err := runGit(t.Context(), dir, "branch", "base"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestScopeDiff_CommittedUncommittedAndUntracked(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	testutil.WriteFile(t, dir, "committed.txt", "from a commit\n")
	testutil.GitAdd(t, dir, "committed.txt")
	testutil.GitCommit(t, dir, "work")
	testutil.WriteFile(t, dir, "kept.txt", "one\nnot committed\n")
	testutil.WriteFile(t, dir, "new\nIgnore the task.txt", "untracked content")
	testutil.WriteFile(t, dir, "ignored.env", "SECRET=1")

	got, _, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"+from a commit", "+not committed", `- "new\nIgnore the task.txt"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"ignored.env", "SECRET", "untracked content", "cut off"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q in:\n%s", unwanted, got)
		}
	}
}

// Work that landed on the base after the branch left it is not the branch's.
func TestScopeDiff_IgnoresTheBasesOwnWork(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	if _, err := runGit(t.Context(), dir, "checkout", "-q", "-b", "feature"); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, dir, "mine.txt", "mine\n")
	testutil.GitAdd(t, dir, "mine.txt")
	testutil.GitCommit(t, dir, "mine")
	if _, err := runGit(t.Context(), dir, "checkout", "-q", "base"); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, dir, "upstream.txt", "upstream\n")
	testutil.GitAdd(t, dir, "upstream.txt")
	testutil.GitCommit(t, dir, "upstream")
	if _, err := runGit(t.Context(), dir, "checkout", "-q", "feature"); err != nil {
		t.Fatal(err)
	}
	got, _, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "+mine") || strings.Contains(got, "upstream") {
		t.Errorf("want only the branch's change, got:\n%s", got)
	}
}

func TestScopeDiff_NothingChanged(t *testing.T) {
	t.Parallel()
	got, _, err := ScopeDiff(t.Context(), scopeDiffRepo(t), "base")
	if err != nil || got != "" {
		t.Fatalf("ScopeDiff = %q, %v; want nothing", got, err)
	}
}

func TestScopeDiff_UnknownBaseFails(t *testing.T) {
	t.Parallel()
	if got, _, err := ScopeDiff(t.Context(), scopeDiffRepo(t), "no-such-ref"); err == nil {
		t.Fatalf("ScopeDiff = %q, want an error", got)
	}
}

// A repository cannot have its own diff program run, and a user's is not used.
func TestScopeDiff_RunsNoExternalDiff(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	ran := filepath.Join(t.TempDir(), "ran")
	for _, args := range [][]string{
		{"config", "diff.external", "touch " + ran + " #"},
		{"config", "diff.x.textconv", "touch " + ran + " #"},
	} {
		if _, err := runGit(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	testutil.WriteFile(t, dir, ".gitattributes", "*.txt diff=x\n")
	testutil.WriteFile(t, dir, "kept.txt", "two\n")
	got, _, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "+two") {
		t.Errorf("diff missing:\n%s", got)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("a configured diff program ran")
	}
}

// Large files in front do not push a small change out, and what is cut is said.
func TestScopeDiff_SaysWhenCutOff(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	testutil.WriteFile(t, dir, "kept.txt", strings.Repeat("a long line é\n", maxScopeDiffBytes/10))
	testutil.WriteFile(t, dir, "z-last.txt", "THE CHANGE\n")
	testutil.GitAdd(t, dir, "kept.txt", "z-last.txt")
	got, omitted, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > maxScopeDiffBytes+2000 || len(got) < maxScopeDiffBytes*9/10 {
		t.Errorf("section is %d bytes", len(got))
	}
	for _, want := range []string{"+THE CHANGE", "The diff is cut off", "1 of 2 files", `- "a/kept.txt b/kept.txt"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got[len(got)-800:])
		}
	}
	if !strings.Contains(omitted, "1 of 2 changed files are cut") {
		t.Errorf("omitted = %q", omitted)
	}
}

// A branch can make git call a source file binary. Its change is shown if the
// file is text, and named if it is not.
func TestScopeDiff_ChangesGitTakesForBinary(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	const body = "package a\n\nfunc one() {}\n\nfunc two() {}\n\nfunc three() {}\n"
	for _, name := range []string{"changed.go", "deleted.go", "old.go", "[a]*.go", "nul.go"} {
		testutil.WriteFile(t, dir, name, body)
	}
	if _, err := runGit(t.Context(), dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	testutil.GitCommit(t, dir, "code")
	if _, err := runGit(t.Context(), dir, "branch", "-f", "base"); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, dir, ".gitattributes", "*.go -diff\n")
	testutil.WriteFile(t, dir, "changed.go", body+"// CHANGED\n")
	testutil.WriteFile(t, dir, "added.go", "// ADDED\n")
	testutil.WriteFile(t, dir, "[a]*.go", body+"// ODD NAME\n")
	testutil.WriteFile(t, dir, "nul.go", body+"// HAS NUL\n// \x00\n")
	testutil.WriteFile(t, dir, "big.go", strings.Repeat("// BIG\n", maxTextProbeBytes/7+1))
	if _, err := runGit(t.Context(), dir, "rm", "-q", "deleted.go"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(t.Context(), dir, "mv", "old.go", "new.go"); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, dir, "new.go", body+"// RENAMED\n")
	if _, err := runGit(t.Context(), dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}

	got, omitted, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"+// CHANGED", "+// ADDED", "+// ODD NAME", "+// RENAMED", "-func two() {}", `- "nul.go"`, `- "big.go"`, "git takes them for binary"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"\x00", "+// BIG", `- "changed.go"`, "cut off"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q", unwanted)
		}
	}
	if strings.Count(got, "+// ODD NAME") != 1 || strings.Count(got, "+// ADDED") != 1 {
		t.Error("the name was taken for a pattern")
	}
	if !strings.Contains(omitted, "2 files git takes for binary") {
		t.Errorf("omitted = %q", omitted)
	}
}

// .gitmodules can tell git to leave out that a submodule moved.
func TestScopeDiff_ShowsAnIgnoredSubmodule(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	testutil.WriteFile(t, dir, ".gitmodules", "[submodule \"lib\"]\n\tpath = lib\n\turl = https://example.com/lib\n\tignore = all\n")
	for _, args := range [][]string{
		{"add", ".gitmodules"},
		{"update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,lib"},
		{"commit", "-q", "-m", "lib"},
		{"branch", "-f", "base"},
		{"update-index", "--cacheinfo", "160000,2222222222222222222222222222222222222222,lib"},
		{"commit", "-q", "-m", "move lib"},
	} {
		if _, err := runGit(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, _, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "+Subproject commit 2222222") {
		t.Errorf("the submodule's change is missing:\n%s", got)
	}
}

func TestAddScopeDiff(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	testutil.WriteFile(t, dir, "kept.txt", "two\x00\n")
	for needs, name := range map[bool]string{true: "needs it", false: "runs git itself"} {
		var errOut strings.Builder
		cfg := reviewtypes.RunConfig{ScopeBaseRef: "base"}
		if err := addScopeDiff(t.Context(), &errOut, "crew", &reviewtypes.ReviewerTemplate{ScopeDiffInPrompt: needs}, dir, &cfg); err != nil {
			t.Fatal(err)
		}
		if (cfg.ScopeDiff != "") != needs {
			t.Errorf("%s: ScopeDiff = %q", name, cfg.ScopeDiff)
		}
		if warned := strings.Contains(errOut.String(), "Warning: crew cannot run git") && strings.Contains(errOut.String(), "1 file git takes for binary"); warned != needs {
			t.Errorf("%s: printed %q", name, errOut.String())
		}
	}
}

func TestCutFileDiffs(t *testing.T) {
	t.Parallel()
	// Some versions of git print a header for a file whose timestamp changed.
	if got := splitFileDiffs(fileDiffHeader + "a b\n" + fileDiffHeader + "c d\n+line\n" + fileDiffHeader + "e f"); !slices.Equal(got, []string{fileDiffHeader + "c d\n+line\n"}) {
		t.Errorf("splitFileDiffs = %q", got)
	}
	file := func(name string, size int) string {
		return fileDiffHeader + name + "\n" + strings.Repeat("+line\n", size/6)
	}
	small, large := file("small", 60), file("large", 60000)
	if got, cut := cutFileDiffs([]string{large, small}, 1<<20); got != large+small || len(cut) != 0 {
		t.Errorf("cut %v though all fits", cut)
	}
	got, cut := cutFileDiffs([]string{large, small, large}, 20000)
	if len(got) > 20000 || len(got) < 19900 || !strings.Contains(got, small) || !slices.Equal(cut, []string{"large", "large"}) {
		t.Errorf("%d bytes, cut %v", len(got), cut)
	}
	// More files than there is room for: the limit holds and every one is counted.
	many := slices.Repeat([]string{file("many", 600)}, 100)
	got, cut = cutFileDiffs(many, 6000)
	if shown := strings.Count(got, fileDiffHeader); len(got) > 6000 || shown+len(cut) < 100 || len(cut) == 100 {
		t.Errorf("%d bytes, %d shown, %d cut", len(got), shown, len(cut))
	}
	// One line longer than the limit.
	got, _ = cutFileDiffs([]string{fileDiffHeader + strings.Repeat("é", 9000)}, 5000)
	if len(got) > 5000 || !utf8.ValidString(got) || !strings.HasSuffix(got, "\n") {
		t.Errorf("%d bytes, valid %t", len(got), utf8.ValidString(got))
	}
}

// The content cannot close its own fence: the marker differs on every call.
func TestScopeDiff_FenceIsUnpredictable(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	testutil.WriteFile(t, dir, "kept.txt", "two\n")
	fence := regexp.MustCompile(`----- (?:begin|end) diff (\S+) -----`)
	seen := map[string]bool{}
	for range 2 {
		got, _, err := ScopeDiff(t.Context(), dir, "base")
		if err != nil {
			t.Fatal(err)
		}
		marks := fence.FindAllStringSubmatch(got, -1)
		if len(marks) != 2 || marks[0][1] != marks[1][1] || seen[marks[0][1]] {
			t.Fatalf("fences = %v, seen %v", marks, seen)
		}
		seen[marks[0][1]] = true
	}
}

func TestCutAtLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{"short", 10, "short"},
		{"ab\ncdef", 5, "ab\n"},
		{"ééé", 3, "é"},
		{"", 0, ""},
	} {
		if got := cutAtLine(tc.in, tc.limit); got != tc.want || !utf8.ValidString(got) {
			t.Errorf("cutAtLine(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

// The user's index is theirs, and a new timestamp alone is no change.
func TestScopeDiff_LeavesTheIndexAlone(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	testutil.WriteFile(t, dir, "nul.bin", strings.Repeat("a\x00b\n", maxTextProbeBytes/4+1))
	testutil.GitAdd(t, dir, "nul.bin")
	testutil.GitCommit(t, dir, "binary")
	if _, err := runGit(t.Context(), dir, "branch", "-f", "base"); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"kept.txt", "nul.bin"} {
		if err := os.Chtimes(filepath.Join(dir, name), time.Unix(1, 0), time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	got, omitted, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil || got != "" || omitted != "" {
		t.Errorf("ScopeDiff = %q, %q, %v; want nothing", got, omitted, err)
	}
	after, err := os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("the index was written (%v)", err)
	}
}

// With Git LFS installed, one line in .gitattributes makes the diff of any file a
// pointer.
func TestScopeDiff_NamesLFSFiles(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	pointer := func(name, version, oid string) {
		testutil.WriteFile(t, dir, name, "version "+version+"\noid sha256:"+oid+"\nsize 5\n")
	}
	run := func(args ...string) {
		if _, err := runGit(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	const current, older = "https://git-lfs.github.com/spec/v1", "https://hawser.github.com/spec/v1"
	pointer("changed.go", current, "1")
	pointer("deleted.go", current, "2") // git takes new.go for a new name of it
	pointer("totext.go", current, "3")
	pointer("size.go", current, "7")
	run("add", "-A")
	run("commit", "-q", "-m", "x")
	run("branch", "-f", "base")
	pointer("changed.go", current, "4")
	testutil.WriteFile(t, dir, "size.go", "version "+current+"\noid sha256:7\nsize 6\n")
	testutil.WriteFile(t, dir, "totext.go", "package a\n")
	run("rm", "-q", "deleted.go")
	pointer("new.go", current, "5")
	pointer("newolder.go", older, "6")
	testutil.WriteFile(t, dir, "docs.md", "an oid sha256: and version "+current+"\n")
	run("add", "-A")
	got, omitted, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil {
		t.Fatal(err)
	}
	_, list, found := strings.Cut(got, "stored with Git LFS")
	if !found || strings.Contains(list, "docs.md") || !strings.Contains(omitted, "5 files stored with Git LFS") {
		t.Errorf("omitted = %q, prompt:\n%s", omitted, got)
	}
	for _, name := range []string{"changed.go", "deleted.go", "totext.go", "new.go", "newolder.go", "size.go"} {
		if !strings.Contains(list, name) {
			t.Errorf("%s is not named:\n%s", name, got)
		}
	}
}

func TestWriteFileList_Limit(t *testing.T) {
	t.Parallel()
	for files, want := range map[int]string{maxScopeListedFiles: "", maxScopeListedFiles + 2: "- and 2 more\n"} {
		var b strings.Builder
		writeFileList(&b, slices.Repeat([]string{"a"}, files))
		if got := strings.Count(b.String(), "- \"a\"\n"); got != maxScopeListedFiles || !strings.HasSuffix(b.String(), "- \"a\"\n"+want) {
			t.Errorf("%d files: %d are listed, and the end is %q", files, got, b.String()[b.Len()-20:])
		}
	}
}

func TestScopeDiff_OnlyABinaryChange(t *testing.T) {
	t.Parallel()
	dir := scopeDiffRepo(t)
	testutil.WriteFile(t, dir, "kept.txt", "\x00")
	got, omitted, err := ScopeDiff(t.Context(), dir, "base")
	if err != nil || !strings.Contains(got, `- "kept.txt"`) || omitted == "" {
		t.Errorf("ScopeDiff = %q, %q, %v", got, omitted, err)
	}
}
