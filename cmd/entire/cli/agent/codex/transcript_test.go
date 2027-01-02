package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"

	"github.com/stretchr/testify/require"
)

const sampleRollout = `{"timestamp":"2026-03-25T11:31:11.752Z","type":"session_meta","payload":{"id":"019d24c3","timestamp":"2026-03-25T11:31:10.922Z","cwd":"/tmp/repo","originator":"codex_exec","cli_version":"0.116.0","source":"exec"}}
{"timestamp":"2026-03-25T11:31:11.754Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}
{"timestamp":"2026-03-25T11:31:11.754Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Create a file called hello.txt"}]}}
{"timestamp":"2026-03-25T11:31:12.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5000,"cached_input_tokens":4000,"output_tokens":100,"reasoning_output_tokens":20,"total_tokens":5100}}}}
{"timestamp":"2026-03-25T11:31:13.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Creating the file now."}]}}
{"timestamp":"2026-03-25T11:31:14.000Z","type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"call_1","name":"apply_patch","input":"*** Begin Patch\n*** Add File: hello.txt\n+Hello World\n*** End Patch\n"}}
{"timestamp":"2026-03-25T11:31:14.500Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_1","output":{"type":"text","text":"Success. Updated: A hello.txt"}}}
{"timestamp":"2026-03-25T11:31:15.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10000,"cached_input_tokens":8000,"output_tokens":200,"reasoning_output_tokens":50,"total_tokens":10200}}}}
{"timestamp":"2026-03-25T11:31:16.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Now create docs/readme.md too"}]}}
{"timestamp":"2026-03-25T11:31:17.000Z","type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"call_2","name":"apply_patch","input":"*** Begin Patch\n*** Add File: docs/readme.md\n+# Readme\n*** Update File: hello.txt\n-Hello World\n+Hello World!\n*** End Patch\n"}}
{"timestamp":"2026-03-25T11:31:18.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15000,"cached_input_tokens":12000,"output_tokens":300,"reasoning_output_tokens":80,"total_tokens":15300}}}}
{"timestamp":"2026-03-25T11:31:19.000Z","type":"event_msg","payload":{"type":"task_complete"}}
`

func writeSampleRollout(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(sampleRollout), 0o600))
	return path
}

func TestClassifyRollout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		data      string
		want      rolloutClassification
		wantIssue rolloutClassificationIssue
	}{
		{
			name: "root thread source",
			data: `{"type":"session_meta","payload":{"thread_source":"user"}}` + "\n",
			want: rolloutRoot,
		},
		{
			name: "root legacy string source",
			data: `{"type":"session_meta","payload":{"source":"exec"}}` + "\n",
			want: rolloutRoot,
		},
		{
			name: "child thread source",
			data: `{"type":"session_meta","payload":{"thread_source":"subagent"}}` + "\n",
			want: rolloutChild,
		},
		{
			name: "child legacy structured source",
			data: `{"type":"session_meta","payload":{"source":{"subagent":{"thread_spawn":{"parent_thread_id":"root-thread"}}}}}` + "\n",
			want: rolloutChild,
		},
		{
			name:      "missing session metadata",
			data:      `{"type":"response_item","payload":{}}` + "\n",
			want:      rolloutUnknown,
			wantIssue: rolloutIssueMalformedMetadata,
		},
		{
			name:      "malformed JSON",
			data:      `{"type":"session_meta","payload":` + "\n",
			want:      rolloutUnknown,
			wantIssue: rolloutIssueMalformedMetadata,
		},
		{
			name:      "unrecognized source",
			data:      `{"type":"session_meta","payload":{"source":"other"}}` + "\n",
			want:      rolloutUnknown,
			wantIssue: rolloutIssueUnclassifiedSource,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o600))
			got := classifyRolloutDetailed(path, []string{filepath.Dir(path)})
			require.Equal(t, tt.want, got.Classification)
			require.Equal(t, tt.wantIssue, got.Issue)
		})
	}

	t.Run("missing path", func(t *testing.T) {
		t.Parallel()
		got := classifyRolloutDetailed(filepath.Join(t.TempDir(), "missing.jsonl"), nil)
		require.Equal(t, rolloutUnknown, got.Classification)
		require.Equal(t, rolloutIssueUnreadable, got.Issue)
	})
}

