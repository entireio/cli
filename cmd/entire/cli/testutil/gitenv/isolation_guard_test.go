package gitenv_test

import (
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const gitenvImportPath = "github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"

// gitTestCall is one exec.Command / exec.CommandContext of "git" in a test file.
type gitTestCall struct {
	pos   string // repo-relative path:line
	build string // the file's //go:build expression, "" when it has none
}

// isolatingMain is a TestMain that calls gitenv.IsolateMain before m.Run.
type isolatingMain struct {
	file  string
	build string
}

// gitTestPackage collects what the guard needs from one directory's test files.
// Internal and external test packages in a directory link into one test binary
// and share one TestMain, so the directory is the unit.
type gitTestPackage struct {
	calls []gitTestCall
	mains []isolatingMain
	late  []string // TestMains that call gitenv.IsolateMain only after m.Run
}

// TestGitSpawningTestPackagesIsolateInTestMain fails when a test package runs
// git through os/exec and its TestMain does not call gitenv.IsolateMain before
// m.Run.
//
// Setting cmd.Env = testutil.GitIsolatedEnv() isolates the one call it is
// written on. The next bare exec.Command("git", ...) in the package reads the
// developer's ~/.gitconfig and /etc/gitconfig again, and so does every git the
// code under test spawns with os.Environ(). Host settings then decide test
// outcomes on one machine and not on another: a common
// url."git@github.com:".insteadOf rewrite failed ten checkpoint/remote tests,
// because git applies it when it reports a remote's URL (issue #2202; see
// ENCLI-378 for transfer.fsckObjects). gitenv.IsolateMain in TestMain covers
// the whole test binary at once, including spawned binaries and git hooks, and
// leaves t.Parallel available, so the guard asks for that instead of per-call
// isolation. A test that needs a real ~/.gitconfig points HOME at a fixture
// and calls gitenv.UnsetGlobalConfig.
//
// Limits:
//   - Only exec.Command and exec.CommandContext with the literal program "git"
//     in _test.go files are detected. A git binary named through a variable,
//     or git run only from a package's non-test helper files, is not.
//   - IsolateMain must be called in TestMain itself, textually before the first
//     m.Run. A call made through another function is not followed.
//   - The TestMain file must build wherever the calling file does. It counts
//     when it has no //go:build line or the same one as the caller. GOOS and
//     GOARCH file-name suffixes are not compared.
//   - Nested modules are skipped, since they cannot import gitenv.
func TestGitSpawningTestPackagesIsolateInTestMain(t *testing.T) {
	t.Parallel()

	root, found := testutil.GitGrepGuardRepoRoot(t)
	if !found {
		return
	}
	pkgs := scanGitTestPackages(t, root)

	// Both halves have known instances on main (strategy, gitrepo and the cli
	// package each run git under an isolating TestMain). Zero of either means
	// the detection no longer recognises the code, not that the tree is clean.
	var calls, mains int
	for _, pkg := range pkgs {
		calls += len(pkg.calls)
		mains += len(pkg.mains)
	}
	if calls == 0 {
		t.Fatal(`found no exec.Command("git", ...) in any _test.go file; the detection has gone stale`)
	}
	if mains == 0 {
		t.Fatal("found no TestMain calling gitenv.IsolateMain; the detection has gone stale")
	}

	for _, dir := range slices.Sorted(maps.Keys(pkgs)) {
		if uncovered := pkgs[dir].uncovered(); len(uncovered) > 0 {
			t.Error(pkgs[dir].report(dir, uncovered))
		}
	}
}

// scanGitTestPackages parses the repository's test files and groups their git
// calls and isolating TestMains by directory.
func scanGitTestPackages(t *testing.T, root string) map[string]*gitTestPackage {
	t.Helper()

	pkgs := map[string]*gitTestPackage{}
	nested := map[string]bool{}
	fset := token.NewFileSet()
	for _, rel := range testutil.GuardGoFiles(t, root) {
		dir := path.Dir(rel)
		if !strings.HasSuffix(rel, "_test.go") || ignoredByGoTool(rel) || inNestedModule(root, dir, nested) {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil,
			parser.ParseComments|parser.SkipObjectResolution)
		if errors.Is(err, fs.ErrNotExist) {
			continue // tracked, but deleted in the worktree
		}
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		if pkgs[dir] == nil {
			pkgs[dir] = &gitTestPackage{}
		}
		pkgs[dir].add(fset, rel, file)
	}
	return pkgs
}

// add records the git calls and the TestMain of one parsed test file.
func (p *gitTestPackage) add(fset *token.FileSet, rel string, file *ast.File) {
	build := buildExpr(file)
	for _, line := range gitCallLines(fset, file) {
		p.calls = append(p.calls, gitTestCall{pos: rel + ":" + strconv.Itoa(line), build: build})
	}
	main := testMain(file)
	if main == nil {
		return
	}
	isolate, run := isolationOrder(main, importName(file, gitenvImportPath, "gitenv"))
	switch {
	case !isolate.IsValid():
	case run.IsValid() && run < isolate:
		p.late = append(p.late, rel)
	default:
		p.mains = append(p.mains, isolatingMain{file: rel, build: build})
	}
}

// uncovered returns the git calls no isolating TestMain builds alongside.
func (p *gitTestPackage) uncovered() []string {
	var out []string
	for _, call := range p.calls {
		if !p.coveredUnder(call.build) {
			out = append(out, call.pos)
		}
	}
	return out
}

// coveredUnder reports whether a TestMain that isolates git builds wherever a
// file with the given //go:build expression does.
func (p *gitTestPackage) coveredUnder(build string) bool {
	return slices.ContainsFunc(p.mains, func(main isolatingMain) bool {
		return main.build == "" || main.build == build
	})
}

func (p *gitTestPackage) report(dir string, uncovered []string) string {
	const shown = 5
	var b strings.Builder
	fmt.Fprintf(&b, "%s runs git in its tests without gitenv.IsolateMain() in TestMain, so these git processes, "+
		"and any the code under test spawns, read the developer's ~/.gitconfig and /etc/gitconfig:\n", dir)
	for _, pos := range uncovered[:min(len(uncovered), shown)] {
		fmt.Fprintf(&b, "  %s\n", pos)
	}
	if len(uncovered) > shown {
		fmt.Fprintf(&b, "  ... and %d more\n", len(uncovered)-shown)
	}
	for _, file := range p.late {
		fmt.Fprintf(&b, "%s calls gitenv.IsolateMain() only after m.Run(), when the tests have already run.\n", file)
	}
	for _, main := range p.mains {
		fmt.Fprintf(&b, "%s isolates git only under //go:build %s.\n", main.file, main.build)
	}
	b.WriteString("Call gitenv.IsolateMain() (" + gitenvImportPath + ") in the package's TestMain before m.Run(), " +
		"or add one:\n\n" +
		"\tfunc TestMain(m *testing.M) {\n\t\tgitenv.IsolateMain()\n\t\tos.Exit(m.Run())\n\t}\n\n" +
		"A test that needs a real ~/.gitconfig points HOME at a fixture and calls gitenv.UnsetGlobalConfig.")
	return b.String()
}

// gitCallLines returns the line of every exec.Command / exec.CommandContext
// call in file whose program argument is the literal "git".
func gitCallLines(fset *token.FileSet, file *ast.File) []int {
	execName := importName(file, "os/exec", "exec")
	if execName == "" {
		return nil
	}
	var lines []int
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && runsGit(call, execName) {
			lines = append(lines, fset.Position(call.Pos()).Line)
		}
		return true
	})
	return lines
}

