package zcode_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/zcode"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

func TestParseHookEvent_AllLifecycleHooks(t *testing.T) {
	t.Parallel()

	ag := &zcode.ZCodeAgent{}
	ctx := context.Background()

	t.Run("SessionStart startup", func(t *testing.T) {
		t.Parallel()
		payload := `{"cwd":"/tmp/repo","hookEventName":"SessionStart","model":"fixture/mock-glm","sessionId":"sess_c876a1a0-5264-4c23-b649-c1bc9a43c3d2","source":"startup","turnId":"turn_1","transcriptPath":"/tmp/zcode-hook-abc/transcript.jsonl"}`
		ev, err := ag.ParseHookEvent(ctx, zcode.HookNameSessionStart, strings.NewReader(payload))
		require.NoError(t, err)
		require.NotNil(t, ev)
		require.Equal(t, agent.SessionStart, ev.Type)
		require.Equal(t, "sess_c876a1a0-5264-4c23-b649-c1bc9a43c3d2", ev.SessionID)
		require.Equal(t, "fixture/mock-glm", ev.Model)
		require.Equal(t, "turn_1", ev.TurnID)
		require.NotContains(t, ev.SessionRef, "zcode-hook-abc", "ephemeral 1-line hook temp file must not be used as SessionRef")
		require.True(t, strings.HasSuffix(ev.SessionRef, "sess_c876a1a0-5264-4c23-b649-c1bc9a43c3d2.jsonl"))
	})

	t.Run("SessionStart compact maps to Compaction", func(t *testing.T) {
		t.Parallel()
		payload := `{"hookEventName":"SessionStart","sessionId":"sess_compact_1","source":"compact"}`
		ev, err := ag.ParseHookEvent(ctx, zcode.HookNameSessionStart, strings.NewReader(payload))
		require.NoError(t, err)
		require.NotNil(t, ev)
		require.Equal(t, agent.Compaction, ev.Type)
		require.Equal(t, "sess_compact_1", ev.SessionID)
	})

	t.Run("UserPromptSubmit maps to TurnStart", func(t *testing.T) {
		t.Parallel()
		payload := `{"cwd":"/tmp/repo","hookEventName":"UserPromptSubmit","prompt":"Create and edit hello.txt","sessionId":"sess_123","turnId":"turn_2"}`
		ev, err := ag.ParseHookEvent(ctx, zcode.HookNameUserPromptSubmit, strings.NewReader(payload))
		require.NoError(t, err)
		require.NotNil(t, ev)
		require.Equal(t, agent.TurnStart, ev.Type)
		require.Equal(t, "sess_123", ev.SessionID)
		require.Equal(t, "Create and edit hello.txt", ev.Prompt)
		require.Equal(t, "turn_2", ev.TurnID)
	})

	t.Run("PreToolUse Agent maps to SubagentStart; Read returns nil", func(t *testing.T) {
		t.Parallel()
		agentPayload := `{"hookEventName":"PreToolUse","sessionId":"sess_123","toolCallId":"functions.Agent:0","toolName":"Agent","toolInput":{"description":"inspect","prompt":"check code"}}`
		ev, err := ag.ParseHookEvent(ctx, zcode.HookNamePreToolUse, strings.NewReader(agentPayload))
		require.NoError(t, err)
		require.NotNil(t, ev)
		require.Equal(t, agent.SubagentStart, ev.Type)
		require.Contains(t, ev.ToolUseID, "functions_Agent_0-")

		readPayload := `{"hookEventName":"PreToolUse","sessionId":"sess_123","toolCallId":"call_read","toolName":"Read","toolInput":{"file_path":"a.go"}}`
		nilEv, err := ag.ParseHookEvent(ctx, zcode.HookNamePreToolUse, strings.NewReader(readPayload))
		require.NoError(t, err)
		require.Nil(t, nilEv)
	})

	t.Run("PostToolUse Write and Edit map to ToolUse", func(t *testing.T) {
		t.Parallel()
		writePayload := `{"cwd":"/tmp/repo","hookEventName":"PostToolUse","sessionId":"sess_123","toolCallId":"call_0","toolName":"Write","toolInput":{"file_path":"hello.txt","content":"hi"},"toolResponse":{"type":"create","filePath":"hello.txt"}}`
		ev, err := ag.ParseHookEvent(ctx, zcode.HookNamePostToolUse, strings.NewReader(writePayload))
		require.NoError(t, err)
		require.NotNil(t, ev)
		require.Equal(t, agent.ToolUse, ev.Type)
		require.Equal(t, []string{"hello.txt"}, ev.NewFiles)
		require.Empty(t, ev.ModifiedFiles)

		editPayload := `{"cwd":"/tmp/repo","hookEventName":"PostToolUse","sessionId":"sess_123","toolCallId":"call_1","toolName":"Edit","toolInput":{"file_path":"hello.txt","old_string":"hi","new_string":"yo"},"toolResponse":{"filePath":"hello.txt"}}`
		evEdit, err := ag.ParseHookEvent(ctx, zcode.HookNamePostToolUse, strings.NewReader(editPayload))
		require.NoError(t, err)
		require.NotNil(t, evEdit)
		require.Equal(t, agent.ToolUse, evEdit.Type)
		require.Equal(t, []string{"hello.txt"}, evEdit.ModifiedFiles)
	})

	t.Run("PostToolUse Agent completed vs async_launched", func(t *testing.T) {
		t.Parallel()
		donePayload := `{"hookEventName":"PostToolUse","sessionId":"sess_123","toolCallId":"call_ag","toolName":"Agent","toolInput":{"description":"sub"},"toolResponse":{"status":"completed","agentId":"ag_1","agentType":"coder"}}`
		ev, err := ag.ParseHookEvent(ctx, zcode.HookNamePostToolUse, strings.NewReader(donePayload))
		require.NoError(t, err)
		require.NotNil(t, ev)
		require.Equal(t, agent.SubagentEnd, ev.Type)
		require.Equal(t, "call_ag", ev.ToolUseID)
		require.Equal(t, "ag_1", ev.SubagentID)
		require.Equal(t, "coder", ev.SubagentType)
		require.True(t, ev.SubagentTranscriptUnavailable)

		asyncPayload := `{"hookEventName":"PostToolUse","sessionId":"sess_123","toolCallId":"call_bg","toolName":"Agent","toolResponse":{"status":"async_launched","agentId":"ag_2"}}`
		bgEv, err := ag.ParseHookEvent(ctx, zcode.HookNamePostToolUse, strings.NewReader(asyncPayload))
		require.NoError(t, err)
		require.Nil(t, bgEv)
	})

	t.Run("Stop maps to TurnEnd including snake_case fallback", func(t *testing.T) {
		t.Parallel()
		payload := `{"hook_event_name":"Stop","session_id":"sess_snake_1","responsePreview":"All done!","stop_hook_active":false}`
		ev, err := ag.ParseHookEvent(ctx, zcode.HookNameStop, strings.NewReader(payload))
		require.NoError(t, err)
		require.NotNil(t, ev)
		require.Equal(t, agent.TurnEnd, ev.Type)
		require.Equal(t, "sess_snake_1", ev.SessionID)
	})

	t.Run("unknown hook and error cases", func(t *testing.T) {
		t.Parallel()
		unknownEv, err := ag.ParseHookEvent(ctx, "unknown-verb", strings.NewReader(`{}`))
		require.NoError(t, err)
		require.Nil(t, unknownEv)

		_, err = ag.ParseHookEvent(ctx, zcode.HookNameSessionStart, strings.NewReader(""))
		require.Error(t, err)

		_, err = ag.ParseHookEvent(ctx, zcode.HookNameSessionStart, strings.NewReader("{bad json"))
		require.Error(t, err)
	})
}

