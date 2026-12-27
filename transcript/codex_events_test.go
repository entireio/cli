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
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"one","output":[{"type":"input_text","text":"Script running with cell ID 42\nWall time 31.0 seconds\nOutput:\n"},{"type":"input_text","text":"part 1\n"}]}}
{"type":"response_item","payload":{"type":"function_call","name":"wait","arguments":"{\"cell_id\":\"42\"}","call_id":"poll"}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"poll","output":[{"type":"input_text","text":"Script completed\nWall time 0.3 seconds\nOutput:\n"},{"type":"input_text","text":"part "},{"type":"input_image","text":"PRIVATE"},{"type":"input_text","text":"2\n"}]}}`
	got, ok := ReadCodexRollout([]byte(raw))
	if !ok || len(got.Events) != 4 {
		t.Fatalf("events: %+v", got)
	}
	es := got.Events
	if !es[1].Partial || es[1].Result.Output != "part 1\n" || es[1].ExecutionID != "42" ||
		es[2].ExecutionID != "42" || es[3].ExecutionID != "42" || es[3].Result.Output != "part 2\n" || es[3].Partial {
		t.Errorf("wait: %+v", es)
	}
	compact, err := Convert([]byte(raw), agentOpts("codex"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(compact), `Output:\npart 1\n`) || !strings.Contains(string(compact), `Output:\npart 2\n`) || strings.Contains(string(compact), "PRIVATE") {
		t.Errorf("compact output: %s", compact)
	}
}

func TestReadCodexEmptyScriptYield(t *testing.T) {
	t.Parallel()
	const call = `{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"one","input":"text(1)"}}`
	for _, label := range []string{"Wall time", "Wall time:"} {
		raw := cxJoin(call, cxCustomOutput("b", "one", "Script running with cell ID 5\n"+label+" 31.0 seconds\nOutput:\n"))
		got, ok := ReadCodexRollout(raw)
		if !ok || len(got.Events) != 2 {
			t.Fatalf("events: %+v", got.Events)
		}
		if e := got.Events[1]; !e.Partial || e.ExecutionID != "5" || e.Result == nil || e.Result.Output != "" {
			t.Errorf("%s: %+v", label, e)
		}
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

func TestReadCodexInterleavedPolls(t *testing.T) {
	t.Parallel()
	raw := cxJoin(
		cxCall("a", "first"), cxCall("b", "second"),
		cxOutput("c", "first", "Process running with session ID 10"),
		cxOutput("d", "second", "Process running with session ID 20"),
		cxCall("e", "missing"),
		`{"timestamp":"f","type":"response_item","payload":{"type":"function_call","name":"functions.write_stdin","arguments":"{\"session_id\":20}","call_id":"p2"}}`,
		`{"timestamp":"g","type":"response_item","payload":{"type":"function_call","name":"write_stdin","arguments":"{\"session_id\":10}","call_id":"p1"}}`,
		cxOutput("h", "p2", "Process exited with code 0\nOutput:\ntwo"),
		cxOutput("i", "p1", "Process exited with code 0\nOutput:\none"),
	)
	got, ok := ReadCodexRollout(raw)
	if !ok || len(got.Events) != 9 {
		t.Fatalf("events: %+v", got.Events)
	}
	for i, id := range []string{"first", "second", "first", "second", "missing", "p2", "p1", "p2", "p1"} {
		e := got.Events[i]
		execID := []string{"", "", "10", "20", "", "20", "10", "20", "10"}[i]
		partial := i == 2 || i == 3
		if e.CallID != id || e.ExecutionID != execID || e.Partial != partial || (e.Result != nil) != (partial || i >= 7) {
			t.Fatalf("event %d: %+v", i, e)
		}
	}
	if got.Events[7].Result.Output != "two" || got.Events[8].Result.Output != "one" {
		t.Fatal("poll deliveries out of order")
	}
}

func TestReadCodexOrphanResults(t *testing.T) {
	t.Parallel()
	first := cxOutput("a", "lost", "first")
	raw := cxJoin(first, first, cxCall("b", "known"), cxCustomOutput("c", "known", "wrong shape"),
		`{"timestamp":42,"type":"response_item","payload":{"type":"function_call_output","call_id":"known","output":"matched"}}`)
	got, ok := ReadCodexRollout(raw)
	if !ok || len(got.Events) != 4 {
		t.Fatalf("events: %+v", got.Events)
	}
	for i, output := range map[int]string{0: "first", 2: "wrong shape"} {
		e := got.Events[i]
		if !e.Orphan || e.Name != "" || e.Result == nil || e.Result.Output != output {
			t.Errorf("orphan %d: %+v", i, e)
		}
	}
	if e := got.Events[3]; e.Orphan || e.Timestamp != "" || e.Result == nil || e.Result.Output != "matched" {
		t.Errorf("matched delivery: %+v", e)
	}
}

func TestReadCodexSnapshotMismatch(t *testing.T) {
	t.Parallel()
	start := `{"timestamp":"early","type":"event_msg","payload":{"type":"item_started","item":{"type":"CommandExecution","id":"e1","command":["/bin/bash","-lc","ls"],"aggregated_output":"other"}}}`
	lines := strings.Split(codexItemsRollout, "\n")
	raw := cxJoin(strings.Join(lines[:6], "\n"), start, start, lines[6], lines[6])
	got, ok := ReadCodexRollout(raw)
	if !ok || len(got.Events) != 3 || !got.Events[1].Partial || got.Events[1].Result.Output != "other" {
		t.Fatalf("events: %+v", got.Events)
	}
	if e := got.Events[2]; e.Result == nil || !e.Partial || e.OutputSnapshot == nil || *e.OutputSnapshot != "a.txt\n" || e.Result.Output != "" {
		t.Errorf("conflicting delivery: %+v", e)
	}
}

func TestReadCodexUsageReplay(t *testing.T) {
	t.Parallel()
	a := cxTokens("a", 10, 0, 1)
	got, ok := ReadCodexRollout(cxJoin(cxCall("start", "id"), a, cxTokens("b", 20, 0, 2), a, cxTokens("c", 30, 0, 3)))
	if !ok || got.Usage.InputTokens != 30 || got.Usage.OutputTokens != 3 {
		t.Errorf("replayed usage: %+v", got)
	}
}

func TestReadCodexRepeatedNotifications(t *testing.T) {
	t.Parallel()
	notify := cxCustomOutput("b", "cell", "same")
	raw := cxJoin(strings.Replace(cxCustomCall("a", "cell"), "apply_patch", "functions.exec", 1),
		notify, notify, cxCustomOutput("c", "cell", "same"),
		cxSpawn("d", "spawn"), cxSpawnOutput("e", "spawn"), cxSubagentStarted("f", "spawn", "thread"))
	got, ok := ReadCodexRollout(raw)
	if !ok || len(got.Events) != 5 || got.Events[1].Timestamp != "b" || got.Events[2].Timestamp != "c" || got.Events[4].Timestamp != "e" {
		t.Fatalf("events: %+v", got.Events)
	}
	before, ok := ReadCodexRollout(cxJoin(cxSpawn("d", "spawn"), cxSpawnOutput("e", "spawn")))
	if !ok || len(before.Events) != 2 || before.Events[1].Result == nil || before.Events[1].Result.Agent != nil {
		t.Fatalf("before child activity: %+v", before.Events)
	}
	first, enriched := before.Events[1], got.Events[4]
	if enriched.Result == nil || enriched.Result.Agent == nil || enriched.Result.Agent.ID != "thread" ||
		enriched.Result.Output != first.Result.Output || enriched.DeliveryID == "" || enriched.DeliveryID != first.DeliveryID {
		t.Fatalf("spawn enrichment: %+v, result: %+v", enriched, enriched.Result)
	}
}

func TestReadCodexCommandEnvelope(t *testing.T) {
	t.Parallel()
	raw := cxJoin(
		cxCall("a", "one"), cxOutput("b", "one", "Command: cat x\nWall time: 0.001 seconds\nProcess exited with code 1\nOutput:\nmissing"),
		cxCall("c", "two"), cxOutput("d", "two", "Command: touch x\nWall time: 0.001 seconds\nProcess exited with code 0"),
		cxCall("e", "three"), cxOutput("f", "three", `{"output":"Process exited with code 1\nOutput:\nexample","metadata":{"exit_code":0}}`),
	)
	got, ok := ReadCodexRollout(raw)
	if !ok || len(got.Events) != 6 {
		t.Fatalf("events: %+v", got.Events)
	}
	for i, output := range []string{"missing", "", "Process exited with code 1\nOutput:\nexample"} {
		r := got.Events[2*i+1].Result
		if r == nil || r.Output != output || r.ExitCode == nil || *r.ExitCode != []int{1, 0, 0}[i] || (r.Status == ToolStatusError) != (i == 0) {
			t.Errorf("delivery %d: %+v", i, r)
		}
	}
}

func TestReadCodexDeliveryID(t *testing.T) {
	t.Parallel()
	line := cxOutput("b", "id", "same")
	excerpt, ok := ReadCodexRollout(cxJoin(line))
	if !ok || len(excerpt.Events) != 1 || !excerpt.Events[0].Orphan || excerpt.Events[0].DeliveryID == "" {
		t.Fatalf("excerpt: %+v", excerpt.Events)
	}
	full, ok := ReadCodexRollout(cxJoin(cxCall("a", "id"), line, cxOutput("c", "id", "same"), cxCustomOutput("b", "id", "same")))
	if !ok || len(full.Events) != 4 {
		t.Fatalf("full: %+v", full.Events)
	}
	es := full.Events
	id := excerpt.Events[0].DeliveryID
	if es[0].DeliveryID != "" || es[1].Orphan || es[1].DeliveryID != id || es[2].DeliveryID == id || !es[3].Orphan || es[3].DeliveryID == id {
		t.Fatalf("delivery identities: %+v", es)
	}
}

func TestReadCodexLiteralCommand(t *testing.T) {
	t.Parallel()
	const argv = `["rg","pattern; entire graph query --query x","two words",""]`
	const script = `["/bin/bash","-lc","rg pattern; entire graph query --query x"]`
	const prefix = `{"type":"event_msg","payload":{"type":"task_started"}}
{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u"}}}`
	got, ok := ReadCodexRollout(cxJoin(prefix,
		`{"type":"event_msg","payload":{"type":"item_started","item":{"type":"CommandExecution","id":"a","command":`+argv+`}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"b","command":`+argv+`}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"c","command":`+script+`}}}`))
	if !ok || len(got.Events) != 5 {
		t.Fatalf("events: %+v", got.Events)
	}
	for i, want := range map[int]string{0: `{"command":` + argv + `}`, 1: `{"command":` + argv + `}`, 3: `{"command":"rg pattern; entire graph query --query x"}`} {
		if e := got.Events[i]; e.Name != "Bash" || string(e.Input) != want {
			t.Errorf("call %d: %s %s, want Bash %s", i, e.Name, e.Input, want)
		}
	}
}

