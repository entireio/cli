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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foreignEnv is repository B (the copy's target), another repository C and a
// plain folder, with redactInRepo replaced by one that tags each line with
// the directory it ran in.
type foreignEnv struct {
	b, bCommon, c, folder string
	calls                 []string
}

func newForeignEnv(t *testing.T) *foreignEnv {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	e := &foreignEnv{b: filepath.Join(root, "b"), c: filepath.Join(root, "c"), folder: filepath.Join(root, "folder")}
	for _, dir := range []string{e.b, e.c} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		testutil.InitRepo(t, dir)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(e.c, "sub"), 0o755))
	require.NoError(t, os.MkdirAll(e.folder, 0o755))
	e.bCommon = filepath.Join(e.b, ".git")
	prev := redactInRepo
	redactInRepo = func(_ context.Context, dir string, lines []byte) ([]byte, error) {
		e.calls = append(e.calls, dir)
		return []byte(strings.ReplaceAll(string(lines), "SECRET", "C-REDACTED")), nil
	}
	t.Cleanup(func() { redactInRepo = prev })
	return e
}

func cwdLine(cwd, text string) string {
	return `{"cwd":"` + cwd + `","text":"` + text + `"}` + "\n"
}

func (e *foreignEnv) run(t *testing.T, data string) string {
	t.Helper()
	return string(redactForeignTurns(context.Background(), []byte(data), []string{e.b}, e.bCommon))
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
	redactInRepo = func(context.Context, string, []byte) ([]byte, error) { return nil, errors.New("rules unloaded") }
	got := e.run(t, cwdLine(e.b, "in b")+cwdLine(e.c, "in c")+cwdLine(e.b, "b again"))
	assert.Equal(t, cwdLine(e.b, "in b")+cwdLine(e.b, "b again"), got)
}

// A child that returns a different number of lines is not trusted.
func TestRedactForeignTurns_LineCountMismatchFailsClosed(t *testing.T) {
	e := newForeignEnv(t)
	redactInRepo = func(context.Context, string, []byte) ([]byte, error) { return []byte("x\n"), nil }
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
	out, err := RedactWithThisRepository(context.Background(), []byte(`{"text":"PROJECTX42"}`+"\n"))
	require.NoError(t, err)
	assert.NotContains(t, string(out), "PROJECTX42")

	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	_, err = RedactWithThisRepository(context.Background(), []byte("{}\n"))
	require.Error(t, err)
}