func TestGetTranscriptPosition(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}
	path := writeSampleRollout(t)

	pos, err := ag.GetTranscriptPosition(path)
	require.NoError(t, err)
	require.Equal(t, 12, pos)
}

func TestGetTranscriptPosition_EmptyPath(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}

	pos, err := ag.GetTranscriptPosition("")
	require.NoError(t, err)
	require.Equal(t, 0, pos)
}

func TestGetTranscriptPosition_NonexistentFile(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}

	pos, err := ag.GetTranscriptPosition("/nonexistent/file.jsonl")
	require.NoError(t, err)
	require.Equal(t, 0, pos)
}

func TestExtractModifiedFilesFromOffset(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}
	path := writeSampleRollout(t)

	// From beginning — should find all files
	files, pos, err := ag.ExtractModifiedFilesFromOffset(context.Background(), path, 0)
	require.NoError(t, err)
	require.Equal(t, 12, pos)
	require.ElementsMatch(t, []string{"hello.txt", "docs/readme.md"}, files)
}

func TestExtractModifiedFilesFromOffset_WithOffset(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}
	path := writeSampleRollout(t)

	// Skip first 7 lines (past the first apply_patch) — should only find second patch files
	files, pos, err := ag.ExtractModifiedFilesFromOffset(context.Background(), path, 7)
	require.NoError(t, err)
	require.Equal(t, 12, pos)
	require.ElementsMatch(t, []string{"docs/readme.md", "hello.txt"}, files)
}

func TestExtractModifiedFilesFromOffset_PastEnd(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}
	path := writeSampleRollout(t)

	files, pos, err := ag.ExtractModifiedFilesFromOffset(context.Background(), path, 100)
	require.NoError(t, err)
	require.Equal(t, 12, pos)
	require.Empty(t, files)
}

func TestCalculateTokenUsage(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}

	// From offset 0 (no baseline), should return full cumulative total
	usage, err := ag.CalculateTokenUsage([]byte(sampleRollout), 0)
	require.NoError(t, err)
	require.NotNil(t, usage)

	require.Equal(t, 3000, usage.InputTokens)
	require.Equal(t, 12000, usage.CacheReadTokens)
	require.Equal(t, 300, usage.OutputTokens)
	require.Equal(t, 3, usage.APICallCount)
	require.Equal(t, 15300, usage.InputTokens+usage.CacheReadTokens+usage.OutputTokens)
}

func TestCalculateTokenUsage_WithOffset(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}

	// Skip past first token_count (line 4) — baseline is {5000, 4000, 100}
	// Last after offset is {15000, 12000, 300} → delta = {10000, 8000, 200}
	usage, err := ag.CalculateTokenUsage([]byte(sampleRollout), 4)
	require.NoError(t, err)
	require.NotNil(t, usage)

	require.Equal(t, 2000, usage.InputTokens)     // (15000 - 5000) - (12000 - 4000)
	require.Equal(t, 8000, usage.CacheReadTokens) // 12000 - 4000
	require.Equal(t, 200, usage.OutputTokens)     // 300 - 100
	require.Equal(t, 2, usage.APICallCount)
	require.Equal(t, 10200, usage.InputTokens+usage.CacheReadTokens+usage.OutputTokens)
}

func TestCalculateTokenUsage_NoData(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}

	usage, err := ag.CalculateTokenUsage([]byte(`{"timestamp":"t","type":"session_meta","payload":{}}`), 0)
	require.NoError(t, err)
	require.Nil(t, usage)
}

func TestExtractPrompts(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}
	path := writeSampleRollout(t)

	prompts, err := ag.ExtractPrompts(path, 0)
	require.NoError(t, err)
	require.Equal(t, []string{
		"Create a file called hello.txt",
		"Now create docs/readme.md too",
	}, prompts)
}

func TestExtractPrompts_WithOffset(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}
	path := writeSampleRollout(t)

	// Skip past first user message (line 3)
	prompts, err := ag.ExtractPrompts(path, 8)
	require.NoError(t, err)
	require.Equal(t, []string{"Now create docs/readme.md too"}, prompts)
}

