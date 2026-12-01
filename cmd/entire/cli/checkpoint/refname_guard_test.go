package checkpoint

import (
	"errors"
	"go/ast"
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

const checkpointImportPath = "github.com/entireio/cli/cmd/entire/cli/checkpoint"

// refNameUsers lists every production function allowed to reference RefName,
// keyed by "<file>:<function>", each with what it uses the canonical name for.
//
// RefName is the name remotes know a checkpoint by. Where git recorded
// core.ignorecase=true the local ref lives under the lowercase shard
// (LocalRefNameIn), and once refs are packed the canonical name stops
// resolving. A local lookup through RefName therefore works on Linux and fails
// only on macOS and Windows, so CI cannot catch it. Local code resolves an
// existing ref through StoredRef (or LocalRefExists) and names a new one with
// LocalRefNameIn.
//
// An entry vouches for every use in that function. Before adding one, follow
// the value to where it is used: push refspecs, fetch sources, ls-remote,
// comparison keys and StoredRef inputs are fine; a ref lookup, rev-parse or ref
// write in this clone is not.
var refNameUsers = map[string]string{
	"cmd/entire/cli/attach.go:checkpointStorageRefsFor":                          "names for ls-remote, fetch hints and messages; the local tip is resolved through StoredRef",
	"cmd/entire/cli/attach.go:fetchLegacyCheckpointRef":                          "names the ref in an error; the local check is LocalRefExists",
	"cmd/entire/cli/attach.go:refreshCheckpoint":                                 "fetch source; the fetcher stores it under the local name",
	"cmd/entire/cli/checkpoint_push.go:parseCheckpointPushArgs":                  "request identity, keyed by canonicalCheckpointRefKey and resolved through StoredRef",
	"cmd/entire/cli/doctor_checkpoint_refs.go:checkCheckpointRefShardCase":       "compares the refs found on disk against the canonical spelling",
	"cmd/entire/cli/explain_export.go:matchCheckpointPrefixWithRemoteFallback":   "fetch source",
	"cmd/entire/cli/checkpoint/migrate.go:ResolveDivergedLegacyCheckpoints":      "fetch source for refusedByWritePath; the local check is LocalRefExists",
	"cmd/entire/cli/checkpoint/persistent.go:treeWriter.checkpointLsTreeCommand": "StoredRef input",
	"cmd/entire/cli/checkpoint/refs_store.go:LocalRefNameIn":                     "defines the local name: RefName where refs cannot fold",
	"cmd/entire/cli/checkpoint/refs_store.go:OtherShardSpelling":                 "returns the other spelling of a name",
	"cmd/entire/cli/checkpoint/refs_store.go:gitRefsStore.resolveLocalRef":       "StoredRef input",
	"cmd/entire/cli/checkpoint/refs_store.go:gitRefsStore.resolveRefMaybeFetch":  "fetch source; the local lookup is resolveLocalRef",
	"cmd/entire/cli/checkpoint/refs_store.go:gitRefsStore.updateCheckpointRef":   "lock key; the write name comes from writeRefName",
	"cmd/entire/cli/checkpoint/routing_store.go:legacyCopier.copyToRef":          "fetch source; the local check is LocalRefExists",
	"cmd/entire/cli/strategy/checkpoint_delete_exec.go:deleteLocalCheckpointRef": "removes both spellings from the push queue",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:CheckpointRefTip":         "StoredRef input",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:CheckpointWaiting":        "key into a set keyed by canonicalCheckpointRefKey",
	"cmd/entire/cli/strategy/push_common.go:canonicalCheckpointRefKey":           "the comparison key itself",
}

// TestLocalCheckpointRefLookupsDoNotUseRefName fails when a production function
// outside refNameUsers references checkpoint.RefName, or when an entry no
// longer does.
//
// It parses files rather than grepping them, so an import under another name
// (cpkg), a dot import, unqualified uses inside this package and RefName taken
// as a function value are all seen.
func TestLocalCheckpointRefLookupsDoNotUseRefName(t *testing.T) {
	t.Parallel()

	repoRoot, ok := testutil.GitGrepGuardRepoRoot(t)
	if !ok {
		return
	}

	seen := map[string]bool{}
	fset := token.NewFileSet()
	for _, rel := range testutil.GuardGoFiles(t, repoRoot) {
		if strings.HasSuffix(rel, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if errors.Is(err, fs.ErrNotExist) {
			// A tracked file missing from the working tree (deleted, or
			// outside a sparse checkout) is not compiled here either.
			t.Logf("skipping %s: %v", rel, err)
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
		if err != nil {
			// A file that does not parse does not compile, so it cannot
			// hide a use.
			t.Logf("skipping %s: %v", rel, err)
			continue
		}
		for _, use := range refNameUses(file, path.Dir(rel) == "cmd/entire/cli/checkpoint") {
			key := rel + ":" + use.function
			seen[key] = true
			if _, allowed := refNameUsers[key]; !allowed {
				t.Errorf("%s:%d: %s references checkpoint.RefName, the canonical remote name. "+
					"Resolve a local ref with checkpoint.StoredRef or LocalRefExists and name a new one with LocalRefNameIn. "+
					"If this use is remote-facing, add %q to refNameUsers with the reason",
					rel, fset.Position(use.pos).Line, use.function, key)
			}
		}
	}

	if len(seen) == 0 {
		t.Fatal("found no reference to checkpoint.RefName in any production file; the guard's detection has gone stale")
	}
	for _, key := range slices.Sorted(maps.Keys(refNameUsers)) {
		if !seen[key] {
			t.Errorf("refNameUsers lists %s, which no longer references checkpoint.RefName; remove the entry", key)
		}
	}
}

type refNameUse struct {
	function string
	pos      token.Pos
}

// refNameUses returns each reference to RefName in file with the top-level
// declaration containing it. inCheckpoint reports whether file belongs to
// package checkpoint itself, where the reference is unqualified.
func refNameUses(file *ast.File, inCheckpoint bool) []refNameUse {
	qualifier, unqualified := "", inCheckpoint
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != checkpointImportPath {
			continue
		}
		switch {
		case imp.Name == nil:
			qualifier = path.Base(checkpointImportPath)
		case imp.Name.Name == ".":
			unqualified = true
		case imp.Name.Name != "_":
			qualifier = imp.Name.Name
		}
	}
	if qualifier == "" && !unqualified {
		return nil
	}

	var uses []refNameUse
	for _, decl := range file.Decls {
		function := declName(decl)
		var visit func(ast.Node) bool
		visit = func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && qualifier != "" && x.Name == qualifier && n.Sel.Name == "RefName" {
					uses = append(uses, refNameUse{function, n.Pos()})
				}
				// n.Sel is a field or method name, never package checkpoint's
				// RefName, so only the receiver side is walked.
				ast.Inspect(n.X, visit)
				return false
			case *ast.KeyValueExpr:
				// A struct literal key names a field, not the function.
				if _, ok := n.Key.(*ast.Ident); !ok {
					ast.Inspect(n.Key, visit)
				}
				ast.Inspect(n.Value, visit)
				return false
			case *ast.Field:
				// Field and parameter names are declarations, not uses.
				ast.Inspect(n.Type, visit)
				return false
			case *ast.Ident:
				if unqualified && n.Name == "RefName" {
					uses = append(uses, refNameUse{function, n.Pos()})
				}
			}
			return true
		}
		if fn, ok := decl.(*ast.FuncDecl); ok {
			// Skip fn.Name so RefName's own declaration is not a use.
			if fn.Recv != nil {
				ast.Inspect(fn.Recv, visit)
			}
			ast.Inspect(fn.Type, visit)
			if fn.Body != nil {
				ast.Inspect(fn.Body, visit)
			}
			continue
		}
		ast.Inspect(decl, visit)
	}
	return uses
}