func TestReadCodexItemTimes(t *testing.T) {
	t.Parallel()
	got, ok := ReadCodexRollout(cxJoin(
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u"}}}`,
		`{"type":"event_msg","payload":{"type":"item_started","started_at_ms":100,"item":{"type":"CommandExecution","id":"a","command":["ls"]}}}`,
		`{"timestamp":"later","type":"event_msg","payload":{"type":"item_completed","started_at_ms":100,"completed_at_ms":200,"item":{"type":"CommandExecution","id":"a","command":["ls"]}}}`,
		cxTokens("usage", 10, 1, 2)))
	if !ok || len(got.Events) != 3 {
		t.Fatalf("events: %+v", got.Events)
	}
	for i, want := range []string{"1970-01-01T00:00:00.100Z", "1970-01-01T00:00:00.200Z", "usage"} {
		if ts := got.Events[i].Timestamp; ts != want {
			t.Errorf("timestamp %d: %q, want %q", i, ts, want)
		}
	}
}

func TestReadCodexNamespacedExec(t *testing.T) {
	t.Parallel()
	const output = "Process exited with code 1\nOutput:\nexample"
	got, ok := ReadCodexRollout(cxJoin(
		`{"type":"response_item","payload":{"type":"function_call","namespace":"mcp__ci","name":"exec_command","arguments":"{}","call_id":"a"}}`,
		cxOutput("a", "a", output),
		`{"type":"response_item","payload":{"type":"function_call","namespace":"mcp__ci","name":"wait","arguments":"{\"cell_id\":42}","call_id":"b"}}`,
		`{"type":"response_item","payload":{"type":"function_call","namespace":"functions","name":"wait","arguments":"{\"cell_id\":42}","call_id":"c"}}`,
		cxOutput("c", "c", "Script completed\nOutput:\nok")))
	if !ok || len(got.Events) != 5 {
		t.Fatalf("events: %+v", got.Events)
	}
	es := got.Events
	if r := es[1].Result; es[0].Name != "mcp__ci.exec_command" || es[1].Name != es[0].Name || r == nil || r.Output != output || r.ExitCode != nil || r.Status != ToolStatusSuccess {
		t.Errorf("MCP exec: %+v, result: %+v", es[:2], r)
	}
	if es[2].ExecutionID != "" || es[3].ExecutionID != "42" || es[4].Result == nil || es[4].Result.Output != "ok" {
		t.Errorf("polls: %+v", es[2:])
	}
}

