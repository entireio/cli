package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseHookEvent_SessionStart(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	// Plugin now only sends session_id, not transcript_path
	input := `{"session_id": "sess-abc123"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameSessionStart, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	require.NotNil(t, event, "expected event, got nil")
	if event.Type != agent.SessionStart {
		t.Errorf("expected SessionStart, got %v", event.Type)
	}
	if event.SessionID != "sess-abc123" {
		t.Errorf("expected session_id 'sess-abc123', got %q", event.SessionID)
	}
	// SessionRef is now empty for session-start (no transcript path from plugin)
	if event.SessionRef != "" {
		t.Errorf("expected empty session ref, got %q", event.SessionRef)
	}
}

func TestParseHookEvent_TurnStart(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	// Plugin now only sends session_id and prompt, not transcript_path
	input := `{"session_id": "sess-1", "prompt": "Fix the bug in login.ts"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameTurnStart, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	require.NotNil(t, event, "expected event, got nil")
	if event.Type != agent.TurnStart {
		t.Errorf("expected TurnStart, got %v", event.Type)
	}
	if event.Prompt != "Fix the bug in login.ts" {
		t.Errorf("expected prompt 'Fix the bug in login.ts', got %q", event.Prompt)
	}
	if event.SessionID != "sess-1" {
		t.Errorf("expected session_id 'sess-1', got %q", event.SessionID)
	}
	// SessionRef is computed from session_id, should end with .json
	if !strings.HasSuffix(event.SessionRef, "sess-1.json") {
		t.Errorf("expected session ref to end with 'sess-1.json', got %q", event.SessionRef)
	}
}

func TestParseHookEvent_TurnStart_IncludesModel(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	input := `{"session_id": "sess-model", "prompt": "hello", "model": "claude-sonnet-4-20250514"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameTurnStart, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Model != "claude-sonnet-4-20250514" {
		t.Errorf("expected model 'claude-sonnet-4-20250514', got %q", event.Model)
	}
}

func TestParseHookEvent_TurnStart_EmptyModel(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	// Model field absent — should parse as empty string
	input := `{"session_id": "sess-no-model", "prompt": "hello"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameTurnStart, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Model != "" {
		t.Errorf("expected empty model, got %q", event.Model)
	}
}

func TestParseHookEvent_TurnEnd(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	input := `{"session_id": "sess-2"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameTurnEnd, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	require.NotNil(t, event, "expected event, got nil")
	if event.Type != agent.TurnEnd {
		t.Errorf("expected TurnEnd, got %v", event.Type)
	}
	if event.SessionID != "sess-2" {
		t.Errorf("expected session_id 'sess-2', got %q", event.SessionID)
	}
	// SessionRef is computed from session_id, should end with .json (same pattern as TurnStart)
	if !strings.HasSuffix(event.SessionRef, "sess-2.json") {
		t.Errorf("expected session ref to end with 'sess-2.json', got %q", event.SessionRef)
	}
}

func TestParseHookEvent_Compaction(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	input := `{"session_id": "sess-3"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameCompaction, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	require.NotNil(t, event, "expected event, got nil")
	if event.Type != agent.Compaction {
		t.Errorf("expected Compaction, got %v", event.Type)
	}
	if event.SessionID != "sess-3" {
		t.Errorf("expected session_id 'sess-3', got %q", event.SessionID)
	}
}

func TestParseHookEvent_SessionEnd(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	// Plugin now only sends session_id
	input := `{"session_id": "sess-4"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameSessionEnd, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	require.NotNil(t, event, "expected event, got nil")
	if event.Type != agent.SessionEnd {
		t.Errorf("expected SessionEnd, got %v", event.Type)
	}
}

func TestParseHookEvent_UnknownHook(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	event, err := ag.ParseHookEvent(context.Background(), "unknown-hook", strings.NewReader(`{}`))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event != nil {
		t.Errorf("expected nil event for unknown hook, got %+v", event)
	}
}

func TestParseHookEvent_EmptyInput(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	_, err := ag.ParseHookEvent(context.Background(), HookNameSessionStart, strings.NewReader(""))

	if err == nil {
		t.Fatal("expected error for empty input")
	}
	if !strings.Contains(err.Error(), "empty hook input") {
		t.Errorf("expected 'empty hook input' error, got: %v", err)
	}
}

func TestParseHookEvent_MalformedJSON(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	_, err := ag.ParseHookEvent(context.Background(), HookNameSessionStart, strings.NewReader("not json"))

	if err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}

func TestFormatResumeCommand(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	cmd := ag.FormatResumeCommand("sess-abc123")

	expected := "opencode -s sess-abc123"
	if cmd != expected {
		t.Errorf("expected %q, got %q", expected, cmd)
	}
}

func TestFormatResumeCommand_Empty(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	cmd := ag.FormatResumeCommand("")

	if cmd != "opencode" {
		t.Errorf("expected %q, got %q", "opencode", cmd)
	}
}

func TestHookNames(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	names := ag.HookNames()

	expected := []string{
		HookNameSessionStart,
		HookNameSessionEnd,
		HookNameTurnStart,
		HookNameTurnEnd,
		HookNameCompaction,
		HookNameSubagentStart,
		HookNameSubagentStop,
		HookNameSessionIntent,
	}

	if len(names) != len(expected) {
		t.Fatalf("expected %d hook names, got %d", len(expected), len(names))
	}

	nameSet := make(map[string]bool)
	for _, n := range names {
		nameSet[n] = true
	}
	for _, e := range expected {
		if !nameSet[e] {
			t.Errorf("missing expected hook name: %s", e)
		}
	}
}

func TestParseHookEvent_SubagentStart(t *testing.T) {
	t.Parallel()
	ag := &OpenCodeAgent{}
	input := `{"session_id":"ses_parent","tool_use_id":"call_red","subagent_id":"ses_child","subagent_type":"general","task_description":"Create docs/red.md"}`

	event, err := ag.ParseHookEvent(context.Background(), HookNameSubagentStart, strings.NewReader(input))
	require.NoError(t, err)
	require.NotNil(t, event)
	assert.Equal(t, agent.SubagentStart, event.Type)
	assert.Equal(t, "ses_parent", event.SessionID)
	assert.True(t, strings.HasSuffix(event.SessionRef, filepath.Join(paths.EntireTmpDir, "ses_parent.json")), event.SessionRef)
	assert.Equal(t, "call_red", event.ToolUseID)
	assert.Equal(t, "ses_child", event.SubagentID)
	assert.Equal(t, "general", event.SubagentType)
	assert.Equal(t, "Create docs/red.md", event.TaskDescription)
	assert.True(t, event.DeferredCompletion, "OpenCode completes from tool.execute.after, so the start must record a marker")
}

func TestParseHookEvent_SubagentStart_RejectsUnsafeIDs(t *testing.T) {
	t.Parallel()
	ag := &OpenCodeAgent{}
	for name, input := range map[string]string{
		"child traversal": `{"session_id":"ses_parent","tool_use_id":"call_red","subagent_id":"../etc"}`,
		"missing tool id": `{"session_id":"ses_parent","subagent_id":"ses_child"}`,
		"missing child":   `{"session_id":"ses_parent","tool_use_id":"call_red"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := ag.ParseHookEvent(context.Background(), HookNameSubagentStart, strings.NewReader(input))
			require.Error(t, err)
		})
	}
}

// TestSafeToolUseID pins the mapping of callIDs the checkpoint path validator
// rejects (some providers send e.g. "functions.task:0"): deterministic, path
// safe, and distinct for IDs that sanitize to the same text.
func TestSafeToolUseID(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "call_red-1", safeToolUseID("call_red-1"), "a path-safe ID is kept as is")

	mapped := safeToolUseID("functions.task:0")
	require.NoError(t, validation.ValidateToolUseID(mapped))
	assert.Regexp(t, `^functions_task_0-[0-9a-f]{12}$`, mapped)
	assert.Equal(t, mapped, safeToolUseID("functions.task:0"), "start and stop must map alike")
	assert.NotEqual(t, mapped, safeToolUseID("functions_task:0"), "the hash keeps colliding sanitizations apart")
}

