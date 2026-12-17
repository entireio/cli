package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func echoIntent(intent string) string {
	return `echo "Entire-Session-Intent: ` + intent + `"`
}

func jsonLine(t *testing.T, v map[string]any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

func userPromptLine(t *testing.T, prompt string) string {
	t.Helper()
	return jsonLine(t, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": prompt}})
}

func toolUseLine(t *testing.T, id, name string, input map[string]any) string {
	t.Helper()
	return jsonLine(t, map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{
		map[string]any{"type": "tool_use", "id": id, "name": name, "input": input},
	}}})
}

func bashLine(t *testing.T, id, command string) string {
	t.Helper()
	return toolUseLine(t, id, "Bash", map[string]any{"command": command})
}

func resultLine(t *testing.T, id, content string, isError bool) string {
	t.Helper()
	return jsonLine(t, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": id, "content": content, "is_error": isError},
	}}})
}

func okLine(t *testing.T, id string) string {
	t.Helper()
	return resultLine(t, id, "Entire-Session-Intent: done", false)
}

func transcriptOf(lines ...string) []byte {
	return []byte(strings.Join(lines, "\n") + "\n")
}

func TestTurnSessionIntent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		lines      func(t *testing.T) []string
		fromOffset int
		want       string
	}{
		{
			name: "successful echo in the turn",
			lines: func(t *testing.T) []string {
				return []string{userPromptLine(t, "go"), bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1")}
			},
			want: "ship it",
		},
		{
			name: "result with no is_error field",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), jsonLine(t, map[string]any{"type": "user", "message": map[string]any{
					"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "ok"}},
				}})}
			},
			want: "ship it",
		},
		{
			name: "last echo of the turn wins",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("first goal")), okLine(t, "t1"),
					bashLine(t, "t2", echoIntent("second goal")), okLine(t, "t2"),
				}
			},
			want: "second goal",
		},
		{
			name: "only lines after the offset count",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("old goal")), okLine(t, "t1"),
					userPromptLine(t, "next"), bashLine(t, "t2", "ls"), okLine(t, "t2"),
				}
			},
			fromOffset: 2,
		},
		{
			name: "echo before the offset, result after it",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("old goal")), okLine(t, "t1")}
			},
			fromOffset: 1,
		},
		{
			name: "offset past the end of the transcript",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1")}
			},
			fromOffset: 5,
		},
		{
			name: "last echo has no result while an earlier one succeeded",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("first goal")), okLine(t, "t1"),
					bashLine(t, "t2", echoIntent("second goal")),
				}
			},
		},
		{
			name: "last echo failed while an earlier one succeeded",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("first goal")), okLine(t, "t1"),
					bashLine(t, "t2", echoIntent("second goal")), resultLine(t, "t2", "Exit code 1", true),
				}
			},
		},
		{
			name: "declined echo",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")),
					resultLine(t, "t1", "The user doesn't want to proceed with this tool use. The tool use was rejected.", true)}
			},
		},
		{
			name: "result for another call",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t9")}
			},
		},
		{
			name: "result on a sidechain line",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), jsonLine(t, map[string]any{"type": "user", "isSidechain": true, "message": map[string]any{
					"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "ok"}},
				}})}
			},
		},
		{
			name: "non-Bash tool with a command field",
			lines: func(t *testing.T) []string {
				return []string{toolUseLine(t, "t1", "mcp__shell__run", map[string]any{"command": echoIntent("ship it")}), okLine(t, "t1")}
			},
		},
		{
			name: "sidechain echo",
			lines: func(t *testing.T) []string {
				return []string{jsonLine(t, map[string]any{"type": "assistant", "isSidechain": true, "message": map[string]any{"content": []any{
					map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": echoIntent("not mine")}},
				}}}), okLine(t, "t1")}
			},
		},
		{
			name: "tool_use-shaped content on a user line",
			lines: func(t *testing.T) []string {
				return []string{jsonLine(t, map[string]any{"type": "user", "message": map[string]any{"content": []any{
					map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": echoIntent("ship it")}},
				}}}), okLine(t, "t1")}
			},
		},
		{
			name: "chained echo",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")+" && git status"), okLine(t, "t1")}
			},
		},
		{
			name: "echo with an expansion",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", `echo "Entire-Session-Intent: ship $HOME"`), okLine(t, "t1")}
			},
		},
		{
			name: "a later echo the hook would not read leaves the earlier intent",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1"),
					bashLine(t, "t2", echoIntent("other")+"; ls"), okLine(t, "t2"),
				}
			},
			want: "ship it",
		},
		{
			name: "malformed lines are skipped",
			lines: func(t *testing.T) []string {
				return []string{`{"type":"assistant","message":` + echoIntent("x"), bashLine(t, "t1", echoIntent("ship it")), `{not json t1`, okLine(t, "t1")}
			},
			want: "ship it",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := (&ClaudeCodeAgent{}).TurnSessionIntent(transcriptOf(tc.lines(t)...), tc.fromOffset)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.want != "", ok)
		})
	}
}

// The offset counts lines as GetTranscriptPosition does, a final line with no
// newline included, so a turn's lines are exactly those written after it.
func TestTurnSessionIntent_OffsetMatchesTranscriptPosition(t *testing.T) {
	t.Parallel()
	before := bashLine(t, "t1", echoIntent("old goal")) + "\n" + okLine(t, "t1")
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(before), 0o600))
	ag := &ClaudeCodeAgent{}
	offset, err := ag.GetTranscriptPosition(path)
	require.NoError(t, err)

	data := []byte(before + "\n" + bashLine(t, "t2", echoIntent("new goal")) + "\n" + okLine(t, "t2"))
	got, ok := ag.TurnSessionIntent(data, offset)
	require.True(t, ok)
	require.Equal(t, "new goal", got)

	_, ok = ag.TurnSessionIntent([]byte(before), offset)
	require.False(t, ok, "nothing after the offset")
}
