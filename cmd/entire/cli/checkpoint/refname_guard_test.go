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

const (
	checkpointImportPath = "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	cliDir               = "cmd/entire/cli"
	checkpointDir        = cliDir + "/checkpoint"
	strategyDir          = cliDir + "/strategy"
)

// canonicalNameCarriers lists, by package directory, the functions that hand a
// checkpoint's canonical name to their callers. Calling one counts like
// referencing RefName, so each caller needs its own refNameUsers entry. Without
// this the guard stops at the function that calls RefName: a caller that takes
// the name from checkpointStorageRefsFor and looks it up locally, which is the
// bug attach's delivery check had, would pass.
//
// When a new refNameUsers entry returns the name, or anything built from it,
// add it here too.
var canonicalNameCarriers = map[string][]string{
	cliDir:        {"checkpointStorageRefs", "checkpointStorageRefsFor", "parseCheckpointPushArgs"},
	checkpointDir: {"OtherShardSpelling"},
	strategyDir:   {"canonicalCheckpointRefKey"},
}

// refNameUsers lists every production function allowed to reference RefName or
// call a canonicalNameCarriers function, keyed by "<file>:<function>", each
// with what it uses the canonical name for.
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
//
// The guard follows the name through function calls only. A name stored in a
// struct field (CheckpointPushRequest.Ref) or a variable and used elsewhere is
// not followed, so an entry for the function that stores it vouches for its
// readers too.
var refNameUsers = map[string]string{
	"cmd/entire/cli/attach.go:checkpointStorageRefs":                             "carrier: wraps checkpointStorageRefsFor",
	"cmd/entire/cli/attach.go:checkpointStorageRefsFor":                          "carrier: names for ls-remote, fetch hints and messages",
	"cmd/entire/cli/attach.go:confirmCheckpointDelivered":                        "ls-remote name; the local tip comes from strategy.CheckpointRefTip, which uses StoredRef",
	"cmd/entire/cli/attach.go:ensureCheckpointAvailable":                         "tells ref storage from branch storage by the name's prefix; no lookup",
	"cmd/entire/cli/attach.go:fetchLegacyCheckpointRef":                          "names the ref in an error; the local check is LocalRefExists",
	"cmd/entire/cli/attach.go:missingCheckpointError":                            "names the storage refs in an error",
	"cmd/entire/cli/attach.go:refreshCheckpoint":                                 "fetch source; the fetcher stores it under the local name",
	"cmd/entire/cli/attach.go:suggestCheckpointStorageFetchCommands":             "printed git fetch hints, not a lookup; a hint's destination is the canonical spelling, which the next pre-push renames",
	"cmd/entire/cli/checkpoint_push.go:parseCheckpointPushArgs":                  "carrier: request identity, keyed by canonicalCheckpointRefKey and resolved through StoredRef",
	"cmd/entire/cli/checkpoint_push.go:runCheckpointPush":                        "hands the requests to strategy, which keys them by canonicalCheckpointRefKey",
	"cmd/entire/cli/doctor_checkpoint_refs.go:checkCheckpointRefShardCase":       "compares the refs found on disk against the canonical spelling",
	"cmd/entire/cli/doctor_checkpoint_refs.go:reportUppercaseShardRefs":          "prints both spellings of a diverged pair",
	"cmd/entire/cli/explain_export.go:matchCheckpointPrefixWithRemoteFallback":   "fetch source",
	"cmd/entire/cli/resume.go:checkRemoteMetadata":                               "message and printed git fetch hints, not a lookup; a hint's destination is the canonical spelling, which the next pre-push renames",
	"cmd/entire/cli/checkpoint/migrate.go:ResolveDivergedLegacyCheckpoints":      "fetch source for refusedByWritePath; the local check is LocalRefExists",
	"cmd/entire/cli/checkpoint/persistent.go:treeWriter.checkpointLsTreeCommand": "StoredRef input",
	"cmd/entire/cli/checkpoint/persistent_ref_update.go:retireReplacedSpelling":  "names the replaced spelling to delete after an update",
	"cmd/entire/cli/checkpoint/refs_store.go:LocalRefNameIn":                     "defines the local name: RefName where refs cannot fold",
	"cmd/entire/cli/checkpoint/refs_store.go:OtherShardSpelling":                 "carrier: returns the other spelling of a name",
	"cmd/entire/cli/checkpoint/refs_store.go:SpellingTips":                       "reads both spellings",
	"cmd/entire/cli/checkpoint/refs_store.go:StoredRef":                          "the resolver itself: reads both spellings",
	"cmd/entire/cli/checkpoint/refs_store.go:gitRefsStore.resolveLocalRef":       "StoredRef input",
	"cmd/entire/cli/checkpoint/refs_store.go:gitRefsStore.resolveRefMaybeFetch":  "fetch source; the local lookup is resolveLocalRef",
	"cmd/entire/cli/checkpoint/refs_store.go:gitRefsStore.updateCheckpointRef":   "lock key; the write name comes from writeRefName",
	"cmd/entire/cli/checkpoint/routing_store.go:legacyCopier.copyToRef":          "fetch source; the local check is LocalRefExists",
	"cmd/entire/cli/strategy/checkpoint_delete_exec.go:deleteLocalCheckpointRef": "removes both spellings from the push queue",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:CheckpointRefTip":         "StoredRef input",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:CheckpointWaiting":        "key into a set keyed by canonicalCheckpointRefKey",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:checkpointPushOutcomes":   "comparison keys for push results",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:missingCheckpointRefs":    "comparison key; presence is read through StoredRef",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:waitingCheckpointRefs":    "set key",
	"cmd/entire/cli/strategy/checkpoint_push_policy.go:waitingTargetSelection":   "comparison key",
	strategyDir + "/checkpoint_push_verify.go:verifyCheckpointAtPushDestination": "canonical remote destination in a dry-run push refspec; the source is the pinned object ID",
	"cmd/entire/cli/strategy/manual_commit_opf_refs.go:queuedRewriteTargets":     "dedupe key; the ref is resolved through StoredRef",
	"cmd/entire/cli/strategy/manual_commit_push.go:partitionCheckpointRefPushes": "selection key and the push destination; the tip is read through StoredRef",
	"cmd/entire/cli/strategy/push_common.go:canonicalCheckpointRefKey":           "carrier: the comparison key itself",
	"cmd/entire/cli/strategy/push_common.go:canonicalSpellingFirst":              "ordering key",
	"cmd/entire/cli/strategy/push_common.go:checkpointRefMayExist":               "checks both spellings",
	"cmd/entire/cli/strategy/unpushed_checkpoints.go:ListOutgoingCheckpoints":    "dedupe key naming the push destination",
}