func TestPrepareTranscript_CreatesMissingCacheSubdirAndSupportsLegacySchema(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not available on PATH")
	}

	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, ".entire"), 0o750))
	t.Chdir(repoDir)

	dbPath := filepath.Join(t.TempDir(), "legacy.sqlite")
	t.Setenv("ENTIRE_TEST_ZCODE_SESSION_DB", dbPath)

	schemaSQL := `
CREATE TABLE session (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  parent_id TEXT,
  slug TEXT NOT NULL,
  directory TEXT NOT NULL,
  title TEXT NOT NULL,
  version TEXT NOT NULL,
  revert TEXT,
  time_created INTEGER NOT NULL,
  time_updated INTEGER NOT NULL
);
CREATE TABLE message (
  id TEXT PRIMARY KEY,
  session_id TEXT NOT NULL,
  time_created INTEGER NOT NULL,
  time_updated INTEGER NOT NULL,
  data TEXT NOT NULL
);
CREATE TABLE part (
  id TEXT PRIMARY KEY,
  message_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  time_created INTEGER NOT NULL,
  time_updated INTEGER NOT NULL,
  data TEXT NOT NULL,
  sort_order INTEGER NOT NULL DEFAULT 0
);
INSERT INTO session VALUES ('sess_legacy_1','proj_1',NULL,'slug','/tmp','Legacy','0.16.0',NULL,100,200);
INSERT INTO message VALUES ('m1','sess_legacy_1',101,101,'{"role":"user"}');
INSERT INTO part VALUES ('p1','m1','sess_legacy_1',101,101,'{"type":"text","text":"hello legacy"}',0);
`
	cmd := exec.CommandContext(context.Background(), "sqlite3", dbPath, schemaSQL)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	ag := &zcode.ZCodeAgent{}
	targetRef := filepath.Join(repoDir, ".entire", "tmp", "zcode", "sess_legacy_1.jsonl")

	// Before PrepareTranscript, .entire/tmp/zcode does not exist yet:
	// GetTranscriptPosition and PrepareTranscript must both treat wrapped ErrNotExist cleanly.
	pos, err := ag.GetTranscriptPosition(targetRef)
	require.NoError(t, err)
	require.Equal(t, 0, pos)

	require.NoError(t, ag.PrepareTranscript(context.Background(), targetRef))
	posAfter, err := ag.GetTranscriptPosition(targetRef)
	require.NoError(t, err)
	require.Equal(t, 2, posAfter)
}