func TestExtractPrompts_NonexistentFile(t *testing.T) {
	t.Parallel()
	ag := &CodexAgent{}

	prompts, err := ag.ExtractPrompts("/nonexistent/file.jsonl", 0)
	require.NoError(t, err)
	require.Nil(t, prompts)
}

func TestExtractFilesFromApplyPatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "single add",
			input: "*** Begin Patch\n*** Add File: hello.txt\n+content\n*** End Patch",
			want:  []string{"hello.txt"},
		},
		{
			name:  "add and update",
			input: "*** Begin Patch\n*** Add File: a.txt\n+x\n*** Update File: b.txt\n-old\n+new\n*** End Patch",
			want:  []string{"a.txt", "b.txt"},
		},
		{
			name:  "delete",
			input: "*** Begin Patch\n*** Delete File: old.txt\n*** End Patch",
			want:  []string{"old.txt"},
		},
		{
			name:  "deduplicates",
			input: "*** Add File: a.txt\n*** Update File: a.txt",
			want:  []string{"a.txt"},
		},
		{
			name:  "no matches",
			input: "some random text",
			want:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractFilesFromApplyPatch(tt.input)
			if tt.want == nil {
				require.Nil(t, got)
			} else {
				require.Equal(t, tt.want, got)
			}
		})
	}
}

func TestClassifyRollout_Client(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		data       string
		want       rolloutClassification
		wantClient string
	}{
		{
			// T3 Code drives `codex app-server`, which records the app-server
			// client as originator and "vscode" as the source.
			name:       "T3 Code app-server rollout",
			data:       `{"type":"session_meta","payload":{"originator":"T3 Code","source":"vscode"}}` + "\n",
			want:       rolloutRoot,
			wantClient: agent.ClientT3Code,
		},
		{
			name: "Codex CLI originator",
			data: `{"type":"session_meta","payload":{"originator":"codex_cli_rs","thread_source":"user"}}` + "\n",
			want: rolloutRoot,
		},
		{
			name: "originator match is exact",
			data: `{"type":"session_meta","payload":{"originator":"t3 code","thread_source":"user"}}` + "\n",
			want: rolloutRoot,
		},
		{
			// A child rollout still reports its originator; the lifecycle
			// skips child rollouts before the client is used.
			name:       "child rollout",
			data:       `{"type":"session_meta","payload":{"originator":"T3 Code","thread_source":"subagent"}}` + "\n",
			want:       rolloutChild,
			wantClient: agent.ClientT3Code,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o600))
			got := classifyRolloutDetailed(path, []string{filepath.Dir(path)})
			require.Equal(t, tt.want, got.Classification)
			require.Equal(t, tt.wantClient, got.Client)
		})
	}
}

func TestClassifyApplyPatchPaths(t *testing.T) {
	t.Parallel()

	added, modified, deleted := classifyApplyPatchPaths(
		"*** Begin Patch\n*** Add File: a.txt\n+hi\n*** Update File: b.txt\n@@\n-old\n+new\n*** Delete File: c.txt\n*** End Patch\n",
	)
	require.Equal(t, []string{"a.txt"}, added)
	require.Equal(t, []string{"b.txt"}, modified)
	require.Equal(t, []string{"c.txt"}, deleted)
}

func TestClassifyApplyPatchPaths_AddWinsOverUpdate(t *testing.T) {
	t.Parallel()
	// If a path appears with both Add and Update verbs (envelopes shouldn't do
	// this, but we're defensive), the more specific intent — Add — wins so
	// callers route the file into NewFiles rather than ModifiedFiles.
	added, modified, deleted := classifyApplyPatchPaths(
		"*** Add File: a.txt\n*** Update File: a.txt\n",
	)
	require.Equal(t, []string{"a.txt"}, added)
	require.Empty(t, modified)
	require.Empty(t, deleted)
}

func TestClassifyApplyPatchPaths_Empty(t *testing.T) {
	t.Parallel()
	added, modified, deleted := classifyApplyPatchPaths("*** Begin Patch\n*** End Patch\n")
	require.Empty(t, added)
	require.Empty(t, modified)
	require.Empty(t, deleted)
}

