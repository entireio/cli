package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/stretchr/testify/require"
)

const turnTestSessionID = "5f1c3c1e-0b7e-4b8e-9d0a-1f2e3d4c5b6a"

// turnTestStart is when the test turns start; lines are dated after it unless
// a case says otherwise.
var turnTestStart = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

func echoIntent(intent string) string {
	return `echo "Entire-Session-Intent: ` + intent + `"`
}

func jsonLine(t *testing.T, v map[string]any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

// claudeLine returns a main-session line of type typ, shaped as Claude Code
// writes it: session id, uuid and a millisecond timestamp. extra overrides or
// removes (nil) top-level fields.
func claudeLine(t *testing.T, typ, uuid string, content any, extra map[string]any) string {
	t.Helper()
	line := map[string]any{
		"type": typ, "uuid": uuid, "sessionId": turnTestSessionID, "isSidechain": false,
		"timestamp": turnTestStart.Add(time.Second).Format("2006-01-02T15:04:05.000Z07:00"),
		"message":   map[string]any{"role": typ, "content": content},
	}
	for k, v := range extra {
		if v == nil {
			delete(line, k)
		} else {
			line[k] = v
		}
	}
	return jsonLine(t, line)
}

func userPromptLine(t *testing.T, prompt string) string {
	t.Helper()
	return claudeLine(t, "user", "prompt-"+prompt, prompt, nil)
}

func toolUseLine(t *testing.T, id, name string, input map[string]any, extra map[string]any) string {
	t.Helper()
	return claudeLine(t, "assistant", "call-"+id, []any{
		map[string]any{"type": "tool_use", "id": id, "name": name, "input": input},
	}, extra)
}

func bashLine(t *testing.T, id, command string) string {
	t.Helper()
	return toolUseLine(t, id, "Bash", map[string]any{"command": command}, nil)
}

// bashLineWith is bashLine with top-level fields overridden or removed.
func bashLineWith(t *testing.T, id, command string, extra map[string]any) string {
	t.Helper()
	return toolUseLine(t, id, "Bash", map[string]any{"command": command}, extra)
}

// resultBlock is a tool_result block as Claude Code writes it for Bash.
func resultBlock(id string, content any, isError bool) map[string]any {
	return map[string]any{"type": "tool_result", "tool_use_id": id, "content": content, "is_error": isError}
}

func resultLineWith(t *testing.T, id string, block map[string]any, extra map[string]any) string {
	t.Helper()
	fields := map[string]any{"sourceToolAssistantUUID": "call-" + id}
	for k, v := range extra {
		fields[k] = v
	}
	return claudeLine(t, "user", "result-"+id, []any{block}, fields)
}

// okLine is the successful result of an echo of intent.
func okLine(t *testing.T, id, intent string) string {
	t.Helper()
	return resultLineWith(t, id, resultBlock(id, "Entire-Session-Intent: "+intent, false), nil)
}

func failedLine(t *testing.T, id, content string) string {
	t.Helper()
	return resultLineWith(t, id, resultBlock(id, content, true), nil)
}

func transcriptOf(lines ...string) []byte {
	return []byte(strings.Join(lines, "\n") + "\n")
}

func readTurn(data []byte, fromOffset int) (agent.StatedSessionIntent, bool) {
	return (&ClaudeCodeAgent{}).TurnSessionIntent(data, agent.TranscriptTurn{
		SessionID: turnTestSessionID, FromOffset: fromOffset, StartedAt: turnTestStart,
	})
}

// turnCase is a turn's transcript lines and the intent read from them, none
// when want is empty.
type turnCase struct {
	name       string
	lines      func(t *testing.T) []string
	fromOffset int
	want       string
}

func runTurnCases(t *testing.T, cases []turnCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := readTurn(transcriptOf(tc.lines(t)...), tc.fromOffset)
			require.Equal(t, tc.want, got.Text)
			require.Equal(t, tc.want != "", ok)
			if ok {
				require.Equal(t, turnTestStart.Add(time.Second), got.StatedAt, "the echo line's timestamp")
			}
		})
	}
}

// before dates a line an hour before the test turn starts.
var before = map[string]any{"timestamp": turnTestStart.Add(-time.Hour).Format("2006-01-02T15:04:05.000Z07:00")}

