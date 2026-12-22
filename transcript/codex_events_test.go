package transcript

import (
	"strings"
	"testing"
)

func TestReadCodexRolloutDelivery(t *testing.T) {
	t.Parallel()
	const raw = `{"type":"session_meta","payload":{"id":"s","cwd":"file:///work/one%20two"}}
{"timestamp":"a","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"ls\"}","call_id":"first"}}
{"timestamp":"b","type":"response_item","payload":{"type":"function_call_output","call_id":"first","output":"Chunk ID: f0\nWall time: 0.003 seconds\nProcess running with session ID 81\nOutput:\npart 1\n"}}
{"timestamp":"c","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"cat x\"}","call_id":"second"}}
{"timestamp":"d","type":"response_item","payload":{"type":"function_call_output","call_id":"second","output":"{\"output\":\"missing\",\"metadata\":{\"exit_code\":1}}"}}
{"timestamp":"d","type":"response_item","payload":{"type":"function_call_output","call_id":"second","output":"{\"output\":\"missing\",\"metadata\":{\"exit_code\":1}}"}}
{"timestamp":"e","type":"response_item","payload":{"type":"function_call","name":"write_stdin","arguments":"{\"session_id\":81,\"chars\":\"\"}","call_id":"poll"}}
{"timestamp":"f","type":"response_item","payload":{"type":"function_call_output","call_id":"poll","output":"Process exited with code 0\nOutput:\npart 2\n"}}
{"timestamp":"g","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":60,"output_tokens":10,"reasoning_output_tokens":4}}}}
{"timestamp":"h","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":60,"output_tokens":10,"reasoning_output_tokens":4}}}}`
	got, ok := ReadCodexRollout([]byte(raw))
	if !ok || got.SessionID != "s" || got.CWD != "/work/one two" || len(got.Events) != 7 {
		t.Fatalf("rollout: %+v", got)
	}
	es := got.Events
	for i, ts := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		if es[i].Timestamp != ts {
			t.Fatalf("delivery %d: %+v", i, es[i])
		}
	}
	if string(es[0].Input) != `{"cmd":"ls"}` || !es[1].Partial || es[1].ExecutionID != "81" || es[1].Result.Output != "part 1\n" {
		t.Errorf("first: %+v", es[:2])
	}
	if es[3].CallID != "second" || es[3].Result.Status != ToolStatusError || es[3].Result.Output != "missing" {
		t.Errorf("failure: %+v", es[3])
	}
	if es[4].ExecutionID != "81" || es[5].ExecutionID != "81" || es[5].Partial || es[5].Result.Output != "part 2\n" {
		t.Errorf("poll: %+v", es[4:6])
	}
	if es[6].Usage == nil || *es[6].Usage != got.Usage || got.Usage.InputTokens != 40 || got.Usage.OutputTokens != 10 || got.Usage.ReasoningTokens != 4 {
		t.Errorf("usage: %+v", got.Usage)
	}
}

func TestReadCodexRolloutItems(t *testing.T) {
	t.Parallel()
	start := `{"timestamp":"early","type":"event_msg","payload":{"type":"item_started","item":{"type":"CommandExecution","id":"e1","command":["/bin/bash","-lc","ls"]}}}`
	raw := strings.Replace(codexItemsRollout, `{"timestamp":"2030-01-01T00:00:03.000Z"`, start+"\n"+`{"timestamp":"2030-01-01T00:00:03.000Z"`, 1)
	got, ok := ReadCodexRollout([]byte(raw))
	if !ok || len(got.Events) != 4 || got.CWD != "/work" || got.SessionID != "s1" {
		t.Fatalf("rollout: %+v", got)
	}
	call, result := got.Events[0], got.Events[1]
	if call.Timestamp != "early" || call.Name != "Bash" || call.CallID != "e1" || string(call.Input) != `{"command":"ls"}` || result.Timestamp != "2030-01-01T00:00:04.000Z" || result.Result.Output != "a.txt\n" {
		t.Fatalf("command: %+v %+v", call, result)
	}
	if got.Usage.InputTokens != 90 || got.Usage.CacheReadTokens != 160 || got.Usage.OutputTokens != 15 || got.Events[3].Usage.OutputTokens != 5 {
		t.Fatalf("usage: %+v", got.Usage)
	}
}

func TestCodexToolMetadata(t *testing.T) {
	t.Parallel()
	if _, _, ok := CodexRolloutMetadata([]byte(`{"type":"assistant","message":{"role":"assistant"}}`)); ok {
		t.Fatal("accepted a Claude transcript")
	}
	if _, _, ok := CodexRolloutMetadata([]byte(`{"type":"response_item","payload":{}}`)); !ok {
		t.Fatal("rejected excerpt without session header")
	}
}

func TestReadCodexRolloutWrappedWait(t *testing.T) {
	t.Parallel()
	const raw = `{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"await tools.exec_command({cmd:'ls'})","call_id":"one"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"one","output":{"type":"text","text":"Script running with cell ID 42"}}}
{"type":"response_item","payload":{"type":"function_call","name":"wait","arguments":"{\"cell_id\":\"42\"}","call_id":"poll"}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"poll","output":"Script completed\nWall time: 1 seconds\nOutput:\ntext"}}`
	got, ok := ReadCodexRollout([]byte(raw))
	if !ok || len(got.Events) != 4 {
		t.Fatalf("events: %+v", got)
	}
	es := got.Events
	if !es[1].Partial || es[1].Result.Output != "" || es[1].ExecutionID != "42" || es[2].ExecutionID != "42" || es[3].Result.Output != "text" || es[3].Partial {
		t.Errorf("wait: %+v", es)
	}
}

func TestReadCodexItemPartialOutput(t *testing.T) {
	t.Parallel()
	start := `{"timestamp":"early","type":"event_msg","payload":{"type":"item_started","item":{"type":"CommandExecution","id":"e1","command":["/bin/bash","-lc","ls"],"aggregated_output":"a."}}}`
	raw := strings.Replace(codexItemsRollout, `{"timestamp":"2030-01-01T00:00:03.000Z"`, start+"\n"+`{"timestamp":"2030-01-01T00:00:03.000Z"`, 1)
	got, ok := ReadCodexRollout([]byte(raw))
	if !ok || len(got.Events) != 5 || !got.Events[1].Partial || got.Events[1].Result.Output != "a." || got.Events[2].Partial || got.Events[2].Result.Output != "txt\n" {
		t.Errorf("cumulative item output: %+v", got.Events)
	}
}