const childExportFixture = `{"info":{"id":"ses_child","parentID":"ses_parent","agent":"general"},"messages":[` +
	`{"info":{"id":"m1","role":"user","time":{"created":1}},"parts":[{"type":"text","text":"make red"}]},` +
	`{"info":{"id":"m2","role":"assistant","time":{"created":2},"tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":5,"write":0}}},` +
	`"parts":[{"type":"tool","tool":"write","callID":"w1","state":{"status":"completed","input":{"filePath":"/repo/docs/red.md"},"metadata":{"files":[{"filePath":"/repo/docs/red.md"}]}}}]}]}`

func TestParseHookEvent_SubagentStop_ParsesWithoutExporting(t *testing.T) {
	// Not parallel: t.Chdir and stubExport.
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	stubExport(t, func(context.Context, *os.Root, string, string) error {
		t.Fatal("the stop hook's parse must not export; the capture does, after its skip checks")
		return nil
	})

	ag := &OpenCodeAgent{}
	input := `{"session_id":"ses_parent","tool_use_id":"call_red","subagent_id":"ses_child","subagent_type":"general","task_description":"Create docs/red.md","started_at":5000}`
	event, err := ag.ParseHookEvent(context.Background(), HookNameSubagentStop, strings.NewReader(input))
	require.NoError(t, err)
	require.NotNil(t, event)

	assert.Equal(t, agent.SubagentEnd, event.Type)
	assert.True(t, event.Final)
	assert.True(t, event.CompletionWithoutLaunch)
	assert.False(t, event.SubagentTranscriptUnavailable, "unavailability is decided by the capture's fetch")
	assert.Equal(t, "ses_parent", event.SessionID)
	assert.Equal(t, "call_red", event.ToolUseID)
	assert.Equal(t, "ses_child", event.SubagentID)
	assert.Equal(t, "general", event.SubagentType)
	assert.Equal(t, "Create docs/red.md", event.TaskDescription)
	assert.True(t, event.SubagentStartedAt.Equal(time.UnixMilli(5000)))
	assert.Empty(t, event.Model, "task records have no model field; the child export carries it")
	assert.Empty(t, event.SubagentTranscriptPath)
	assert.Nil(t, event.TokenUsage)
}