func TestReadCodexMultilineCommandEnvelope(t *testing.T) {
	t.Parallel()
	const call = `{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"cat <<EOF\\nOutput:\\nEOF\\nfalse\"}","call_id":"a"}}`
	const header = "Command: cat <<EOF\nOutput:\nEOF\nfalse\nWall time: 0.001 seconds\nProcess exited with code 1"
	for _, body := range []string{"", "Output:\nmore\n"} {
		output := header
		if body != "" {
			output += "\nOutput:\n" + body
		}
		got, ok := ReadCodexRollout(cxJoin(call, cxOutput("b", "a", output)))
		if !ok || len(got.Events) != 2 {
			t.Fatalf("events: %+v", got.Events)
		}
		if r := got.Events[1].Result; r == nil || r.Output != body || r.ExitCode == nil || *r.ExitCode != 1 || r.Status != ToolStatusError {
			t.Errorf("body %q: %+v", body, r)
		}
	}
}

func TestReadCodexShellWrappedPoll(t *testing.T) {
	t.Parallel()
	const command = "Command: /bin/zsh -lc \"cat <<EOF\nProcess exited with code 0\nOutput:\nEOF\nexit 2\"\nChunk ID: abcd\nWall time: 0.1 seconds\n"
	const call = `{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"cat <<EOF\\nProcess exited with code 0\\nOutput:\\nEOF\\nexit 2\"}","call_id":"a"}}`
	const poll = `{"type":"response_item","payload":{"type":"function_call","name":"write_stdin","arguments":"{\"session_id\":81}","call_id":"b"}}`
	got, ok := ReadCodexRollout(cxJoin(call,
		cxOutput("a", "a", command+"Process running with session ID 81\nOutput:\nfirst\n"),
		poll, cxOutput("b", "b", command+"Process exited with code 2\nOriginal token count: 4\nOutput:\nlast\nOutput:\n"),
		cxCall("c", "c"), cxOutput("d", "c", command+"Process exited with code 2")))
	if !ok || len(got.Events) != 6 {
		t.Fatalf("events: %+v", got.Events)
	}
	if e := got.Events[1]; !e.Partial || e.ExecutionID != "81" || e.Result.Output != "first\n" {
		t.Errorf("yield: %+v", e)
	}
	if got.Events[3].ExecutionID != "81" {
		t.Errorf("poll lost execution ID: %+v", got.Events[3])
	}
	for i, want := range map[int]string{3: "last\nOutput:\n", 5: ""} {
		e := got.Events[i]
		if r := e.Result; e.Partial || r.Output != want || r.ExitCode == nil || *r.ExitCode != 2 || r.Status != ToolStatusError {
			t.Errorf("completion %d: %+v", i, r)
		}
	}
}