// runsGit reports whether call is execName.Command("git", ...) or
// execName.CommandContext(ctx, "git", ...).
func runsGit(call *ast.CallExpr, execName string) bool {
	recv, name, ok := calledSelector(call)
	if !ok || recv != execName {
		return false
	}
	program := -1
	switch name {
	case "Command":
		program = 0
	case "CommandContext":
		program = 1
	}
	if program < 0 || len(call.Args) <= program {
		return false
	}
	lit, ok := call.Args[program].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	value, err := strconv.Unquote(lit.Value)
	return err == nil && value == "git"
}

// testMain returns file's TestMain, or nil.
func testMain(file *ast.File) *ast.FuncDecl {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "TestMain" && fn.Body != nil {
			return fn
		}
	}
	return nil
}

// isolationOrder returns the position of the first gitenv.IsolateMain call and
// of the first m.Run call in a TestMain, each invalid when absent.
func isolationOrder(main *ast.FuncDecl, gitenvName string) (isolate, run token.Pos) {
	var m string
	if params := main.Type.Params.List; len(params) == 1 && len(params[0].Names) == 1 {
		m = params[0].Names[0].Name
	}
	ast.Inspect(main.Body, func(n ast.Node) bool {
		recv, name, ok := calledSelector(n)
		switch {
		case !ok:
		case !isolate.IsValid() && gitenvName != "" && recv == gitenvName && name == "IsolateMain":
			isolate = n.Pos()
		case !run.IsValid() && m != "" && recv == m && name == "Run":
			run = n.Pos()
		}
		return true
	})
	return isolate, run
}