func TestFetchSubagentTranscript_ExportsTheChild(t *testing.T) {
	// Not parallel: t.Chdir and stubExport.
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	var exported []string
	stubExport(t, func(_ context.Context, root *os.Root, sessionID, outputName string) error {
		exported = append(exported, sessionID)
		return root.WriteFile(outputName, []byte(childExportFixture), 0o600)
	})

	ag := &OpenCodeAgent{}
	path, err := ag.FetchSubagentTranscript(context.Background(), "ses_child", "call_red", time.Time{}, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, []string{"ses_child"}, exported, "exactly the child is exported")
	assert.True(t, strings.HasSuffix(path, filepath.Join(paths.EntireTmpDir, "ses_child.call_red.json")), path)
	data, err := ag.ReadTranscript(path)
	require.NoError(t, err)
	usage, err := ag.CalculateTokenUsage(data, 0)
	require.NoError(t, err)
	assert.Equal(t, 100, usage.InputTokens)
	assert.Equal(t, 20, usage.OutputTokens)
	assert.Equal(t, 5, usage.CacheReadTokens)
	assert.Equal(t, 1, usage.APICallCount)
}

func TestFetchSubagentTranscript_ExportFailureIsReturned(t *testing.T) {
	// Not parallel: t.Chdir and stubExport.
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	stubExport(t, func(context.Context, *os.Root, string, string) error {
		return errors.New("opencode not reachable")
	})

	_, err := (&OpenCodeAgent{}).FetchSubagentTranscript(context.Background(), "ses_child", "call_red", time.UnixMilli(5000), time.Time{})
	require.Error(t, err, "the capture marks the record transcript-unavailable on this error")
}

