package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claudeHooksDoc is the reference whose handler pointers this test keeps honest.
var claudeHooksDoc = filepath.Join("..", "..", "..", "docs", "architecture", "claude-hooks-integration.md")

// claudeHookHandlerRef matches a handler pointer as the doc writes it, e.g.
// "- **Handler**: `handleLifecycleTurnEnd()` in `lifecycle.go`".
var claudeHookHandlerRef = regexp.MustCompile("\\*\\*Handler\\*\\*: `(\\w+)\\(\\)` in `([\\w./-]+\\.go)`")

// documentedClaudeHookHandlers holds every function the doc may name as a
// handler. Names and files are read from the function values themselves, so
// renaming a handler breaks the doc's old name without a string to update here.
var documentedClaudeHookHandlers = []any{
	handleLifecycleSessionStart,
	handleLifecycleTurnStart,
	handleLifecycleTurnEnd,
	handleLifecycleSubagentStart,
	handleLifecycleSubagentEnd,
}

// claudeHookHandlerFiles maps each documented handler's name to the base name of
// the file that declares it.
func claudeHookHandlerFiles(t *testing.T) map[string]string {
	t.Helper()
	files := make(map[string]string, len(documentedClaudeHookHandlers))
	for _, fn := range documentedClaudeHookHandlers {
		pc := reflect.ValueOf(fn).Pointer()
		f := runtime.FuncForPC(pc)
		require.NotNil(t, f)
		qualified := f.Name()
		name := qualified[strings.LastIndex(qualified, ".")+1:]
		file, _ := f.FileLine(pc)
		files[name] = filepath.Base(file)
	}
	return files
}

// TestClaudeHooksDocHandlerRefs checks that each handler pointer in
// claude-hooks-integration.md names a function that exists and the file that
// declares it. Line numbers are deliberately not part of the pointer: they go
// stale on every unrelated edit.
func TestClaudeHooksDocHandlerRefs(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(claudeHooksDoc)
	require.NoError(t, err)

	refs := claudeHookHandlerRef.FindAllStringSubmatch(string(content), -1)
	require.NotEmpty(t, refs, "%s has no handler pointers; the pattern no longer matches the doc", claudeHooksDoc)
	require.Len(t, refs, strings.Count(string(content), "**Handler**:"),
		"every handler pointer in %s must read **Handler**: `name()` in `file.go`, with no line number", claudeHooksDoc)

	handlers := claudeHookHandlerFiles(t)
	for _, ref := range refs {
		name, wantFile := ref[1], ref[2]
		file, ok := handlers[name]
		if !assert.True(t, ok, "%s names %s(), which is not a known hook handler: fix the doc, or add the function to documentedClaudeHookHandlers", claudeHooksDoc, name) {
			continue
		}
		assert.Equal(t, wantFile, file, "%s says %s() is in %s", claudeHooksDoc, name, wantFile)
	}
}