func TestClassifyApplyPatchPaths_MoveTo(t *testing.T) {
	t.Parallel()
	// Codex apply_patch encodes renames as "*** Update File: <old>\n*** Move
	// to: <new>". Both paths must be tracked: the source is being deleted
	// (renamed away), the destination is being created.
	added, modified, deleted := classifyApplyPatchPaths(
		"*** Begin Patch\n" +
			"*** Update File: src/old.rs\n" +
			"*** Move to: src/new.rs\n" +
			"@@\n-old\n+new\n" +
			"*** End Patch\n",
	)
	require.Equal(t, []string{"src/new.rs"}, added)
	require.Empty(t, modified)
	require.Equal(t, []string{"src/old.rs"}, deleted)
}

func TestClassifyApplyPatchPaths_MoveToWithSiblingHunks(t *testing.T) {
	t.Parallel()
	// A patch can mix Move-to renames with regular Add/Delete entries — the
	// Move handler must scope to the most recent Update File, not collapse
	// unrelated entries.
	added, modified, deleted := classifyApplyPatchPaths(
		"*** Begin Patch\n" +
			"*** Delete File: gone.txt\n" +
			"*** Update File: a.rs\n" +
			"*** Move to: b.rs\n" +
			"@@\n-x\n+y\n" +
			"*** Add File: brand-new.go\n" +
			"+package main\n" +
			"*** End Patch\n",
	)
	require.Equal(t, []string{"b.rs", "brand-new.go"}, added)
	require.Empty(t, modified)
	require.Equal(t, []string{"a.rs", "gone.txt"}, deleted)
}

// TestClassifyApplyPatchPaths_MoveDoesNotOverwriteStickyAdd pins the
// sticky-verb invariant against the Move-to handler. A path already
// classified as Add must survive a later Update+Move-to that names it
// as the source. Codex itself doesn't emit envelopes shaped like this,
// but the invariant is documented and we don't want a quiet downgrade
// if the grammar ever loosens.
func TestClassifyApplyPatchPaths_MoveDoesNotOverwriteStickyAdd(t *testing.T) {
	t.Parallel()
	added, modified, deleted := classifyApplyPatchPaths(
		"*** Begin Patch\n" +
			"*** Add File: foo.txt\n" +
			"+content\n" +
			"*** Update File: foo.txt\n" +
			"*** Move to: bar.txt\n" +
			"@@\n-x\n+y\n" +
			"*** End Patch\n",
	)
	require.Equal(t, []string{"bar.txt", "foo.txt"}, added)
	require.Empty(t, modified)
	require.Empty(t, deleted)
}

func TestSplitJSONL(t *testing.T) {
	t.Parallel()

	input := "{\"a\":1}\n{\"b\":2}\n\n{\"c\":3}\n"
	lines := splitJSONL([]byte(input))
	require.Len(t, lines, 3)
	require.Contains(t, string(lines[0]), `"a"`)
	require.Contains(t, string(lines[2]), `"c"`)
}

func TestSanitizeRestoredTranscript_StripsEncryptedItems(t *testing.T) {
	t.Parallel()

	input := []byte(`{"timestamp":"2026-03-25T11:31:11.752Z","type":"session_meta","payload":{"id":"019d24c3","timestamp":"2026-03-25T11:31:10.922Z","cwd":"/tmp/repo","originator":"codex_exec","cli_version":"0.116.0","source":"exec"}}
{"timestamp":"2026-03-25T11:31:11.754Z","type":"response_item","payload":{"type":"reasoning","summary":[{"text":"brief"}],"encrypted_content":"REDACTED"}}
{"timestamp":"2026-03-25T11:31:11.755Z","type":"response_item","payload":{"type":"compaction","encrypted_content":"REDACTED"}}
{"timestamp":"2026-03-25T11:31:11.756Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}
`)

	got := string(SanitizePortableTranscript(input))
	require.Contains(t, got, `"type":"reasoning"`)
	require.NotContains(t, got, `"encrypted_content":"REDACTED"`)
	require.Contains(t, got, `"type":"message"`)

	// Top-level compaction items are stripped in place, NOT dropped: the item
	// survives without its payload so the stored transcript keeps the same line
	// numbering as the agent's rollout (CheckpointTranscriptStart is counted on the
	// rollout but applied to the stored copy).
	require.Contains(t, got, `"type":"compaction"`)
	require.Len(t,
		splitJSONL([]byte(got)), len(splitJSONL(input)),
		"sanitization must preserve the line count")
}