// declName names a top-level declaration: Func, Type.Method, or "package scope"
// for a var, const or type declaration.
func declName(decl ast.Decl) string {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return "package scope"
	}
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	switch r := recv.(type) {
	case *ast.IndexExpr:
		recv = r.X
	case *ast.IndexListExpr:
		recv = r.X
	}
	if ident, ok := recv.(*ast.Ident); ok {
		return ident.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

func TestRefNameUses(t *testing.T) {
	t.Parallel()

	const imp = `"` + checkpointImportPath + `"`
	tests := []struct {
		name         string
		src          string
		inCheckpoint bool
		want         []string
	}{
		{
			name: "default import call",
			src:  "package p\nimport " + imp + "\nfunc f() { checkpoint.RefName(1) }",
			want: []string{"f"},
		},
		{
			name: "aliased import call",
			src:  "package p\nimport cpkg " + imp + "\nfunc f() { cpkg.RefName(1) }",
			want: []string{"f"},
		},
		{
			name: "function value at package scope",
			src:  "package p\nimport cpkg " + imp + "\nvar v = cpkg.RefName",
			want: []string{"package scope"},
		},
		{
			name: "function value inside a closure",
			src:  "package p\nimport cpkg " + imp + "\nfunc f() { _ = func() any { return cpkg.RefName } }",
			want: []string{"f"},
		},
		{
			name: "dot import",
			src:  "package p\nimport . " + imp + "\nfunc f() { RefName(1) }",
			want: []string{"f"},
		},
		{
			name:         "unqualified in package checkpoint, named by receiver",
			src:          "package checkpoint\nfunc (s *store[T]) m() { RefName(1) }",
			inCheckpoint: true,
			want:         []string{"store.m"},
		},
		{
			name:         "RefName's own declaration is not a use",
			src:          "package checkpoint\nfunc RefName() {}",
			inCheckpoint: true,
		},
		{
			name:         "field, literal key and selector named RefName",
			src:          "package checkpoint\ntype t struct{ RefName string }\nfunc f(v t) string { return t{RefName: \"x\"}.RefName + v.RefName }",
			inCheckpoint: true,
		},
		{
			name: "another package's RefName",
			src:  "package p\nimport cpkg \"example.com/other\"\nfunc f() { cpkg.RefName(1) }",
		},
		{
			name: "blank import",
			src:  "package p\nimport _ " + imp + "\nfunc f() { RefName(1) }",
		},
		{
			name: "unqualified outside package checkpoint",
			src:  "package p\nfunc f() { RefName(1) }",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			file, err := parser.ParseFile(token.NewFileSet(), "src.go", tt.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			var got []string
			for _, use := range refNameUses(file, tt.inCheckpoint) {
				got = append(got, use.function)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("refNameUses = %v, want %v", got, tt.want)
			}
		})
	}
}