// The turn's last echo that proves it ran is read, as the hook would read it.
func TestTurnSessionIntent_Records(t *testing.T) {
	t.Parallel()
	runTurnCases(t, []turnCase{
		{
			name: "successful echo in the turn",
			lines: func(t *testing.T) []string {
				return []string{userPromptLine(t, "go"), bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1", "ship it")}
			},
			want: "ship it",
		},
		{
			name: "result content as text blocks",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), resultLineWith(t, "t1",
					resultBlock("t1", []any{map[string]any{"type": "text", "text": "Entire-Session-Intent: ship it\n"}}, false), nil)}
			},
			want: "ship it",
		},
		{
			name: "result shows the echoed line with its own whitespace",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship   it")), okLine(t, "t1", "ship   it")}
			},
			want: "ship it",
		},
		{
			name: "intent cut to the stored length",
			lines: func(t *testing.T) []string {
				long := strings.Repeat("a", 250)
				return []string{bashLine(t, "t1", echoIntent(long)), okLine(t, "t1", long)}
			},
			want: strings.Repeat("a", 200),
		},
		{
			name: "last echo of the turn wins",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("first goal")), okLine(t, "t1", "first goal"),
					bashLine(t, "t2", echoIntent("second goal")), okLine(t, "t2", "second goal"),
				}
			},
			want: "second goal",
		},
		{
			name: "a later echo the hook would not read leaves the earlier intent",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1", "ship it"),
					bashLine(t, "t2", echoIntent("other")+"; ls"), okLine(t, "t2", "other"),
				}
			},
			want: "ship it",
		},
		{
			name: "malformed lines are skipped",
			lines: func(t *testing.T) []string {
				return []string{`{"type":"assistant","message":` + echoIntent("x"), bashLine(t, "t1", echoIntent("ship it")), `{not json t1`, okLine(t, "t1", "ship it")}
			},
			want: "ship it",
		},
	})
}

// Only lines written after the turn started count: after its offset, and
// dated at or after its start.
func TestTurnSessionIntent_ReadsOnlyTheTurn(t *testing.T) {
	t.Parallel()
	runTurnCases(t, []turnCase{
		{
			name: "only lines after the offset count",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("old goal")), okLine(t, "t1", "old goal"),
					userPromptLine(t, "next"), bashLine(t, "t2", "ls"),
				}
			},
			fromOffset: 2,
		},
		{
			name: "echo before the offset, result after it",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("old goal")), okLine(t, "t1", "old goal")}
			},
			fromOffset: 1,
		},
		{
			name: "echo and result are the turn's only lines",
			lines: func(t *testing.T) []string {
				return []string{userPromptLine(t, "go"), userPromptLine(t, "again"), bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1", "ship it")}
			},
			fromOffset: 2,
			want:       "ship it",
		},
		{
			name: "offset exactly at the end of the transcript",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1", "ship it")}
			},
			fromOffset: 2,
		},
		{
			name: "offset past the end of the transcript",
			lines: func(t *testing.T) []string {
				return []string{userPromptLine(t, "a"), userPromptLine(t, "b"), bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1", "ship it")}
			},
			fromOffset: 5,
		},
		{
			name: "history copied into a transcript that did not exist at turn start",
			lines: func(t *testing.T) []string {
				return []string{bashLineWith(t, "t1", echoIntent("old goal"), before), resultLineWith(t, "t1",
					resultBlock("t1", "Entire-Session-Intent: old goal", false), before), userPromptLine(t, "next")}
			},
		},
		{
			name: "echo with no timestamp",
			lines: func(t *testing.T) []string {
				return []string{bashLineWith(t, "t1", echoIntent("ship it"), map[string]any{"timestamp": nil}), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "echo with an unreadable timestamp",
			lines: func(t *testing.T) []string {
				return []string{bashLineWith(t, "t1", echoIntent("ship it"), map[string]any{"timestamp": "yesterday"}), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "undated last echo after a dated one",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("first goal")), okLine(t, "t1", "first goal"),
					bashLineWith(t, "t2", echoIntent("second goal"), map[string]any{"timestamp": nil}), okLine(t, "t2", "second goal"),
				}
			},
		},
	})
}

// Only the session's own lines count, never a subagent's or another session's.
func TestTurnSessionIntent_ReadsOnlyTheSession(t *testing.T) {
	t.Parallel()
	runTurnCases(t, []turnCase{
		{
			name: "echo with no session id",
			lines: func(t *testing.T) []string {
				return []string{bashLineWith(t, "t1", echoIntent("ship it"), map[string]any{"sessionId": nil}), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "echo from another session",
			lines: func(t *testing.T) []string {
				return []string{bashLineWith(t, "t1", echoIntent("ship it"), map[string]any{"sessionId": "other-session"}), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "echo on an agent's line",
			lines: func(t *testing.T) []string {
				return []string{bashLineWith(t, "t1", echoIntent("ship it"), map[string]any{"agentId": "a1"}), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "sidechain echo",
			lines: func(t *testing.T) []string {
				return []string{bashLineWith(t, "t1", echoIntent("not mine"), map[string]any{"isSidechain": true}), okLine(t, "t1", "not mine")}
			},
		},
		{
			name: "result from another session",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), resultLineWith(t, "t1",
					resultBlock("t1", "Entire-Session-Intent: ship it", false), map[string]any{"sessionId": "other-session"})}
			},
		},
		{
			name: "result on an agent's line",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), resultLineWith(t, "t1",
					resultBlock("t1", "Entire-Session-Intent: ship it", false), map[string]any{"agentId": "a1"})}
			},
		},
		{
			name: "result on a sidechain line",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), resultLineWith(t, "t1",
					resultBlock("t1", "Entire-Session-Intent: ship it", false), map[string]any{"isSidechain": true})}
			},
		},
		{
			name: "tool_use-shaped content on a user line",
			lines: func(t *testing.T) []string {
				return []string{claudeLine(t, "user", "u1", []any{
					map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": echoIntent("ship it")}},
				}, nil), resultLineWith(t, "t1", resultBlock("t1", "Entire-Session-Intent: ship it", false),
					map[string]any{"sourceToolAssistantUUID": "u1"})}
			},
		},
	})
}

