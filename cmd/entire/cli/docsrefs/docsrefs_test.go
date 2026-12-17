// Package docsrefs holds checks that the repository documentation still points
// at code that exists.
package docsrefs

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// cliPackageDir is the directory of the package the hook documentation
	// points into.
	cliPackageDir = ".."
	hookDocPath   = "../../../../docs/architecture/claude-hooks-integration.md"
)

// handlerRef matches a handler pointer as written in the hook documentation,
// e.g. "- **Handler**: `handleLifecycleTurnEnd()` in `lifecycle.go`".
var handlerRef = regexp.MustCompile("\\*\\*Handler\\*\\*: `(\\w+)\\(\\)` in `([\\w./-]+\\.go)(?::\\d+)?`")

// funcDecl matches a package-level function declaration. Methods are skipped on
// purpose: the documentation names the handler function itself.
var funcDecl = regexp.MustCompile(`(?m)^func (\w+)\(`)

// TestClaudeHooksDocHandlerRefs keeps the handler pointers of
// docs/architecture/claude-hooks-integration.md pointing at code that exists.
// The document named handleSessionStart() and friends in
// hooks_claudecode_handlers.go long after the lifecycle dispatcher replaced that
// file, so every handler pointer in it led to a dead end.
func TestClaudeHooksDocHandlerRefs(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(hookDocPath)
	require.NoError(t, err)

	refs := handlerRef.FindAllStringSubmatch(string(content), -1)
	require.NotEmpty(t, refs, "%s documents no handler references", hookDocPath)

	files, err := filepath.Glob(filepath.Join(cliPackageDir, "*.go"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	declared := make(map[string]bool, len(files))
	for _, file := range files {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, match := range funcDecl.FindAllStringSubmatch(string(src), -1) {
			declared[match[1]] = true
		}
	}

	for _, ref := range refs {
		name, file := ref[1], ref[2]
		assert.True(t, declared[name], "%s names %s(), which the cli package does not declare", hookDocPath, name)
		_, err := os.Stat(filepath.Join(cliPackageDir, file))
		assert.NoError(t, err, "%s names %s, which does not exist", hookDocPath, file)
	}
}
