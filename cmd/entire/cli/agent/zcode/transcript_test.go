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
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

func seedZCodeSQLiteDB(t *testing.T, dbPath string) {
	t.Helper()
	sql := `
PRAGMA journal_mode=WAL;
CREATE TABLE session (
  id text primary key, project_id text not null, workspace_id text, parent_id text,
  slug text not null, directory text not null, path text, title text not null,
  version text not null, revert text, time_created integer not null, time_updated integer not null
);
CREATE TABLE message (
  id text primary key, session_id text not null,
  time_created integer not null, time_updated integer not null,
  data text not null, sequence integer
);
CREATE TABLE part (
  id text primary key, message_id text not null, session_id text not null,
  time_created integer not null, time_updated integer not null,
  data text not null, sequence integer
);

INSERT INTO session VALUES (
  'sess_test_1', 'proj_demo', NULL, NULL, 'sess_test_1', '/repo', '/repo',
  'Implement greeting', '0.17.1', NULL, 1700000000000, 1700000005000
);

INSERT INTO message VALUES (
  'msg_u1', 'sess_test_1', 1700000000001, 1700000000001,
  '{"role":"user","semantics":{"origin":"real_user","kind":"user_prompt","transcriptVisibility":"visible"}}', 0
);
INSERT INTO part VALUES (
  'part_u1', 'msg_u1', 'sess_test_1', 1700000000001, 1700000000001,
  '{"type":"text","text":"Create hello.txt and update main.go"}', 0
);

INSERT INTO message VALUES (
  'msg_env', 'sess_test_1', 1700000000002, 1700000000002,
  '{"role":"user","synthetic":true,"visibility":"model-only","semantics":{"origin":"agent_runtime","kind":"system_reminder","transcriptVisibility":"hidden"}}', 1
);
INSERT INTO part VALUES (
  'part_env', 'msg_env', 'sess_test_1', 1700000000002, 1700000000002,
  '{"type":"text","text":"# Environment\nPrimary working directory: /repo","synthetic":true}', 0
);

INSERT INTO message VALUES (
  'msg_a1', 'sess_test_1', 1700000000003, 1700000002000,
  '{"role":"assistant","modelId":"GLM-5.4","providerId":"zai","tokens":{"total":365,"input":200,"output":40,"reasoning":15,"cache":{"read":100,"write":10}}}', 2
);
INSERT INTO part VALUES (
  'part_a1_tool1', 'msg_a1', 'sess_test_1', 1700000000500, 1700000001000,
  '{"type":"tool","tool":"Write","callID":"c1","state":{"status":"completed","input":{"file_path":"hello.txt","content":"hello"}}}', 0
);
INSERT INTO part VALUES (
  'part_a1_tool2', 'msg_a1', 'sess_test_1', 1700000001100, 1700000001500,
  '{"type":"tool","tool":"Edit","callID":"c2","state":{"status":"completed","input":{"file_path":"main.go"},"metadata":{"display":{"kind":"file_diff","filePath":"main.go"}}}}', 1
);
INSERT INTO part VALUES (
  'part_a1_txt', 'msg_a1', 'sess_test_1', 1700000001600, 1700000002000,
  '{"type":"text","text":"All set!"}', 2
);

INSERT INTO message VALUES (
  'msg_u2', 'sess_test_1', 1700000003000, 1700000003000,
  '{"role":"user","semantics":{"origin":"real_user","kind":"user_prompt","transcriptVisibility":"visible"}}', 3
);
INSERT INTO part VALUES (
  'part_u2', 'msg_u2', 'sess_test_1', 1700000003000, 1700000003000,
  '{"type":"text","text":"Second turn prompt"}', 0
);

INSERT INTO message VALUES (
  'msg_a2', 'sess_test_1', 1700000004000, 1700000005000,
  '{"role":"assistant","modelId":"GLM-5.4","tokens":{"total":120,"input":100,"output":20,"reasoning":5,"cache":{"read":0,"write":0}}}', 4
);
INSERT INTO part VALUES (
  'part_a2_tool', 'msg_a2', 'sess_test_1', 1700000004200, 1700000004800,
  '{"type":"tool","tool":"Edit","callID":"c3","state":{"status":"completed","input":{"file_path":"second.go"}}}', 0
);
`
	cmd := exec.CommandContext(context.Background(), "sqlite3", dbPath)
	cmd.Stdin = strings.NewReader(sql)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "sqlite3 seed failed: %s", string(out))
}

