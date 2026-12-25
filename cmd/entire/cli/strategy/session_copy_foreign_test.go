package strategy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foreignEnv is repository B (the copy's target), another repository C and a
// plain folder, with redactInRepo replaced by one that tags each line with
// the directory it ran in.
type foreignEnv struct {
	b, bCommon, c, folder string
	calls                 []string
	// sent is what each child received; ruleset is what it reports.
	sent    []string
	ruleset string
	fail    bool
	cache   foreignCache
}

func newForeignEnv(t *testing.T) *foreignEnv {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	e := &foreignEnv{b: filepath.Join(root, "b"), c: filepath.Join(root, "c"), folder: filepath.Join(root, "folder"), ruleset: "c-rules"}
	for _, dir := range []string{e.b, e.c} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		testutil.InitRepo(t, dir)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(e.c, "sub"), 0o755))
	require.NoError(t, os.MkdirAll(e.folder, 0o755))
	e.bCommon = filepath.Join(e.b, ".git")
	prev := redactInRepo
	redactInRepo = func(_ context.Context, dir string, lines []byte) ([]byte, string, error) {
		e.calls = append(e.calls, dir)
		e.sent = append(e.sent, string(lines))
		if e.fail {
			return nil, "", errors.New("rules unloaded")
		}
		return []byte(strings.ReplaceAll(string(lines), "SECRET", "C-REDACTED")), e.ruleset, nil
	}
	t.Cleanup(func() { redactInRepo = prev })
	return e
}

func cwdLine(cwd, text string) string {
	return `{"cwd":"` + cwd + `","text":"` + text + `"}` + "\n"
}

func (e *foreignEnv) run(t *testing.T, data string) string {
	t.Helper()
	return string(redactForeignTurns(context.Background(), []byte(data), []string{e.b}, e.bCommon, e.cache))
}

// Turns in B and in a plain folder keep B's rules only; turns in C also get
// C's, and a line without a cwd belongs to the turn before it.
func TestRedactForeignTurns_AppliesOtherRepositorysRules(t *testing.T) {
	e := newForeignEnv(t)
	in := cwdLine(e.b, "SECRET in b") +
		cwdLine(e.folder, "SECRET in folder") +
		cwdLine(filepath.Join(e.c, "sub"), "SECRET in c") +
		`{"text":"SECRET still c"}` + "\n" +
		cwdLine(e.b, "SECRET back in b")
	got := strings.Split(strings.TrimSuffix(e.run(t, in), "\n"), "\n")
	require.Len(t, got, 5)
	assert.Contains(t, got[0], "SECRET in b")
	assert.Contains(t, got[1], "SECRET in folder")
	assert.Contains(t, got[2], "C-REDACTED in c")
	assert.Contains(t, got[3], "C-REDACTED still c")
	assert.Contains(t, got[4], "SECRET back in b")
	assert.Len(t, e.calls, 1, "one child per other repository")
}

// A separate repository nested in B's worktree (a gitignored clone, or a
// submodule) is another repository: its turns get its rules too. A folder of
// B's own, or one of B's that no longer exists, stays B's.
func TestRedactForeignTurns_NestedRepositoryInTheWorktree(t *testing.T) {
	e := newForeignEnv(t)
	nested := filepath.Join(e.b, "third_party", "x")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	testutil.InitRepo(t, nested)
	require.NoError(t, os.MkdirAll(filepath.Join(e.b, "src"), 0o755))
	in := cwdLine(filepath.Join(e.b, "src"), "SECRET in b/src") +
		cwdLine(nested, "SECRET in nested") +
		cwdLine(filepath.Join(e.b, "gone"), "SECRET in a removed folder of b")
	got := strings.Split(strings.TrimSuffix(e.run(t, in), "\n"), "\n")
	require.Len(t, got, 3)
	assert.Contains(t, got[0], "SECRET in b/src")
	assert.Contains(t, got[1], "C-REDACTED in nested", "the nested repository's rules apply")
	assert.Contains(t, got[2], "SECRET in a removed folder of b")
	assert.Equal(t, []string{nested}, e.calls)
}