func TestParseHookEvent_SubagentStop_RejectsUnsafeIDs(t *testing.T) {
	// Not parallel: stubExport swaps the package-level runOpenCodeExportToFileFn.
	ag := &OpenCodeAgent{}
	stubExport(t, func(context.Context, *os.Root, string, string) error {
		t.Fatalf("export must not be attempted for a rejected payload")
		return nil
	})
	_, err := ag.ParseHookEvent(context.Background(), HookNameSubagentStop,
		strings.NewReader(`{"session_id":"ses_parent","tool_use_id":"call_red","subagent_id":"../../evil"}`))
	require.Error(t, err)
}

func TestPrepareTranscript_AlwaysRefreshesTranscript(t *testing.T) {
	// t.Chdir, not just t.TempDir: fetchAndCacheExport resolves the repo root from
	// CWD, so without this the export is staged in the developer's own repo.
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	transcriptPath := filepath.Join(t.TempDir(), "sess-123.json")

	// Create an existing file with stale data
	if err := os.WriteFile(transcriptPath, []byte(`{"info":{},"messages":[]}`), 0o600); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	wantErr := errors.New("refresh attempted")
	stubExport(t, func(context.Context, *os.Root, string, string) error { return wantErr })

	err := (&OpenCodeAgent{}).PrepareTranscript(context.Background(), transcriptPath)
	if !errors.Is(err, wantErr) {
		t.Fatalf("PrepareTranscript error = %v, want %v", err, wantErr)
	}
}

func TestPrepareTranscript_ErrorOnInvalidPath(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}

	// Path without .json extension
	err := ag.PrepareTranscript(context.Background(), "/tmp/not-a-json-file")
	if err == nil {
		t.Fatal("expected error for path without .json extension")
	}
	if !strings.Contains(err.Error(), "invalid OpenCode transcript path") {
		t.Errorf("expected 'invalid OpenCode transcript path' error, got: %v", err)
	}
}

// TestPrepareTranscript_BrokenSymlinkFallsThroughToExport documents what a broken
// symlink actually does. The old name and comment claimed os.Stat returns a
// non-IsNotExist error that PrepareTranscript surfaces as a stat error, but Stat
// follows the link and reports ENOENT, so the guard does not fire and the path
// falls through to the export — which is why this test used to spawn the real
// `opencode` binary inside the developer's repository (and, per OpenCode's own
// bootstrap behavior, could rewrite .opencode/package-lock.json there).
func TestPrepareTranscript_BrokenSymlinkFallsThroughToExport(t *testing.T) {
	// Not parallel: t.Chdir. See TestPrepareTranscript_AlwaysRefreshesTranscript.
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	transcriptPath := filepath.Join(t.TempDir(), "broken-link.json")
	if err := os.Symlink("/nonexistent/target", transcriptPath); err != nil {
		t.Skipf("cannot create symlink (permission denied?): %v", err)
	}

	wantErr := errors.New("export attempted")
	stubExport(t, func(context.Context, *os.Root, string, string) error { return wantErr })

	err := (&OpenCodeAgent{}).PrepareTranscript(context.Background(), transcriptPath)
	if !errors.Is(err, wantErr) {
		t.Fatalf("PrepareTranscript error = %v, want the export error %v", err, wantErr)
	}
}

func TestPrepareTranscript_ErrorOnEmptySessionID(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}

	// Path with empty session ID (.json with no basename)
	err := ag.PrepareTranscript(context.Background(), "/tmp/.json")
	if err == nil {
		t.Fatal("expected error for empty session ID")
	}
	if !strings.Contains(err.Error(), "empty session ID") {
		t.Errorf("expected 'empty session ID' error, got: %v", err)
	}
}