func TestSQLiteExportAnalyzeAndRestoreRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}

	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, ".entire"), 0o750))
	t.Chdir(repoDir)

	dbDir := t.TempDir()
	srcDB := filepath.Join(dbDir, "src.sqlite")
	seedZCodeSQLiteDB(t, srcDB)
	t.Setenv("ENTIRE_TEST_ZCODE_SESSION_DB", srcDB)

	ag := &zcode.ZCodeAgent{}
	ctx := context.Background()

	// 1. Export via FetchTranscript / PrepareTranscript.
	transcriptPath, err := ag.FetchTranscript(ctx, "sess_test_1")
	require.NoError(t, err)
	require.FileExists(t, transcriptPath)
	require.NoError(t, ag.PrepareTranscript(ctx, transcriptPath))

	raw, err := ag.ReadTranscript(transcriptPath)
	require.NoError(t, err)

	// 2. Position & offset slicing consistency (1 session line + 5 message lines = 6 lines).
	pos, err := ag.GetTranscriptPosition(transcriptPath)
	require.NoError(t, err)
	require.Equal(t, 6, pos)

	// 3. Prompt extraction ignores synthetic model-only user message (`msg_env`).
	allPrompts, err := ag.ExtractPrompts(transcriptPath, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"Create hello.txt and update main.go", "Second turn prompt"}, allPrompts)

	turn2Prompts, err := ag.ExtractPrompts(transcriptPath, 4)
	require.NoError(t, err)
	require.Equal(t, []string{"Second turn prompt"}, turn2Prompts)

	slicedBytes := transcriptlib.SliceFromLine(raw, 4)
	slicedPrompts, err := ag.ExtractPromptsFromTranscript(slicedBytes, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"Second turn prompt"}, slicedPrompts)

	// 4. Modified files extraction (whole & from offset).
	filesAll, endPos, err := ag.ExtractModifiedFilesFromOffset(ctx, transcriptPath, 0)
	require.NoError(t, err)
	require.Equal(t, 6, endPos)
	require.Equal(t, []string{"hello.txt", "main.go", "second.go"}, filesAll)

	filesTurn2, _, err := ag.ExtractModifiedFilesFromOffset(ctx, transcriptPath, 4)
	require.NoError(t, err)
	require.Equal(t, []string{"second.go"}, filesTurn2)

	// 5. Token calculation & OutputWithReasoning.
	// msg_a1: total(365) == 200+40+15+100+10 -> reasoning is separate -> output = 40+15 = 55.
	// msg_a2: total(120) == 100+20+0+0 -> reasoning already inside output -> output = 20.
	usage, err := ag.CalculateTokenUsage(raw, 0)
	require.NoError(t, err)
	require.Equal(t, 300, usage.InputTokens)
	require.Equal(t, 75, usage.OutputTokens)
	require.Equal(t, 100, usage.CacheReadTokens)
	require.Equal(t, 10, usage.CacheCreationTokens)
	require.Equal(t, 2, usage.APICallCount)

	// 6. Model extraction & condensed transcript.
	model, err := ag.ExtractModel(raw)
	require.NoError(t, err)
	require.Equal(t, "GLM-5.4", model)

	condensed, err := zcode.CondenseTranscript(raw)
	require.NoError(t, err)
	require.Len(t, condensed, 6) // u1, tool1, tool2, a1 text, u2, tool3

	// 7. ReadSession -> WriteSession restores cleanly into a brand-new SQLite database.
	sess, err := ag.ReadSession(&agent.HookInput{
		SessionID:  "sess_test_1",
		SessionRef: transcriptPath,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"hello.txt", "main.go", "second.go"}, sess.ModifiedFiles)

	restoredDB := filepath.Join(dbDir, "restored.sqlite")
	t.Setenv("ENTIRE_TEST_ZCODE_SESSION_DB", restoredDB)
	sess.RepoPath = repoDir
	require.NoError(t, ag.WriteSession(ctx, sess))

	// Re-export from the restored SQLite DB and verify prompts, files, and tokens match!
	require.NoError(t, os.Remove(transcriptPath))
	reExportedPath, err := ag.FetchTranscript(ctx, "sess_test_1")
	require.NoError(t, err)
	reExportedPrompts, err := ag.ExtractPrompts(reExportedPath, 0)
	require.NoError(t, err)
	require.Equal(t, allPrompts, reExportedPrompts)
}

func TestTranscriptRevertBoundary(t *testing.T) {
	t.Parallel()

	sample := strings.Join([]string{
		`{"type":"session","id":"sess_rev","revert":{"messageID":"msg_u2"}}`,
		`{"type":"message","id":"msg_u1","data":{"role":"user"},"parts":[{"id":"p1","message_id":"msg_u1","session_id":"sess_rev","time_created":1,"time_updated":1,"data":{"type":"text","text":"Keep me"}}]}`,
		`{"type":"message","id":"msg_u2","data":{"role":"user"},"parts":[{"id":"p2","message_id":"msg_u2","session_id":"sess_rev","time_created":2,"time_updated":2,"data":{"type":"text","text":"Reverted prompt"}}]}`,
	}, "\n") + "\n"

	ag := &zcode.ZCodeAgent{}
	prompts, err := ag.ExtractPromptsFromTranscript([]byte(sample), 0)
	require.NoError(t, err)
	require.Equal(t, []string{"Keep me"}, prompts)
}