// calledSelector returns x and Name for a call of the form x.Name(...).
func calledSelector(n ast.Node) (recv, name string, ok bool) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return "", "", false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", "", false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", "", false
	}
	return id.Name, sel.Sel.Name, true
}

// importName returns the name file refers to importPath by, or "" when it does
// not import it under a usable name.
func importName(file *ast.File, importPath, defaultName string) string {
	for _, spec := range file.Imports {
		if p, err := strconv.Unquote(spec.Path.Value); err != nil || p != importPath {
			continue
		}
		switch {
		case spec.Name == nil:
			return defaultName
		case spec.Name.Name == "_" || spec.Name.Name == ".":
			return ""
		default:
			return spec.Name.Name
		}
	}
	return ""
}

// buildExpr returns the file's //go:build expression in canonical form.
func buildExpr(file *ast.File) string {
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			break
		}
		for _, c := range group.List {
			if !constraint.IsGoBuild(c.Text) {
				continue
			}
			if expr, err := constraint.Parse(c.Text); err == nil {
				return expr.String()
			}
			return strings.TrimSpace(strings.TrimPrefix(c.Text, "//go:build"))
		}
	}
	return ""
}

// ignoredByGoTool reports whether the go tool skips rel when building
// packages: anything under a testdata directory or a directory whose name
// starts with "." or "_".
func ignoredByGoTool(rel string) bool {
	dir := path.Dir(rel)
	if dir == "." {
		return false
	}
	return slices.ContainsFunc(strings.Split(dir, "/"), func(part string) bool {
		return part == "testdata" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_")
	})
}

// inNestedModule reports whether dir (repo-relative) belongs to a module other
// than the repository root's, caching answers per directory.
func inNestedModule(root, dir string, cache map[string]bool) bool {
	if dir == "." || dir == "" {
		return false
	}
	if nested, ok := cache[dir]; ok {
		return nested
	}
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), "go.mod"))
	nested := err == nil || inNestedModule(root, path.Dir(dir), cache)
	cache[dir] = nested
	return nested
}

// The tests below pin what the guard recognises, since the repository alone
// cannot show that it would catch a regression.

func parseGuardFixture(t *testing.T, src string) (*token.FileSet, *ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture_test.go", src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return fset, file
}