func TestParseHookEvent_TurnStart_InvalidSessionID(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	input := `{"session_id": "../escape", "prompt": "hello"}`

	_, err := ag.ParseHookEvent(context.Background(), HookNameTurnStart, strings.NewReader(input))

	if err == nil {
		t.Fatal("expected error for path-traversal session ID")
	}
	if !strings.Contains(err.Error(), "contains path separators") {
		t.Errorf("expected 'contains path separators' error, got: %v", err)
	}
}

func TestParseHookEvent_TurnEnd_InvalidSessionID(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	input := `{"session_id": "../escape"}`

	_, err := ag.ParseHookEvent(context.Background(), HookNameTurnEnd, strings.NewReader(input))

	if err == nil {
		t.Fatal("expected error for path-traversal session ID")
	}
	if !strings.Contains(err.Error(), "contains path separators") {
		t.Errorf("expected 'contains path separators' error, got: %v", err)
	}
}

func TestFetchAndCacheExport_WritesAndValidatesExportFile(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	original := runOpenCodeExportToFileFn
	runOpenCodeExportToFileFn = func(_ context.Context, root *os.Root, sessionID, outputName string) error {
		if sessionID != "ses_abc123" {
			return fmt.Errorf("unexpected session id: %s", sessionID)
		}
		return root.WriteFile(outputName, []byte(`{"info":{"id":"ses_abc123"},"messages":[]}`), 0o600)
	}
	t.Cleanup(func() {
		runOpenCodeExportToFileFn = original
	})

	ag := &OpenCodeAgent{}
	transcriptPath, err := ag.fetchAndCacheExport(context.Background(), "ses_abc123")
	require.NoError(t, err)

	content, err := os.ReadFile(transcriptPath)
	require.NoError(t, err)
	require.True(t, json.Valid(content), "expected cached transcript to be valid JSON")
	require.Contains(t, string(content), "\"ses_abc123\"")
}

// cachedTranscriptFixture sets up a repo whose .entire/tmp already holds a
// hook-cached transcript for sessionID, and returns its path. This is the file
// every export has to protect: nothing condenses it into a checkpoint until the
// user commits, so until then it is the only local copy of the session.
func cachedTranscriptFixture(t *testing.T, sessionID, content string) string {
	t.Helper()

	repo := t.TempDir()
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	tmpDir := filepath.Join(repo, paths.EntireTmpDir)
	require.NoError(t, os.MkdirAll(tmpDir, 0o750))
	cached := filepath.Join(tmpDir, sessionID+".json")
	require.NoError(t, os.WriteFile(cached, []byte(content), 0o600))
	return cached
}

// stubExport replaces the export runner for the duration of the test. The stub
// receives the .entire root and the staging name within it, exactly as the real
// runner does.
func stubExport(t *testing.T, fn func(ctx context.Context, root *os.Root, sessionID, outputName string) error) {
	t.Helper()

	original := runOpenCodeExportToFileFn
	runOpenCodeExportToFileFn = fn
	t.Cleanup(func() { runOpenCodeExportToFileFn = original })
}

// assertNoStagedExports fails if a staged export was left behind next to cached.
func assertNoStagedExports(t *testing.T, cached string) {
	t.Helper()

	entries, err := os.ReadDir(filepath.Dir(cached))
	require.NoError(t, err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), exportStagePrefix) {
			t.Errorf("staged export left behind: %s", entry.Name())
		}
	}
}

