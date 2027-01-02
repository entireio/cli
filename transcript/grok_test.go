package transcript

import (
	"slices"
	"strings"
	"testing"
)

// The same session in both of Grok's files, cut from a Grok 1.0.60 run.
const (
	grokUpdatesJSONL = `{"timestamp":1798584367,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Create a.txt"},"_meta":{"modelId":"grok-4.7","promptIndex":0}}}}
{"timestamp":1798584368,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}}}
{"timestamp":1798584369,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"I'll "}}}}
{"timestamp":1798584369,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"create it."}}}}
{"timestamp":1798584370,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"c1","title":"search_replace","rawInput":{"file_path":"/r/a.txt"},"_meta":{"x.ai/tool":{"name":"search_replace","kind":"edit"}}}}}
{"timestamp":1798584370,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"hook_execution"}}}
{"timestamp":1798584371,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","content":[{"type":"diff","path":"/r/a.txt","oldText":"","newText":"hello"}],"rawOutput":{"type":"SearchReplace","EditsApplied":{"tool_output_for_prompt_concise":"created","absolute_path":"/r/a.txt"}}}}}
{"timestamp":1798584372,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done."}}}}
{"timestamp":1798584373,"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"turn_completed","stop_reason":"end_turn","usage":{"inputTokens":100,"outputTokens":20,"cachedReadTokens":60,"cacheCreationTokens":10,"reasoningTokens":5,"modelCalls":2}}}}
`
	grokHistoryJSONL = `{"type":"system","content":"You are Grok"}
{"type":"user","content":[{"type":"text","text":"<user_info>os</user_info>"}],"synthetic_reason":"user_info"}
{"type":"user","content":[{"type":"text","text":"<user_query>\nCreate a.txt\n</user_query>"}],"prompt_index":0}
{"type":"reasoning","encrypted_content":"x"}
{"type":"assistant","content":"I'll create it.","tool_calls":[{"id":"c1","name":"search_replace","arguments":"{\"file_path\":\"/r/a.txt\"}"}],"model_id":"grok-4.7"}
{"type":"tool_result","tool_call_id":"c1","content":"created"}
{"type":"assistant","content":"Done.","model_id":"grok-4.7"}
`
)

func TestConvert_Grok(t *testing.T) {
	t.Parallel()

	const line = `{"v":1,"agent":"grok","cli_version":"1.0"`
	const call = `"content":[{"type":"text","text":"I'll create it."},{"type":"tool_use","id":"c1","name":"search_replace","input":{"file_path":"/r/a.txt"},"result":{"output":"created","status":"success"}}]}`
	opts := Options{Agent: "grok", CLIVersion: "1.0"}
	for name, tt := range map[string]struct {
		in   string
		want []string
	}{
		"updates": {grokUpdatesJSONL, []string{
			line + `,"type":"user","ts":"2026-12-29T22:46:07Z","content":[{"text":"Create a.txt"}]}`,
			line + `,"type":"assistant","ts":"2026-12-29T22:46:09Z",` + call,
			line + `,"type":"assistant","ts":"2026-12-29T22:46:12Z","model":"grok-4.7","input_tokens":30,"output_tokens":20,"cache_read_tokens":60,"cache_write_tokens":10,"reasoning_tokens":5,"content":[{"type":"text","text":"Done."}]}`,
		}},
		"history": {grokHistoryJSONL, []string{
			line + `,"type":"user","content":[{"text":"Create a.txt"}]}`,
			line + `,"type":"assistant",` + call,
			line + `,"type":"assistant","content":[{"type":"text","text":"Done."}]}`,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := Convert([]byte(tt.in), opts)
			if err != nil {
				t.Fatal(err)
			}
			assertJSONLines(t, got, tt.want)
			if prompts := GrokPrompts([]byte(tt.in)); !slices.Equal(prompts, []string{"Create a.txt"}) {
				t.Errorf("prompts = %q", prompts)
			}

			// A slice that starts after the tool call keeps only what follows.
			from := opts
			from.StartLine = 5
			full, boundary, err := ConvertWithBoundary([]byte(tt.in), from)
			if err != nil {
				t.Fatal(err)
			}
			if string(full) != string(got) || boundary != 2 {
				t.Errorf("boundary = %d, want 2", boundary)
			}
		})
	}
}

// Without an agent name an updates.jsonl is recognized by its shape.
func TestDetectFormat_Grok(t *testing.T) {
	t.Parallel()
	if got := detectFormat([]byte(grokUpdatesJSONL), Options{}); got != FormatGrok {
		t.Errorf("updates.jsonl detected as %q", got)
	}
	claude := `{"type":"user","message":{"role":"user","content":"hi"}}`
	if got := detectFormat([]byte(claude), Options{Agent: "claude-code"}); got != FormatClaudeCode {
		t.Errorf("Claude Code detected as %q", got)
	}
}