// TestLocalCheckpointRefLookupsDoNotUseRefName fails when a production function
// outside refNameUsers references checkpoint.RefName or calls a
// canonicalNameCarriers function, or when an entry of either list has gone
// stale.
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
	declared := map[string]bool{}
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
		dir := path.Dir(rel)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				declared[dir+":"+fn.Name.Name] = true
			}
		}
		for _, use := range refNameUses(file, dir) {
			key := rel + ":" + use.function
			seen[key] = true
			if _, allowed := refNameUsers[key]; !allowed {
				t.Errorf("%s:%d: %s uses %s, which yields a checkpoint's canonical remote name. "+
					"Resolve a local ref with checkpoint.StoredRef or LocalRefExists and name a new one with LocalRefNameIn. "+
					"If this use is remote-facing, add %q to refNameUsers with the reason",
					rel, fset.Position(use.pos).Line, use.function, use.name, key)
			}
		}
	}

	if len(seen) == 0 {
		t.Fatal("found no reference to checkpoint.RefName in any production file; the guard's detection has gone stale")
	}
	for _, key := range slices.Sorted(maps.Keys(refNameUsers)) {
		if !seen[key] {
			t.Errorf("refNameUsers lists %s, which no longer uses RefName or a carrier; remove the entry", key)
		}
	}
	for dir, names := range canonicalNameCarriers {
		for _, name := range names {
			if !declared[dir+":"+name] {
				t.Errorf("canonicalNameCarriers lists %s in %s, which declares no such function; update the entry", name, dir)
			}
		}
	}
}