// TestFetchAndCacheExport_PartialFailurePreservesCachedTranscript covers an export
// that writes some output and then fails — a rejected session mid-stream, or the
// 30s timeout firing.
func TestFetchAndCacheExport_PartialFailurePreservesCachedTranscript(t *testing.T) {
	const (
		sessionID = "ses_partial"
		cached    = `{"info":{"id":"ses_partial"},"messages":[1,2,3]}`
	)
	cachedPath := cachedTranscriptFixture(t, sessionID, cached)

	stubExport(t, func(_ context.Context, root *os.Root, _, outputName string) error {
		if err := root.WriteFile(outputName, []byte(`{"info":{"id":"ses_par`), 0o600); err != nil {
			return err
		}
		return errors.New("export timed out")
	})

	_, err := (&OpenCodeAgent{}).fetchAndCacheExport(context.Background(), sessionID)
	require.Error(t, err)

	got, readErr := os.ReadFile(cachedPath)
	require.NoError(t, readErr, "cached transcript was destroyed by a failed export")
	require.JSONEq(t, cached, string(got), "cached transcript was modified by a failed export")
	assertNoStagedExports(t, cachedPath)
}

// TestFetchAndCacheExport_TruncatedZeroExitPreservesCachedTranscript covers the
// nastier variant: `opencode export` exits 0 having written truncated output. The
// install must not happen, because attach's os.Stat branch would accept the
// corrupt file and treat PrepareTranscript's failure as best-effort — using a
// truncated transcript silently, where a missing one would be re-fetched.
func TestFetchAndCacheExport_TruncatedZeroExitPreservesCachedTranscript(t *testing.T) {
	const (
		sessionID = "ses_truncated"
		cached    = `{"info":{"id":"ses_truncated"},"messages":[1,2,3]}`
	)
	cachedPath := cachedTranscriptFixture(t, sessionID, cached)

	stubExport(t, func(_ context.Context, root *os.Root, _, outputName string) error {
		// Exit 0, truncated payload.
		return root.WriteFile(outputName, []byte(`{"info":{"id":"ses_trun`), 0o600)
	})

	_, err := (&OpenCodeAgent{}).fetchAndCacheExport(context.Background(), sessionID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid transcript data")

	got, readErr := os.ReadFile(cachedPath)
	require.NoError(t, readErr, "cached transcript was destroyed by a zero-exit truncated export")
	require.JSONEq(t, cached, string(got), "cached transcript was replaced with truncated output")
	assertNoStagedExports(t, cachedPath)
}

func TestFetchAndCacheExport_EmptyZeroExitPreservesCachedTranscript(t *testing.T) {
	const (
		sessionID = "ses_empty"
		cached    = `{"info":{"id":"ses_empty"},"messages":[1,2,3]}`
	)
	cachedPath := cachedTranscriptFixture(t, sessionID, cached)

	stubExport(t, func(_ context.Context, root *os.Root, _, outputName string) error {
		return root.WriteFile(outputName, nil, 0o600)
	})

	_, err := (&OpenCodeAgent{}).fetchAndCacheExport(context.Background(), sessionID)
	require.Error(t, err)

	got, readErr := os.ReadFile(cachedPath)
	require.NoError(t, readErr, "cached transcript was destroyed by an empty export")
	require.JSONEq(t, cached, string(got))
	assertNoStagedExports(t, cachedPath)
}

func TestFetchAndCacheExport_InstallsValidExportOverCachedTranscript(t *testing.T) {
	const (
		sessionID = "ses_replace"
		cached    = `{"info":{"id":"ses_replace"},"messages":[1]}`
		fresh     = `{"info":{"id":"ses_replace"},"messages":[1,2,3,4]}`
	)
	cachedPath := cachedTranscriptFixture(t, sessionID, cached)

	stubExport(t, func(_ context.Context, root *os.Root, _, outputName string) error {
		// The staging path is not the live transcript, so the cached copy must
		// still be intact at this point.
		current, err := os.ReadFile(cachedPath)
		if err != nil {
			return err
		}
		if string(current) != cached {
			return fmt.Errorf("export wrote through to the live transcript: %q", string(current))
		}
		return root.WriteFile(outputName, []byte(fresh), 0o600)
	})

	got, err := (&OpenCodeAgent{}).fetchAndCacheExport(context.Background(), sessionID)
	require.NoError(t, err)
	require.Equal(t, sessionID+".json", filepath.Base(got),
		"should return the live transcript path, not the staging path")

	content, err := os.ReadFile(cachedPath)
	require.NoError(t, err)
	require.JSONEq(t, fresh, string(content))
	assertNoStagedExports(t, cachedPath)
}

func TestFetchTranscript_ValidatesSessionID(t *testing.T) {
	t.Parallel()

	ag := &OpenCodeAgent{}
	if _, err := ag.FetchTranscript(context.Background(), "bad/session-id"); err == nil {
		t.Fatal("expected error for session ID with path separator, got nil")
	}
}

func TestFetchTranscript_AttemptsExport(t *testing.T) {
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	wantErr := errors.New("export attempted")
	original := runOpenCodeExportToFileFn
	runOpenCodeExportToFileFn = func(context.Context, *os.Root, string, string) error { return wantErr }
	t.Cleanup(func() { runOpenCodeExportToFileFn = original })

	ag := &OpenCodeAgent{}
	_, err := ag.FetchTranscript(context.Background(), "test-fetch-transcript-no-such-session")
	if !errors.Is(err, wantErr) {
		t.Fatalf("FetchTranscript error = %v, want %v", err, wantErr)
	}
}

func TestFetchTranscript_ReportsInvalidJSON(t *testing.T) {
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	original := runOpenCodeExportToFileFn
	runOpenCodeExportToFileFn = func(_ context.Context, root *os.Root, _, outputName string) error {
		return root.WriteFile(outputName, []byte("not json"), 0o600)
	}
	t.Cleanup(func() { runOpenCodeExportToFileFn = original })

	const sessionID = "test-invalid-json"
	_, err := (&OpenCodeAgent{}).FetchTranscript(context.Background(), sessionID)
	want := `OpenCode returned invalid transcript data for session "test-invalid-json". Try updating OpenCode and running the command again.`
	if err == nil || err.Error() != want {
		t.Fatalf("FetchTranscript error = %v, want %q", err, want)
	}
}

// The plugin says when it starts a turn with nowhere to put Entire's context.
func TestParseHookEvent_TurnStart_NoContext(t *testing.T) {
	t.Parallel()
	ag := &OpenCodeAgent{}
	for input, want := range map[string]bool{
		`{"session_id": "sess-1", "prompt": "hi"}`:                   false,
		`{"session_id": "sess-1", "prompt": "", "no_context": true}`: true,
	} {
		event, err := ag.ParseHookEvent(context.Background(), HookNameTurnStart, strings.NewReader(input))
		require.NoError(t, err)
		require.Equal(t, want, event.NoContextInjection, input)
	}
}

// The envelope carries the text for OpenCode 1 and the keyed entries for
// OpenCode 2.
func TestRenderContextInjection_TextAndEntries(t *testing.T) {
	t.Parallel()
	ag := &OpenCodeAgent{}
	out, err := ag.RenderContextInjection(agent.ContextInjection{
		Text:    "base intent",
		Entries: []agent.ContextEntry{{Key: "entire", Text: "base"}, {Key: "entire-session-intent", Text: "intent"}},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"inject_context":"base intent","inject_entries":[{"key":"entire","text":"base"},{"key":"entire-session-intent","text":"intent"}]}`, string(out))

	out, err = ag.RenderContextInjection(agent.ContextInjection{Text: "  "})
	require.NoError(t, err)
	require.Nil(t, out)
}

// The OpenCode 1 plugin says its compaction dropped Entire's context.
func TestParseHookEvent_Compaction_ContextDropped(t *testing.T) {
	t.Parallel()
	ag := &OpenCodeAgent{}
	for input, want := range map[string]bool{
		`{"session_id": "sess-1"}`:                          false,
		`{"session_id": "sess-1", "context_dropped": true}`: true,
	} {
		event, err := ag.ParseHookEvent(context.Background(), HookNameCompaction, strings.NewReader(input))
		require.NoError(t, err)
		require.Equal(t, want, event.ContextDropped, input)
	}
}