func TestSanitizePortableTranscript_PreservesLineNumbering(t *testing.T) {
	t.Parallel()

	// Every transform the sanitizer performs must leave line numbering intact, so an
	// offset counted on the raw rollout still indexes the stored copy correctly.
	input := []byte(`{"type":"session_meta","payload":{"id":"abc"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]}}
{"type":"response_item","payload":{"type":"reasoning","summary":[],"encrypted_content":"Y2lwaGVy"}}
{"type":"response_item","payload":{"type":"compaction","encrypted_content":"Y2lwaGVy"}}
{"type":"response_item","payload":{"type":"compaction_summary","encrypted_content":"Y2lwaGVy"}}
{"type":"compacted","payload":{"message":"","replacement_history":[{"type":"compaction","encrypted_content":"Y2lwaGVy"}]}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"two"}]}}
`)

	rawLines := splitJSONL(input)
	got := SanitizePortableTranscript(input)
	gotLines := splitJSONL(got)

	require.Len(t, gotLines, len(rawLines),
		"line count changed: offsets into the stored transcript would drift")
	require.NotContains(t, string(got), "Y2lwaGVy", "ciphertext survived")

	// Line-for-line, each stored line must still correspond to the same rollout line.
	for i := range rawLines {
		var rawLine, gotLine rolloutLine
		require.NoError(t, json.Unmarshal(rawLines[i], &rawLine))
		require.NoError(t, json.Unmarshal(gotLines[i], &gotLine))
		require.Equal(t, rawLine.Type, gotLine.Type, "line %d changed type", i)
	}
}

func TestSanitizeRestoredTranscript_StripsEncryptedItemsFromCompactedHistory(t *testing.T) {
	t.Parallel()

	input := []byte(`{"timestamp":"2026-03-25T11:31:11.752Z","type":"session_meta","payload":{"id":"019d24c3","timestamp":"2026-03-25T11:31:10.922Z","cwd":"/tmp/repo","originator":"codex_exec","cli_version":"0.116.0","source":"exec"}}
{"timestamp":"2026-03-25T11:31:11.754Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"reasoning","summary":[{"text":"brief"}],"encrypted_content":"REDACTED"},{"type":"compaction","encrypted_content":"REDACTED"},{"type":"compaction_summary","encrypted_content":"REDACTED"}]}}
`)

	got := string(SanitizePortableTranscript(input))
	require.Contains(t, got, `"type":"compacted"`)
	require.Contains(t, got, `"type":"reasoning"`)
	require.Contains(t, got, `"type":"message"`)
	require.NotContains(t, got, `"encrypted_content":"REDACTED"`)
	require.NotContains(t, got, `"type":"compaction"`)
	require.NotContains(t, got, `"type":"compaction_summary"`)
}