// The hook runs only after a call succeeds, so the last echo counts only when
// exactly one result, after it, shows it ran; never an earlier echo instead.
func TestTurnSessionIntent_NeedsProofTheEchoRan(t *testing.T) {
	t.Parallel()
	runTurnCases(t, []turnCase{
		{
			name: "last echo has no result while an earlier one succeeded",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("first goal")), okLine(t, "t1", "first goal"),
					bashLine(t, "t2", echoIntent("second goal")),
				}
			},
		},
		{
			name: "last echo failed while an earlier one succeeded",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("first goal")), okLine(t, "t1", "first goal"),
					bashLine(t, "t2", echoIntent("second goal")), failedLine(t, "t2", "Exit code 1"),
				}
			},
		},
		{
			name: "error result that shows the echoed line",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), failedLine(t, "t1", "Entire-Session-Intent: ship it\nExit code 1")}
			},
		},
		{
			name: "declined echo",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")),
					failedLine(t, "t1", "The user doesn't want to proceed with this tool use. The tool use was rejected.")}
			},
		},
		{
			name: "result with no is_error field",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), resultLineWith(t, "t1",
					map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "Entire-Session-Intent: ship it"}, nil)}
			},
		},
		{
			name: "result for another call",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t9", "ship it")}
			},
		},
		{
			name: "result before the call",
			lines: func(t *testing.T) []string {
				return []string{okLine(t, "t1", "ship it"), bashLine(t, "t1", echoIntent("ship it"))}
			},
		},
		{
			name: "two results for the call",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1", "ship it"), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "call id also used by another tool whose result succeeded",
			lines: func(t *testing.T) []string {
				return []string{
					bashLine(t, "t1", echoIntent("ship it")),
					toolUseLine(t, "t1", "Read", map[string]any{"file_path": "notes.md"}, nil),
					okLine(t, "t1", "ship it"),
				}
			},
		},
		{
			name: "result without the echoed line",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), resultLineWith(t, "t1", resultBlock("t1", "ok", false), nil)}
			},
		},
		{
			name: "result shows another intent",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), okLine(t, "t1", "ship something else")}
			},
		},
		{
			name: "result for another assistant line",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")), resultLineWith(t, "t1",
					resultBlock("t1", "Entire-Session-Intent: ship it", false), map[string]any{"sourceToolAssistantUUID": "call-t7"})}
			},
		},
	})
}

// Only a Bash call whose command the hook's parser reads states an intent.
func TestTurnSessionIntent_ReadsOnlyWhatTheHookReads(t *testing.T) {
	t.Parallel()
	runTurnCases(t, []turnCase{
		{
			name: "non-Bash tool with a command field",
			lines: func(t *testing.T) []string {
				return []string{toolUseLine(t, "t1", "mcp__shell__run", map[string]any{"command": echoIntent("ship it")}, nil), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "chained echo",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", echoIntent("ship it")+" && git status"), okLine(t, "t1", "ship it")}
			},
		},
		{
			name: "echo with an expansion",
			lines: func(t *testing.T) []string {
				return []string{bashLine(t, "t1", `echo "Entire-Session-Intent: ship $HOME"`), okLine(t, "t1", "ship /home/me")}
			},
		},
	})
}

// The offset counts lines as GetTranscriptPosition does, an unterminated last
// line included. Here that last line is an echo call whose result lands after
// the turn starts: counting one line too few would read the call as the
// turn's.
func TestTurnSessionIntent_OffsetMatchesTranscriptPosition(t *testing.T) {
	t.Parallel()
	oldCall := bashLine(t, "t1", echoIntent("old goal"))
	before := userPromptLine(t, "go") + "\n" + oldCall
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(before), 0o600))
	ag := &ClaudeCodeAgent{}
	offset, err := ag.GetTranscriptPosition(path)
	require.NoError(t, err)
	require.Equal(t, 2, offset)

	data := []byte(before + "\n" + okLine(t, "t1", "old goal") + "\n")
	_, ok := readTurn(data, offset)
	require.False(t, ok, "the call was written before the turn started")

	_, ok = readTurn(data, offset-1)
	require.True(t, ok, "precondition: one line fewer would read the old call")
}