// An image is not text, and a prompt never joins the message before it.
func TestGrokPrompts_ImageAndSeparatePrompts(t *testing.T) {
	t.Parallel()
	chunk := func(kind, content, meta string) string {
		return `{"params":{"update":{"sessionUpdate":"` + kind + `","content":` + content + `,"_meta":{` + meta + `}}}}` + "\n"
	}
	in := chunk("user_message_chunk", `{"type":"text","text":"first"}`, `"promptIndex":0`) +
		chunk("agent_message_chunk", `{"type":"text","text":"Done."}`, "") +
		chunk("user_message_chunk", `{"type":"image","data":"aGk=","mimeType":"image/png"}`, `"promptIndex":1`) +
		chunk("user_message_chunk", `{"type":"text","text":"what is "}`, `"promptIndex":1`) +
		chunk("user_message_chunk", `{"type":"text","text":"this"}`, `"promptIndex":1`) +
		chunk("user_message_chunk", `{"type":"text","text":"never mind"}`, `"promptIndex":2`)
	want := []string{"first", "what is this", "never mind"}
	if got := GrokPrompts([]byte(in)); !slices.Equal(got, want) {
		t.Errorf("prompts = %q, want %q", got, want)
	}
}

func TestConvert_GrokToolFailure(t *testing.T) {
	t.Parallel()
	in := `{"params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c1","title":"bash","rawInput":{"command":"false"}}}}
{"params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed","content":[{"type":"content","content":{"type":"text","text":"denied"}}]}}}`
	got, err := Convert([]byte(in), Options{Agent: "grok"})
	if err != nil || !strings.Contains(string(got), `"output":"denied","status":"error"`) {
		t.Errorf("got %s (err %v)", got, err)
	}
}

// Feeding a session as it grows gives the records Convert folds, however the
// bytes are split.
func TestGrokAdapter_MatchesConvert(t *testing.T) {
	t.Parallel()
	opts := Options{Agent: "grok", CLIVersion: "1.0"}
	want, err := Convert([]byte(grokUpdatesJSONL), opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{1, 7, 500, len(grokUpdatesJSONL)} {
		adapter := NewGrokAdapter()
		var records []Record
		for chunk := range slices.Chunk([]byte(grokUpdatesJSONL), size) {
			records = append(records, adapter.Feed(chunk)...)
		}
		got, err := Fold(records, opts)
		if err != nil || string(got) != string(want) {
			t.Errorf("chunks of %d: got %s (err %v), want %s", size, got, err, want)
		}
	}
}

// A last line without its newline is held until Flush, which reads it once.
func TestGrokAdapter_FlushReadsTrailingLine(t *testing.T) {
	t.Parallel()
	in := `{"params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hi"}}}}
{"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"bye"}}}}`
	opts := Options{Agent: "grok", CLIVersion: "1.0"}
	want, err := Convert([]byte(in), opts)
	if err != nil {
		t.Fatal(err)
	}
	adapter := NewGrokAdapter()
	records := adapter.Feed([]byte(in))
	if n := adapter.Lines(); n != 1 {
		t.Errorf("lines before Flush = %d, want 1", n)
	}
	records = append(records, adapter.Flush()...)
	got, err := Fold(records, opts)
	if err != nil || string(got) != string(want) {
		t.Errorf("got %s (err %v), want %s", got, err, want)
	}
	if again := adapter.Flush(); len(again) != 0 || adapter.Lines() != 2 {
		t.Errorf("second Flush = %v, lines = %d; want none and 2", again, adapter.Lines())
	}
}

// /rewind undoes a turn and every later one; the next prompt reuses its index.
func TestConvert_GrokRewind(t *testing.T) {
	t.Parallel()
	turn := func(index, prompt, answer string) string {
		return `{"params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"` + prompt + `"},"_meta":{"promptIndex":` + index + `}}}}
{"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + answer + `"}}}}
{"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":1}}}}
`
	}
	in := turn("0", "one", "ONE") + turn("1", "two", "TWO") + turn("2", "three", "THREE") +
		`{"params":{"update":{"sessionUpdate":"rewind_marker","target_prompt_index":1}}}` + "\n" +
		turn("1", "four", "FOUR")
	texts := func(opts Options) string {
		t.Helper()
		got, err := Convert([]byte(in), opts)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, text := range []string{"one", "ONE", "two", "TWO", "three", "THREE", "four", "FOUR"} {
			if strings.Contains(string(got), `"text":"`+text+`"`) {
				found = append(found, text)
			}
		}
		return strings.Join(found, " ")
	}
	if got := texts(Options{Agent: "grok"}); got != "one ONE four FOUR" {
		t.Errorf("whole session = %q", got)
	}
	// The slice starts inside the second turn, which the marker undoes.
	if got := texts(Options{Agent: "grok", StartLine: 4}); got != "four FOUR" {
		t.Errorf("slice = %q", got)
	}
}

// A checkpoint can start in the middle of a message, after a commit the model
// made itself. The tool calls after it are that checkpoint's work.
func TestConvert_GrokSliceInsideMessage(t *testing.T) {
	t.Parallel()
	call := func(id string) string {
		return `{"params":{"update":{"sessionUpdate":"tool_call","toolCallId":"` + id + `","title":"bash","rawInput":{}}}}` + "\n"
	}
	in := []byte(call("before") + call("after"))
	_, boundary, err := ConvertWithBoundary(in, Options{Agent: "grok", StartLine: 1})
	if err != nil || boundary != 0 {
		t.Errorf("boundary = %d (err %v), want 0: the message is still growing", boundary, err)
	}
}