// TestSanitizePortableTranscript_StripsAgentMessageEncryptedContent covers the
// multi-agent rollout shape: an "agent_message" response item carries a
// plaintext input_text part plus an "encrypted_content" part holding Fernet
// ciphertext (gAAAA..., ~700-1000 chars) that only the originating session can
// decrypt. The ciphertext is not portable and the entropy layer would otherwise
// replace it with REDACTED; the readable part and the line itself must survive.
func TestSanitizePortableTranscript_StripsAgentMessageEncryptedContent(t *testing.T) {
	t.Parallel()

	const ciphertext = "gAAAAABqwRvDZmFrZS1jaXBoZXJ0ZXh0LWZvci10ZXN0cy1vbmx5"
	input := []byte(`{"type":"session_meta","payload":{"id":"abc"}}` + "\n" +
		`{"timestamp":"2026-10-01T10:00:00.000Z","type":"response_item","payload":{"type":"agent_message","id":"amsg_01","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"Message Type: NEW_TASK"},{"type":"encrypted_content","encrypted_content":"` + ciphertext + `"}]}}` + "\n" +
		`{"timestamp":"2026-10-01T10:00:01.000Z","type":"response_item","payload":{"type":"agent_message","id":"amsg_02","author":"/root/worker","recipient":"/root","content":[{"type":"input_text","text":"Message Type: FINAL_ANSWER"}]}}` + "\n")

	got := SanitizePortableTranscript(input)

	require.NotContains(t, string(got), ciphertext, "agent_message ciphertext survived sanitization")
	require.NotContains(t, string(got), "encrypted_content")
	require.Contains(t, string(got), `"text":"Message Type: NEW_TASK"`)
	require.Contains(t, string(got), `"text":"Message Type: FINAL_ANSWER"`)
	require.Contains(t, string(got), `"recipient":"/root/worker"`)
	require.Len(t, splitJSONL(got), len(splitJSONL(input)),
		"sanitization must preserve the line count")

	// A second pass must be a byte-for-byte no-op.
	require.Equal(t, string(got), string(SanitizePortableTranscript(got)))
}

// TestSanitizePortableTranscript_StripsAgentMessageEncryptedContentInCompactedHistory
// covers the same agent_message shape nested in a "compacted" line's
// replacement_history, which sanitizeHistoryItems handles separately.
func TestSanitizePortableTranscript_StripsAgentMessageEncryptedContentInCompactedHistory(t *testing.T) {
	t.Parallel()

	const ciphertext = "gAAAAABqwRn8bmVzdGVkLWNpcGhlcnRleHQtZm9yLXRlc3RzLW9ubHk"
	input := []byte(`{"type":"session_meta","payload":{"id":"abc"}}` + "\n" +
		`{"type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"agent_message","id":"amsg_01","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"Message Type: NEW_TASK"},{"type":"encrypted_content","encrypted_content":"` + ciphertext + `"}]}]}}` + "\n")

	got := SanitizePortableTranscript(input)

	require.NotContains(t, string(got), ciphertext, "nested agent_message ciphertext survived sanitization")
	require.NotContains(t, string(got), "encrypted_content")
	require.Contains(t, string(got), `"text":"Message Type: NEW_TASK"`)
	require.Contains(t, string(got), `"type":"agent_message"`)
	require.Len(t, splitJSONL(got), len(splitJSONL(input)),
		"sanitization must preserve the line count")
	require.Equal(t, string(got), string(SanitizePortableTranscript(got)))
}

// TestSanitizePortableTranscript_UnchangedInputReturnsSameBytes pins the fast path
// that makes the "call it from every storage path" contract affordable: a transcript
// with nothing to strip must come back as the identical backing array, not a
// reassembled copy.
func TestSanitizePortableTranscript_UnchangedInputReturnsSameBytes(t *testing.T) {
	t.Parallel()

	clean := []byte(`{"type":"session_meta","payload":{"id":"abc"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}` + "\n")

	got := SanitizePortableTranscript(clean)
	if !bytes.Equal(got, clean) {
		t.Fatalf("clean transcript was altered:\nwant %s\ngot  %s", clean, got)
	}
	if len(got) > 0 && &got[0] != &clean[0] {
		t.Error("clean transcript was copied; expected the original backing array (fast path missed)")
	}
}

// TestSanitizePortableTranscript_IdempotentBytes proves a second pass over an
// already-sanitized transcript is a no-op, which is what lets the Stop path,
// condensation, finalize, and the checkpoint store each call it unconditionally.
func TestSanitizePortableTranscript_IdempotentBytes(t *testing.T) {
	t.Parallel()

	input := []byte(`{"type":"session_meta","payload":{"id":"abc"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"reasoning","summary":[],"encrypted_content":"c2VjcmV0"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"compaction","encrypted_content":"c2VjcmV0"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}}` + "\n")

	once := SanitizePortableTranscript(input)
	if bytes.Contains(once, []byte("encrypted_content")) {
		t.Fatalf("first pass left encrypted_content: %s", once)
	}

	twice := SanitizePortableTranscript(once)
	if !bytes.Equal(once, twice) {
		t.Errorf("not byte-idempotent:\n once=%s\ntwice=%s", once, twice)
	}
}