func TestGitIsolationGuard_FindsGitCalls(t *testing.T) {
	t.Parallel()

	fset, file := parseGuardFixture(t, `package p

import (
	"context"
	osexec "os/exec"
)

func f(ctx context.Context, gitPath string) {
	_ = osexec.Command("git", "status")
	_ = osexec.CommandContext(ctx, "git",
		"fetch")
	_ = osexec.Command("sh", "-c", "git status")
	_ = osexec.Command(gitPath, "status")
	_ = osexec.CommandContext(ctx, "go", "git")
}
`)
	if got, want := gitCallLines(fset, file), []int{9, 10}; !slices.Equal(got, want) {
		t.Errorf("gitCallLines = %v, want %v", got, want)
	}

	fset, file = parseGuardFixture(t, "package p\n\nfunc f(exec fake) { exec.Command(\"git\") }\n")
	if got := gitCallLines(fset, file); len(got) != 0 {
		t.Errorf("gitCallLines = %v, want none without an os/exec import", got)
	}
}

func TestGitIsolationGuard_TestMainOrder(t *testing.T) {
	t.Parallel()

	order := func(body string) (isolate, run token.Pos) {
		_, file := parseGuardFixture(t, "package p\n\nimport (\n\t\"os\"\n\t\"testing\"\n\n\tge \""+gitenvImportPath+
			"\"\n)\n\nfunc TestMain(m *testing.M) {\n"+body+"\n}\n")
		main := testMain(file)
		if main == nil {
			t.Fatal("fixture has no TestMain")
		}
		return isolationOrder(main, importName(file, gitenvImportPath, "gitenv"))
	}

	if isolate, run := order("\tge.IsolateMain()\n\tos.Exit(m.Run())"); !isolate.IsValid() || !run.IsValid() || run < isolate {
		t.Errorf("isolate=%v run=%v, want isolate before run", isolate, run)
	}
	if isolate, run := order("\tcode := m.Run()\n\tge.IsolateMain()\n\tos.Exit(code)"); !isolate.IsValid() || !run.IsValid() || isolate < run {
		t.Errorf("isolate=%v run=%v, want run before isolate", isolate, run)
	}
	if isolate, _ := order("\tos.Exit(m.Run())"); isolate.IsValid() {
		t.Errorf("isolate=%v, want none", isolate)
	}
}

func TestGitIsolationGuard_BuildConstraints(t *testing.T) {
	t.Parallel()

	_, tagged := parseGuardFixture(t, "//go:build integration && !windows\n\npackage p\n")
	if got, want := buildExpr(tagged), "integration && !windows"; got != want {
		t.Errorf("buildExpr = %q, want %q", got, want)
	}
	_, late := parseGuardFixture(t, "// Package p.\npackage p\n\n//go:build ignored\n")
	if got := buildExpr(late); got != "" {
		t.Errorf("buildExpr = %q, want none for a constraint after the package clause", got)
	}

	pkg := &gitTestPackage{mains: []isolatingMain{{file: "p/main_test.go", build: "integration"}}}
	if !pkg.coveredUnder("integration") {
		t.Error("a TestMain under the caller's own constraint must cover it")
	}
	if pkg.coveredUnder("") {
		t.Error("a TestMain under //go:build integration must not cover an untagged caller")
	}
	pkg.mains = append(pkg.mains, isolatingMain{file: "p/global_test.go"})
	if !pkg.coveredUnder("windows") {
		t.Error("an unconstrained TestMain must cover every caller")
	}
}

func TestGitIsolationGuard_IgnoredDirectories(t *testing.T) {
	t.Parallel()

	for rel, want := range map[string]bool{
		"root_test.go":                    false,
		"cmd/entire/cli/x_test.go":        false,
		"cmd/x/testdata/y_test.go":        true,
		"cmd/_scratch/y_test.go":          true,
		"internal/.hidden/y_test.go":      true,
		"internal/not_testdata/y_test.go": false,
	} {
		if got := ignoredByGoTool(rel); got != want {
			t.Errorf("ignoredByGoTool(%q) = %v, want %v", rel, got, want)
		}
	}
}