// Codex records the directory under payload (session_meta, turn_context), not
// at the top level: a Codex turn in C gets C's rules too.
func TestRedactForeignTurns_CodexPayloadCwd(t *testing.T) {
	e := newForeignEnv(t)
	meta := func(cwd string) string {
		return `{"timestamp":"2026-03-25T11:31:11.752Z","type":"session_meta","payload":{"id":"019d24c3","timestamp":"2026-03-25T11:31:10.922Z","cwd":"` + cwd + `","originator":"codex_exec","cli_version":"0.116.0","source":"exec"}}` + "\n"
	}
	turn := func(cwd string) string {
		return `{"timestamp":"2026-03-25T11:32:00.000Z","type":"turn_context","payload":{"cwd":"` + cwd + `","approval_policy":"never","model":"gpt-5"}}` + "\n"
	}
	msg := func(text string) string {
		return `{"timestamp":"2026-03-25T11:32:01.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n"
	}
	in := meta(e.b) + msg("SECRET in b") +
		turn(filepath.Join(e.c, "sub")) + msg("SECRET in c") +
		turn(e.b) + msg("SECRET back in b")
	got := strings.Split(strings.TrimSuffix(e.run(t, in), "\n"), "\n")
	require.Len(t, got, 6)
	assert.Contains(t, got[1], "SECRET in b")
	assert.Contains(t, got[3], "C-REDACTED in c")
	assert.Contains(t, got[5], "SECRET back in b")
	assert.Equal(t, []string{filepath.Join(e.c, "sub")}, e.calls, "one child, run in C")
}

// When C's rules cannot be applied, its turns are left out of the copy.
func TestRedactForeignTurns_FailsClosed(t *testing.T) {
	e := newForeignEnv(t)
	redactInRepo = func(context.Context, string, []byte) ([]byte, string, error) {
		return nil, "", errors.New("rules unloaded")
	}
	got := e.run(t, cwdLine(e.b, "in b")+cwdLine(e.c, "in c")+cwdLine(e.b, "b again"))
	assert.Equal(t, cwdLine(e.b, "in b")+cwdLine(e.b, "b again"), got)
}

// A child that returns a different number of lines is not trusted.
func TestRedactForeignTurns_LineCountMismatchFailsClosed(t *testing.T) {
	e := newForeignEnv(t)
	redactInRepo = func(context.Context, string, []byte) ([]byte, string, error) { return []byte("x\n"), "c-rules", nil }
	got := e.run(t, cwdLine(e.c, "one")+cwdLine(e.c, "two"))
	assert.Empty(t, got)
}

// A cwd that no longer exists cannot be checked: its turn is left out.
func TestRedactForeignTurns_GoneDirectoryIsLeftOut(t *testing.T) {
	e := newForeignEnv(t)
	gone := filepath.Join(e.folder, "removed")
	got := e.run(t, cwdLine(e.b, "in b")+cwdLine(gone, "somewhere"))
	assert.Equal(t, cwdLine(e.b, "in b"), got)
	assert.Empty(t, e.calls)
}

// A folder whose .git file points at a missing git directory (a moved
// worktree's) is not git's discovery verdict of no repository: its turns are
// left out.
func TestRedactForeignTurns_BrokenGitFileIsLeftOut(t *testing.T) {
	e := newForeignEnv(t)
	broken := filepath.Join(e.folder, "broken")
	require.NoError(t, os.MkdirAll(broken, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(broken, ".git"), []byte("gitdir: "+filepath.Join(e.folder, "missing")+"\n"), 0o600))
	got := e.run(t, cwdLine(e.b, "in b")+cwdLine(broken, "SECRET")+cwdLine(e.folder, "plain"))
	assert.Equal(t, cwdLine(e.b, "in b")+cwdLine(e.folder, "plain"), got)
	assert.Empty(t, e.calls)
}

// When git fails on a folder for any reason other than its "not a git
// repository" verdict (here git is not on PATH), the folder's turns are left
// out rather than kept as a folder in no repository.
func TestRedactForeignTurns_GitFailureIsLeftOut(t *testing.T) {
	e := newForeignEnv(t)
	t.Setenv("PATH", t.TempDir())
	got := e.run(t, cwdLine(e.b, "in b")+cwdLine(e.folder, "SECRET"))
	assert.Equal(t, cwdLine(e.b, "in b"), got)
	assert.Empty(t, e.calls)
}

// Turns in more than maxForeignRepositories other repositories: the first
// ones get their rules, turns in the rest are left out.
func TestRedactForeignTurns_CapsOtherRepositories(t *testing.T) {
	e := newForeignEnv(t)
	var in, want strings.Builder
	in.WriteString(cwdLine(e.b, "in b"))
	want.WriteString(cwdLine(e.b, "in b"))
	for i := range maxForeignRepositories + 2 {
		dir := filepath.Join(e.folder, fmt.Sprintf("repo%d", i))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		testutil.InitRepo(t, dir)
		in.WriteString(cwdLine(dir, "SECRET"))
		if i < maxForeignRepositories {
			want.WriteString(cwdLine(dir, "C-REDACTED"))
		}
	}
	in.WriteString(cwdLine(e.b, "b again"))
	want.WriteString(cwdLine(e.b, "b again"))
	assert.Equal(t, want.String(), e.run(t, in.String()))
	assert.Len(t, e.calls, maxForeignRepositories)
}

// A session copy with no turn outside B runs no child.
func TestRedactForeignTurns_OwnTurnsOnly(t *testing.T) {
	e := newForeignEnv(t)
	in := cwdLine(e.b, "a") + `{"text":"b"}`
	assert.Equal(t, in, e.run(t, in))
	assert.Empty(t, e.calls)
}

// A last line without a newline keeps having none after C's rules.
func TestRedactForeignTurns_KeepsMissingFinalNewline(t *testing.T) {
	e := newForeignEnv(t)
	in := cwdLine(e.b, "b") + strings.TrimSuffix(cwdLine(e.c, "SECRET"), "\n")
	got := e.run(t, in)
	assert.False(t, strings.HasSuffix(got, "\n"))
	assert.Contains(t, got, "C-REDACTED")
}

// The child redacts with the rules of the repository it runs in, and
// refuses outside one.
func TestRedactWithThisRepository(t *testing.T) {
	_, _, _ = copyEnv(t, `, "redaction": {"custom_redactions": {"codename": "PROJECTX[0-9]+"}}`)
	out, ruleset, err := RedactWithThisRepository(context.Background(), []byte(`{"text":"PROJECTX42"}`+"\n"))
	require.NoError(t, err)
	assert.NotContains(t, string(out), "PROJECTX42")
	assert.NotEmpty(t, ruleset)

	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	_, _, err = RedactWithThisRepository(context.Background(), []byte("{}\n"))
	require.Error(t, err)
}

// cachedForeignEnv is foreignEnv keeping its result in an isolated personal
// store between runs.
func cachedForeignEnv(t *testing.T) *foreignEnv {
	t.Helper()
	t.Setenv(userdirs.EnvDataDir, t.TempDir())
	e := newForeignEnv(t)
	e.cache = foreignCache{keySHA: "k", commonDir: e.bCommon}
	return e
}

// A later write of the same session sends another repository only its new
// lines, and the output is what a full redaction gives.
func TestRedactForeignTurns_ReusesTheRedactedPrefix(t *testing.T) {
	e := cachedForeignEnv(t)
	first := cwdLine(e.b, "SECRET in b") + cwdLine(e.c, "SECRET in c")
	e.run(t, first)
	e.sent = nil
	more := first + `{"text":"SECRET still c"}` + "\n" + cwdLine(e.b, "SECRET back in b")
	got := e.run(t, more)
	require.Equal(t, []string{`{"text":"SECRET still c"}` + "\n"}, e.sent, "only the new line of C's turn is sent")

	full := newForeignEnv(t)
	full.b, full.c, full.bCommon = e.b, e.c, e.bCommon
	assert.Equal(t, full.run(t, more), got)
}

// A child that fails after lines were written leaves them as written: only
// the new lines are left out, and they are tried again next time.
func TestRedactForeignTurns_ChildFailureKeepsTheWrittenPrefix(t *testing.T) {
	e := cachedForeignEnv(t)
	first := cwdLine(e.c, "SECRET in c")
	e.run(t, first)
	e.fail = true
	second := first + `{"text":"SECRET later"}` + "\n"
	assert.Equal(t, cwdLine(e.c, "C-REDACTED in c"), e.run(t, second), "the written line stays; the new one is left out")
	e.fail = false
	e.sent = nil
	assert.Equal(t, cwdLine(e.c, "C-REDACTED in c")+`{"text":"C-REDACTED later"}`+"\n", e.run(t, second))
	assert.Equal(t, []string{`{"text":"SECRET later"}` + "\n"}, e.sent, "retried from the failed line")
}

// Changed rules in the other repository, or a rewritten session, redo the
// whole session.
func TestRedactForeignTurns_ChangedRulesOrHistoryRedoesAll(t *testing.T) {
	e := cachedForeignEnv(t)
	first := cwdLine(e.c, "SECRET in c")
	e.run(t, first)
	e.ruleset = "c-rules-2"
	e.sent = nil
	e.run(t, first+`{"text":"x"}`+"\n")
	assert.Contains(t, strings.Join(e.sent, ""), "SECRET in c", "C's rules changed: its lines are sent again")

	e.sent = nil
	e.run(t, cwdLine(e.c, "SECRET rewritten"))
	assert.Equal(t, []string{cwdLine(e.c, "SECRET rewritten")}, e.sent)
}

// A folder git cannot read now (a broken .git file, a busy volume) may be
// readable later: its lines are left out but not kept as left out, so a
// later write checks them again.
func TestRedactForeignTurns_UncheckedFolderIsCheckedAgain(t *testing.T) {
	e := cachedForeignEnv(t)
	later := filepath.Join(filepath.Dir(e.c), "later")
	require.NoError(t, os.MkdirAll(later, 0o755))
	gitFile := filepath.Join(later, ".git")
	require.NoError(t, os.WriteFile(gitFile, []byte("gitdir: "+filepath.Join(later, "missing")+"\n"), 0o600))
	in := cwdLine(e.b, "in b") + cwdLine(later, "SECRET later") + cwdLine(e.b, "b again")
	assert.Equal(t, cwdLine(e.b, "in b")+cwdLine(e.b, "b again"), e.run(t, in))
	require.NoError(t, os.Remove(gitFile))
	testutil.InitRepo(t, later)
	assert.Equal(t, cwdLine(e.b, "in b")+cwdLine(later, "C-REDACTED later")+cwdLine(e.b, "b again"), e.run(t, in))
}

// A folder that no longer exists stays gone: its lines are kept as left out,
// so later writes do not send the lines after it to other repositories
// again.
func TestRedactForeignTurns_GoneFolderIsKeptLeftOut(t *testing.T) {
	e := cachedForeignEnv(t)
	gone := filepath.Join(filepath.Dir(e.c), "gone")
	first := cwdLine(gone, "SECRET gone") + cwdLine(e.c, "SECRET in c")
	assert.Equal(t, cwdLine(e.c, "C-REDACTED in c"), e.run(t, first))
	e.sent = nil
	e.run(t, first+`{"text":"SECRET more c"}`+"\n")
	assert.Equal(t, []string{`{"text":"SECRET more c"}` + "\n"}, e.sent, "only the new line is sent")
}

// A folder in B's worktree that cannot be read now (permission denied) is
// not taken as B's own: a repository nested there could own it, so its turn
// is left out. Only a folder that no longer exists is taken as B's.
func TestRedactForeignTurns_UnreadableFolderInTheWorktreeIsLeftOut(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	e := newForeignEnv(t)
	locked := filepath.Join(e.b, "locked")
	sub := filepath.Join(locked, "nested")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) }) //nolint:errcheck // best effort, so TempDir can be removed
	got := e.run(t, cwdLine(e.b, "in b")+cwdLine(sub, "SECRET locked")+cwdLine(filepath.Join(e.b, "removed"), "gone but b's"))
	assert.Equal(t, cwdLine(e.b, "in b")+cwdLine(filepath.Join(e.b, "removed"), "gone but b's"), got)
}