// A Codex rollout carrying the instruction text Codex attaches to its model
// requests, in the four places it writes it.
const (
	codexBaseInstructions = "You are Codex. Internal: staging db is at 10.20.30.40"
	codexAgentsDump       = "# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nClient Acme Bank rollout notes\n</INSTRUCTIONS>"
	codexAgentsState      = "Client Acme Bank rollout notes"
	// Codex 0.132 and older repeat the developer's own AGENTS.md, then the
	// repository's after a separator, in every turn_context record.
	codexUserInstructions = "Alias prod-db to 10.9.8.7 for Globex\n\n--- project-doc ---\n\nRun the tests first."
	codexAppContext       = "<app-context>Codex desktop context</app-context>"
)

func codexRolloutWithInstructions(t *testing.T) []byte {
	t.Helper()
	enc := func(s string) string {
		b, err := json.Marshal(s)
		require.NoError(t, err)
		return string(b)
	}
	return []byte(strings.Join([]string{
		`{"timestamp":"t0","type":"session_meta","payload":{"id":"abc","cwd":"/repo","base_instructions":{"text":` + enc(codexBaseInstructions) + `}}}`,
		`{"timestamp":"t1","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":` + enc(codexBaseInstructions) + `}]}}`,
		`{"timestamp":"t2","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"<permissions instructions>sandbox</permissions instructions>"}]}}`,
		`{"timestamp":"t3","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":` + enc(codexAgentsDump) + `},{"type":"input_text","text":"<environment_context>cwd</environment_context>"}]}}`,
		`{"timestamp":"t4","type":"world_state","payload":{"state":{"agents_md":{"text":` + enc(codexAgentsState) + `,"path":"/repo/AGENTS.md"},"cwd":"/repo"}}}`,
		`{"timestamp":"t5","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"please update AGENTS.md with the new rule"}]}}`,
		`{"timestamp":"t6","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":` + enc(codexAgentsDump) + `}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"earlier prompt"}]}]}}`,
		`{"timestamp":"t7","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}}`,
		`{"timestamp":"t8","type":"turn_context","payload":{"cwd":"/repo","model":"gpt-5","user_instructions":` + enc(codexUserInstructions) + `,"developer_instructions":` + enc(codexAppContext) + `},"seq":7}`,
	}, "\n") + "\n")
}

func TestSanitizePortableTranscript_BlanksInjectedInstructionText(t *testing.T) {
	t.Parallel()

	got := string(SanitizePortableTranscript(codexRolloutWithInstructions(t)))

	require.NotContains(t, got, "10.20.30.40", "base instructions survived")
	require.NotContains(t, got, "Acme Bank", "AGENTS.md text survived")
	require.NotContains(t, got, "Globex", "turn_context user instructions survived")

	// The records stay, and so does everything that is not instruction text.
	require.Contains(t, got, `"base_instructions"`)
	require.Contains(t, got, `"agents_md"`)
	require.Contains(t, got, `"path":"/repo/AGENTS.md"`)
	require.Contains(t, got, "<permissions instructions>sandbox</permissions instructions>")
	require.Contains(t, got, "<environment_context>cwd</environment_context>")
	require.Contains(t, got, "please update AGENTS.md with the new rule", "a prompt that names AGENTS.md is the user's own text")
	require.Contains(t, got, "earlier prompt")
	require.Contains(t, got, `"text":"done"`)
	require.Contains(t, got, `"user_instructions":""`)
	require.Contains(t, got, codexAppContext, "Codex's built-in developer instructions are not the developer's text")
	require.Contains(t, got, `"seq":7`, "unknown top-level keys survive the rewrite")
}