type refNameUse struct {
	function string
	name     string
	pos      token.Pos
}

// refNameUses returns each reference in file to RefName or to a
// canonicalNameCarriers function, with the top-level declaration containing it.
// dir is the file's package directory: package checkpoint's names are
// unqualified there and qualified elsewhere, and an unexported carrier is only
// reachable from its own directory.
func refNameUses(file *ast.File, dir string) []refNameUse {
	exported := map[string]bool{"RefName": true}
	for _, name := range canonicalNameCarriers[checkpointDir] {
		if ast.IsExported(name) {
			exported[name] = true
		}
	}

	qualifier := ""
	bare := map[string]bool{}
	for _, name := range canonicalNameCarriers[dir] {
		bare[name] = true
	}
	if dir == checkpointDir {
		maps.Copy(bare, exported)
	}
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != checkpointImportPath {
			continue
		}
		switch {
		case imp.Name == nil:
			qualifier = path.Base(checkpointImportPath)
		case imp.Name.Name == ".":
			maps.Copy(bare, exported)
		case imp.Name.Name != "_":
			qualifier = imp.Name.Name
		}
	}
	if qualifier == "" && len(bare) == 0 {
		return nil
	}

	var uses []refNameUse
	for _, decl := range file.Decls {
		function := declName(decl)
		var visit func(ast.Node) bool
		visit = func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && qualifier != "" && x.Name == qualifier && exported[n.Sel.Name] {
					uses = append(uses, refNameUse{function, n.Sel.Name, n.Pos()})
				}
				// n.Sel is a field or method name, never one of the guarded
				// functions, so only the receiver side is walked.
				ast.Inspect(n.X, visit)
				return false
			case *ast.KeyValueExpr:
				// A struct literal key names a field, not a function.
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
				if bare[n.Name] {
					uses = append(uses, refNameUse{function, n.Name, n.Pos()})
				}
			}
			return true
		}
		if fn, ok := decl.(*ast.FuncDecl); ok {
			// Skip fn.Name so a guarded function's own declaration is not a use.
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
		name string
		src  string
		dir  string
		want []string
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
			name: "unqualified in package checkpoint, named by receiver",
			src:  "package checkpoint\nfunc (s *store[T]) m() { RefName(1) }",
			dir:  checkpointDir,
			want: []string{"store.m"},
		},
		{
			name: "RefName's own declaration is not a use",
			src:  "package checkpoint\nfunc RefName() {}",
			dir:  checkpointDir,
		},
		{
			name: "field, literal key and selector named RefName",
			src:  "package checkpoint\ntype t struct{ RefName string }\nfunc f(v t) string { return t{RefName: \"x\"}.RefName + v.RefName }",
			dir:  checkpointDir,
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
		{
			name: "carrier called in its own package, as attach's delivery check did",
			src:  "package cli\nfunc checkpointStorageRefsFor() []string { return nil }\nfunc confirmCheckpointDelivered() { for range checkpointStorageRefsFor() {} }",
			dir:  cliDir,
			want: []string{"confirmCheckpointDelivered"},
		},
		{
			name: "unexported carrier's name in another package",
			src:  "package p\nfunc f() { checkpointStorageRefsFor() }",
			dir:  strategyDir,
		},
		{
			name: "exported carrier through an alias",
			src:  "package p\nimport cpkg " + imp + "\nfunc f() { cpkg.OtherShardSpelling(1) }",
			dir:  strategyDir,
			want: []string{"f"},
		},
		{
			name: "exported carrier inside package checkpoint",
			src:  "package checkpoint\nfunc OtherShardSpelling() {}\nfunc StoredRef() { OtherShardSpelling() }",
			dir:  checkpointDir,
			want: []string{"StoredRef"},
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
			for _, use := range refNameUses(file, tt.dir) {
				got = append(got, use.function)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("refNameUses = %v, want %v", got, tt.want)
			}
		})
	}
}