func TestSanitizePortableTranscript_KeepsLineStructure(t *testing.T) {
	t.Parallel()

	rollout := codexRolloutWithInstructions(t)
	untouched := `{"timestamp":"t2","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"<permissions instructions>sandbox</permissions instructions>"}]}}`
	require.Contains(t, string(rollout), untouched)

	tests := map[string][]byte{
		"final newline":             rollout,
		"no final newline":          bytes.TrimSuffix(rollout, []byte("\n")),
		"blank lines":               bytes.Replace(rollout, []byte(untouched+"\n"), []byte(untouched+"\n\n   \n"), 1),
		"crlf on an untouched line": bytes.Replace(rollout, []byte(untouched+"\n"), []byte(untouched+"\r\n"), 1),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := SanitizePortableTranscript(input)

			require.NotEqual(t, string(input), string(got), "the fixture must be rewritten for this test to mean anything")
			require.Equal(t, bytes.Count(input, []byte("\n")), bytes.Count(got, []byte("\n")), "line count changed")
			require.Equal(t, bytes.HasSuffix(input, []byte("\n")), bytes.HasSuffix(got, []byte("\n")), "final newline changed")
			inLines := bytes.Split(input, []byte("\n"))
			gotLines := bytes.Split(got, []byte("\n"))
			for i := range inLines {
				if !bytes.Contains(inLines[i], []byte("base_instructions")) && !bytes.Contains(inLines[i], []byte("AGENTS.md")) &&
					!bytes.Contains(inLines[i], []byte("agents_md")) && !bytes.Contains(inLines[i], []byte("user_instructions")) &&
					!bytes.Contains(inLines[i], []byte(`"role":"developer","content":[{"type":"input_text","text":"You are Codex`)) {
					require.Equal(t, string(inLines[i]), string(gotLines[i]), "line %d holds no instruction text and must keep its bytes", i)
				}
			}
		})
	}
}

func TestSanitizePortableTranscript_InstructionBlankingPreservesLineNumbering(t *testing.T) {
	t.Parallel()

	input := codexRolloutWithInstructions(t)
	rawLines := splitJSONL(input)
	gotLines := splitJSONL(SanitizePortableTranscript(input))

	require.Len(t, gotLines, len(rawLines))
	for i := range rawLines {
		var rawLine, gotLine rolloutLine
		require.NoError(t, json.Unmarshal(rawLines[i], &rawLine))
		require.NoError(t, json.Unmarshal(gotLines[i], &gotLine))
		require.Equal(t, rawLine.Type, gotLine.Type, "line %d changed type", i)
	}
	for _, i := range []int{2, 5, 7} {
		require.Equal(t, string(rawLines[i]), string(gotLines[i]), "line %d holds no instruction text and must keep its bytes", i)
	}
}

func TestSanitizePortableTranscript_InstructionBlankingIsIdempotent(t *testing.T) {
	t.Parallel()

	once := SanitizePortableTranscript(codexRolloutWithInstructions(t))
	twice := SanitizePortableTranscript(once)

	require.Equal(t, string(once), string(twice))
}

func TestSanitizePortableTranscript_InstructionBlankingKeepsPromptsAndCompactOutput(t *testing.T) {
	t.Parallel()

	input := codexRolloutWithInstructions(t)
	sanitized := SanitizePortableTranscript(input)
	c := &CodexAgent{}

	dir := t.TempDir()
	rawPath := filepath.Join(dir, "raw.jsonl")
	gotPath := filepath.Join(dir, "sanitized.jsonl")
	require.NoError(t, os.WriteFile(rawPath, input, 0o600))
	require.NoError(t, os.WriteFile(gotPath, sanitized, 0o600))

	rawPrompts, err := c.ExtractPrompts(rawPath, 0)
	require.NoError(t, err)
	gotPrompts, err := c.ExtractPrompts(gotPath, 0)
	require.NoError(t, err)
	// The dump was never a prompt the user typed; every other entry stays.
	wantPrompts := slices.DeleteFunc(slices.Clone(rawPrompts), transcriptlib.IsInstructionFileDump)
	require.Equal(t, wantPrompts, gotPrompts)
	require.Contains(t, gotPrompts, "please update AGENTS.md with the new rule")

	opts := transcriptlib.Options{Agent: string(agent.AgentNameCodex), CLIVersion: "test"}
	rawCompact, err := transcriptlib.Convert(input, opts)
	require.NoError(t, err)
	gotCompact, err := transcriptlib.Convert(sanitized, opts)
	require.NoError(t, err)
	require.Equal(t, string(rawCompact), string(gotCompact))
}
