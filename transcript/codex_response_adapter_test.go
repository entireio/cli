package transcript

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"
)

func cxSpawn(ts, id string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call","name":"spawn_agent","namespace":"collaboration","arguments":"{\"task_name\":\"a\",\"message\":\"go\"}","call_id":%q}}`, ts, id)
}

func cxSpawnOutput(ts, id string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call_output","call_id":%q,"output":"{\"task_name\":\"/root/a\"}"}}`, ts, id)
}

func cxSubagentStarted(ts, id, thread string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"SubAgentActivity","id":%q,"kind":"started","agent_thread_id":%q,"agent_path":"/root/a"}}}`, ts, id, thread)
}

func cxCustomCall(ts, id string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":%q,"name":"apply_patch","input":"patch data"}}`, ts, id)
}

func cxCustomOutput(ts, id, out string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":%q,"output":{"type":"text","text":%q}}}`, ts, id, out)
}

const cxAnchorText = `<entire-anchor v="1" session="codex:sess-1" turn="turn1"/>`

// codexResponseCase is a response_item rollout and a check that it
// exercises what its name says, given Convert's output and the adapter's
// records.
type codexResponseCase struct {
	name    string
	content []byte
	check   func(t *testing.T, want []byte, records []Record)
}

func wantContains(subs ...string) func(*testing.T, []byte, []Record) {
	return func(t *testing.T, want []byte, _ []Record) {
		t.Helper()
		for _, s := range subs {
			if !bytes.Contains(want, []byte(s)) {
				t.Fatalf("Convert's output lacks %s:\n%s", s, want)
			}
		}
	}
}

func codexResponseCases(t *testing.T) []codexResponseCase {
	t.Helper()
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return b
	}
	anchor := codexDeveloper("ta", "dev-anchor", cxAnchorText)
	return []codexResponseCase{
		{
			name:    "codex_full fixture",
			content: read("testdata/codex_full.jsonl"),
			check:   wantContains(`"type":"tool_use"`, `"input_tokens"`),
		},
		{
			name:    "subagent child fixture",
			content: read("testdata/codex_subagent_child.jsonl"),
			check:   wantContains(`"text":"child done"`, `"input_tokens":10`),
		},
		{
			// Real order: outputs arrive before the snapshot that closes their
			// call, a model switch, and a reasoning-only call with usage.
			name: "tool outputs before and after snapshots",
			content: cxJoin(
				cxUser("t01", "go"), cxReasoning("t02"), cxTokens("t03", 100, 40, 10, 5),
				cxModel("gpt-a"), cxReasoning("t04"), cxMessage("t05", "on it"),
				cxCall("t06", "c1"), cxCall("t07", "c2"), cxOutput("t08", "c1", "out1"), cxOutput("t09", "c2", "out2"),
				cxTokens("t10", 300, 140, 50, 15), cxTokens("t11", 300, 140, 50, 15),
				cxModel("gpt-b"), cxCall("t12", "c3"), cxTokens("t13", 600, 340, 90, 15),
				cxOutput("t14", "c3", "late"), cxMessage("t15", "done"), cxTokens("t16", 700, 400, 120, 25)),
			check: wantContains(`"content":null`, `"model":"gpt-b"`, `"output":"late"`),
		},
		{
			name: "no snapshots at all",
			content: cxJoin(
				cxUser("t1", "go"), cxMessage("t2", "running"), cxCall("t3", "c1"), cxOutput("t4", "c1", "ok"),
				cxCustomCall("t5", "c2"), cxCustomOutput("t6", "c2", "patched"), cxMessage("t7", "done"),
				cxUser("t8", "again"), cxReasoning("t9"), cxMessage("t10", "sure")),
			check: func(t *testing.T, want []byte, _ []Record) {
				t.Helper()
				// Each tool output ends its call: three assistant lines in the
				// first turn.
				if n := bytes.Count(want, []byte(`"type":"assistant"`)); n != 4 {
					t.Fatalf("got %d assistant lines, want 4:\n%s", n, want)
				}
				wantContains(`"output":"patched"`)(t, want, nil)
			},
		},
		{
			// Before the snapshot, tool outputs closed calls; the snapshot
			// turns them into one call, so the later calls' keys are dropped.
			name: "a snapshot only after tool outputs closed calls",
			content: cxJoin(
				cxUser("t1", "go"), cxReasoning("t2"), cxCall("t3", "c1"), cxOutput("t4", "c1", "ok"),
				cxMessage("t5", "after"), cxCall("t6", "c2"), cxOutput("t7", "c2", "ok"),
				cxUser("t8", "more"), anchor, cxCall("t9", "c3"), cxOutput("t10", "c3", "ok"), cxMessage("t11", "tail"),
				cxTokens("t12", 10, 0, 4), cxMessage("t13", "next"), cxTokens("t14", 20, 0, 9)),
			check: func(t *testing.T, want []byte, records []Record) {
				t.Helper()
				drops := 0
				for _, r := range records {
					if r.Op == OpDrop {
						drops++
					}
				}
				if drops != 2 {
					t.Fatalf("got %d drop records, want 2 (the calls opened at lines 5 and 12)", drops)
				}
				// One call per turn before the snapshot.
				if n := bytes.Count(want, []byte(`"type":"assistant"`)); n != 3 {
					t.Fatalf("got %d assistant lines, want 3:\n%s", n, want)
				}
			},
		},
		{
			name: "a spawn's SubAgentActivity after its output, in the open call",
			content: cxJoin(
				cxUser("t1", "go"), cxTokens("t2", 5, 0, 1), cxSpawn("t3", "call_spawn"), cxSpawnOutput("t4", "call_spawn"),
				cxSubagentStarted("t5", "call_spawn", "th-open"), cxMessage("t6", "spawned"), cxTokens("t7", 10, 0, 4)),
			check: func(t *testing.T, want []byte, _ []Record) {
				t.Helper()
				wantContains(`"agent":{"id":"th-open"}`, `"text":"spawned"`)(t, want, nil)
			},
		},
		{
			name: "a spawn's SubAgentActivity after its call closed",
			content: cxJoin(
				cxUser("t1", "go"), cxTokens("t2", 5, 0, 1), cxSpawn("t3", "call_spawn"), cxSpawnOutput("t4", "call_spawn"),
				cxTokens("t5", 10, 0, 4), cxMessage("t6", "waiting"), cxTokens("t7", 20, 0, 6),
				cxSubagentStarted("t8", "call_spawn", "th-late"), cxTokens("t9", 30, 0, 8)),
			check: wantContains(`"agent":{"id":"th-late"}`),
		},
		{
			name: "a spawn's SubAgentActivity after its output, before any snapshot",
			content: cxJoin(
				cxUser("t1", "go"), cxSpawn("t2", "call_spawn"), cxSpawnOutput("t3", "call_spawn"),
				cxSubagentStarted("t4", "call_spawn", "th-pre"), cxCall("t5", "c1"), cxOutput("t6", "c1", "ok"),
				cxTokens("t7", 10, 0, 4)),
			check: wantContains(`"agent":{"id":"th-pre"}`),
		},
		{
			// The reasoning opens an empty call before the anchor; the text
			// fills that call, which keeps its place before the anchor.
			name: "an empty reasoning call, then an anchor, then text",
			content: cxJoin(
				cxUser("t1", "go"), cxReasoning("t2"), anchor, cxMessage("t3", "hello"), cxTokens("t4", 10, 0, 4)),
			check: func(t *testing.T, want []byte, _ []Record) {
				t.Helper()
				lines := nonEmptyLines(want)
				if len(lines) != 3 || !strings.Contains(lines[1], `"text":"hello"`) || !strings.Contains(lines[2], `"type":"anchor"`) {
					t.Fatalf("want user, assistant, anchor; got:\n%s", want)
				}
			},
		},
		{
			name: "text after tools in one call",
			content: cxJoin(
				cxUser("t1", "go"), cxMessage("t2", "a"), cxReasoning("t2r"), cxTokens("t3", 10, 0, 4),
				cxCall("t4", "c1"), cxOutput("t5", "c1", "ok"), cxMessage("t6", "b"), cxCall("t7", "c2"),
				cxMessage("t8", "c"), cxTokens("t9", 20, 0, 8)),
			check: wantContains(`{"text":"b\n\nc","type":"text"},{"id":"c1"`),
		},
		{
			// Text grows a call that has tools: in one chunk, the call's
			// later tool call, results, subagent thread and timestamp ride
			// in the one message that sends it whole when it closes.
			name: "text grows a call around its tools, outputs and a spawn",
			content: cxJoin(
				cxUser("t1", "go"), cxTokens("t2", 5, 0, 1), cxMessage("t3", "a"), cxSpawn("t4", "call_spawn"),
				cxMessage("t5", "b"), cxCall("t6", "c1"), cxSpawnOutput("t7", "call_spawn"),
				cxSubagentStarted("t8", "call_spawn", "th-1"), cxReasoning("t9"), cxOutput("t10", "c1", "ok"),
				cxMessage("t11", "c"), cxTokens("t12", 10, 0, 4),
				cxUser("t13", "next"), cxMessage("t14", "x"), cxMessage("t15", "y")),
			check: func(t *testing.T, want []byte, records []Record) {
				t.Helper()
				wantContains(`"text":"a\n\nb\n\nc"`, `"agent":{"id":"th-1"}`, `"output":"ok"`, `"text":"x\n\ny"`)(t, want, nil)
				var ops []Op
				for _, r := range records {
					if r.ID == "codex-call:line-3" {
						ops = append(ops, r.Op)
					}
				}
				if !slices.Equal(ops, []Op{OpMessage, OpAppend, OpMessage}) {
					t.Fatalf("the grown call's records are %v, want it opened, its spawn appended, then sent whole once", ops)
				}
			},
		},
		{
			// Before the first snapshot the output ends the first call, so
			// every prefix up to it has two grown calls; the snapshot then
			// merges them, sent whole at the end of the chunk.
			name: "text grows calls before the first snapshot",
			content: cxJoin(
				cxUser("t1", "go"), cxMessage("t2", "a"), cxMessage("t3", "b"), cxCall("t4", "c1"),
				cxMessage("t5", "c"), cxOutput("t6", "c1", "ok"), cxMessage("t7", "d"), cxMessage("t8", "e"),
				cxTokens("t9", 10, 0, 4), cxMessage("t10", "f"), cxMessage("t11", "g")),
			check: wantContains(`"text":"a\n\nb\n\nc\n\nd\n\ne"`, `"output":"ok"`, `"text":"f\n\ng"`),
		},
		{
			name: "a counter decrease",
			content: cxJoin(cxUser("t01", "go"), cxModel("gpt-a"),
				cxMessage("t02", "one"), cxTokens("t03", 10, 0, 4, 2),
				cxMessage("t04", "two"), cxTokens("t05", 2, 0, 1, 0),
				cxReasoning("t06"), cxTokens("t07", 30, 0, 10, 8),
				cxMessage("t08", "three"), cxTokens("t09", 40, 0, 12, 8)),
			check: wantContains(`"ts":"t05","content":[{"text":"two"`, `"ts":"t09","content":[{"text":"three"`),
		},
		{
			// A blank line, a line that isn't JSON, and a final line with no
			// newline (Flush reads it).
			name: "blank, malformed and unterminated lines",
			content: bytes.TrimSuffix(cxJoin(cxUser("t1", "go"), "", cxMessage("t2", "a"), "{not json",
				cxCall("t3", "c1"), "", cxOutput("t4", "c1", "ok"), cxTokens("t5", 10, 0, 4),
				cxMessage("t6", "end")), []byte("\n")),
			check: wantContains(`"output":"ok"`, `"text":"end"`),
		},
		{
			// Codex writes one started activity per spawn; with two, the
			// later one wins, at every prefix and StartLine.
			name: "conflicting started activities for one spawn",
			content: cxJoin(
				cxUser("t1", "go"), cxSpawn("t2", "call_spawn"), cxSubagentStarted("t3", "call_spawn", "th-first"),
				cxSpawnOutput("t4", "call_spawn"), cxTokens("t5", 10, 0, 4),
				cxUser("t6", "next"), cxSubagentStarted("t7", "call_spawn", "th-second"),
				cxMessage("t8", "done"), cxTokens("t9", 20, 0, 8)),
			check: wantContains(`"agent":{"id":"th-second"}`),
		},
		{
			name: "exec envelopes, repeated outputs and mismatched output kinds",
			content: cxJoin(cxUser("t1", "go"),
				cxOutput("t2", "c1", "before its call"),
				cxCall("t3", "c1"), cxOutput("t4", "c1", `{"output":"","metadata":{"exit_code":1}}`),
				cxCall("t5", "c2"), cxOutput("t6", "c2", "one"), cxOutput("t7", "c2", "two"),
				cxCall("t8", "c3"), cxCustomOutput("t9", "c3", "ignored"),
				cxTokens("t10", 10, 0, 4)),
			check: wantContains(`"exitCode":1`, `"output":"two"`),
		},
	}
}

// feedCodexResponse feeds content to a fresh adapter in chunks of size (the
// whole content when size is 0), then flushes, and returns every record.
func feedCodexResponse(content []byte, size int) []Record {
	a := NewCodexResponseRolloutAdapter()
	if size == 0 {
		size = max(len(content), 1)
	}
	var records []Record
	for rest := content; len(rest) > 0; {
		n := min(size, len(rest))
		records = append(records, a.Feed(rest[:n])...)
		rest = rest[n:]
	}
	return append(records, a.Flush()...)
}

func TestCodexResponseRolloutAdapterFoldEqualsConvert(t *testing.T) {
	t.Parallel()
	opts := agentOpts("codex")
	for _, tc := range codexResponseCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if hasCodexItems(tc.content) {
				t.Fatal("the rollout takes the item path")
			}
			want, err := Convert(tc.content, opts)
			if err != nil {
				t.Fatalf("Convert: %v", err)
			}
			tc.check(t, want, feedCodexResponse(tc.content, 0))
			for _, size := range []int{1, 7, 64, 0} {
				got, err := Fold(feedCodexResponse(tc.content, size), opts)
				if err != nil {
					t.Fatalf("chunks of %d: Fold: %v", size, err)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("chunks of %d: fold differs from Convert\n got %s\nwant %s", size, got, want)
				}
			}
		})
	}
}

// After every line, the records so far fold to what Convert makes of the
// rollout up to that line, and to what the old whole-file converter made of
// it (but for usage-only lines' content). Convert being the fold, the second
// comparison is the one that checks the adapter's behaviour.
func TestCodexResponseRolloutAdapterEveryPrefix(t *testing.T) {
	t.Parallel()
	opts := agentOpts("codex")
	for _, tc := range codexResponseCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := NewCodexResponseRolloutAdapter()
			f := NewFolder(opts)
			lines := strings.SplitAfter(string(tc.content), "\n")
			prefix := 0
			for i, line := range lines {
				if line == "" {
					continue
				}
				records := a.Feed([]byte(line))
				if !strings.HasSuffix(line, "\n") {
					records = append(records, a.Flush()...)
				}
				if _, err := f.Apply(records); err != nil {
					t.Fatalf("line %d: Apply: %v", i+1, err)
				}
				prefix += len(line)
				want, err := Convert(tc.content[:prefix], opts)
				if err != nil {
					t.Fatalf("line %d: Convert: %v", i+1, err)
				}
				got := f.Lines()
				if !bytes.Equal(got, want) {
					t.Fatalf("after line %d: fold differs from Convert\n got %s\nwant %s", i+1, got, want)
				}
				old, err := legacyCompactCodexResponse(tc.content[:prefix], opts)
				if err != nil {
					t.Fatalf("line %d: old converter: %v", i+1, err)
				}
				assertCodexOracleOutput(t, fmt.Sprintf("after line %d", i+1), got, old)
				if a.Lines() != i+1 {
					t.Fatalf("after line %d: Lines = %d", i+1, a.Lines())
				}
			}
		})
	}
}

// Convert's output, at every StartLine, is the old converter's, except that
// a usage-only call prints "content":null instead of "content":[].
func TestCodexResponseConvertUnchanged(t *testing.T) {
	t.Parallel()
	changed := 0
	for _, tc := range codexResponseCases(t) {
		n := bytes.Count(tc.content, []byte("\n"))
		for start := 0; start <= n+1; start++ {
			opts := agentOpts("codex")
			opts.StartLine = start
			old, err := legacyCompactCodexResponse(tc.content, opts)
			if err != nil {
				t.Fatalf("%s, StartLine %d: old: %v", tc.name, start, err)
			}
			got, err := Convert(tc.content, opts)
			if err != nil {
				t.Fatalf("%s, StartLine %d: Convert: %v", tc.name, start, err)
			}
			changed += assertCodexOracleOutput(t, fmt.Sprintf("%s, StartLine %d", tc.name, start), got, old)
			if start == 0 {
				continue
			}
			full, boundary, err := ConvertWithBoundary(tc.content, opts)
			if err != nil {
				t.Fatalf("%s, StartLine %d: ConvertWithBoundary: %v", tc.name, start, err)
			}
			if lines := codexSplitLines(full); boundary > len(lines) {
				t.Fatalf("%s, StartLine %d: boundary %d past %d lines", tc.name, start, boundary, len(lines))
			}
		}
	}
	if changed == 0 {
		t.Fatal("no fixture has a usage-only line: the one change is untested")
	}
}

// assertCodexOracleOutput checks that got is the old converter's output old
// but for usage-only lines, which print "content":null where old printed
// "content":[]. It returns how many lines differ that way.
func assertCodexOracleOutput(t *testing.T, label string, got, old []byte) int {
	t.Helper()
	const oldEnd, newEnd = `,"content":[]}` + "\n", `,"content":null}` + "\n"
	oldLines, gotLines := codexSplitLines(old), codexSplitLines(got)
	if len(oldLines) != len(gotLines) {
		t.Fatalf("%s: %d lines, want %d\n got %s\nwant %s", label, len(gotLines), len(oldLines), got, old)
	}
	changed := 0
	for i, o := range oldLines {
		g := gotLines[i]
		if bytes.Equal(g, o) {
			continue
		}
		usageOnly := bytes.Contains(o, []byte(`"type":"assistant"`)) && bytes.HasSuffix(o, []byte(oldEnd))
		if !usageOnly || !bytes.Equal(g, append(bytes.TrimSuffix(o, []byte(oldEnd)), newEnd...)) {
			t.Fatalf("%s, line %d:\n got %s\nwant %s", label, i+1, g, o)
		}
		changed++
	}
	return changed
}

// A rollout of 20k lines feeds in linear work when the first snapshot comes
// early, when it comes after 10k lines (the one rebuild), and when one call
// holds 10k tool calls, and the adapter keeps no lines once a snapshot has
// decided the mode.
func TestCodexResponseRolloutAdapterCost(t *testing.T) {
	t.Parallel()
	// build makes a rollout whose first snapshot comes at line
	// firstSnapshot, with one every third tool call from then on, or, for a
	// negative firstSnapshot, a snapshot at line 2 and then one open call of
	// 10k tool calls.
	build := func(firstSnapshot int) []byte {
		lines := []string{cxUser("t0", "go")}
		var total int64
		if firstSnapshot < 0 {
			lines = append(lines, cxTokens("t", 10, 0, 5))
		}
		for i := 0; len(lines) < 20000; i++ {
			id := fmt.Sprintf("c%d", i)
			lines = append(lines, cxCall("t", id), cxOutput("t", id, "ok"))
			if firstSnapshot >= 0 && len(lines) >= firstSnapshot && i%3 == 0 {
				total += 10
				lines = append(lines, cxTokens("t", total, 0, total/2))
			}
		}
		return cxJoin(lines...)
	}
	for _, first := range []int{2, 10000, -1} {
		content := build(first)
		a := NewCodexResponseRolloutAdapter()
		var records []Record
		for rest := content; len(rest) > 0; {
			n := min(4096, len(rest))
			records = append(records, a.Feed(rest[:n])...)
			rest = rest[n:]
		}
		// The work is linear: the records carry at most about the rollout's
		// own bytes (each block once, plus the one rebuild), where sending
		// the open call whole at every line would carry gigabytes.
		sent := 0
		for _, r := range records {
			sent += len(r.Content)
		}
		if sent > 2*len(content) {
			t.Errorf("first snapshot at %d: records carry %d content bytes for a %d-byte rollout", first, sent, len(content))
		}
		f := NewFolder(agentOpts("codex"))
		if _, err := f.Apply(records); err != nil {
			t.Fatalf("first snapshot at %d: Apply: %v", first, err)
		}
		if !a.snapshots || a.kept != nil {
			t.Errorf("first snapshot at %d: snapshots %v, %d kept lines after the snapshot", first, a.snapshots, len(a.kept))
		}
		if want, err := Convert(content, agentOpts("codex")); err != nil || !bytes.Equal(f.Lines(), want) {
			t.Errorf("first snapshot at %d: fold differs from Convert (err %v)", first, err)
		}
	}
}

// One call of 2,000 text items, alone or between tool calls, after a snapshot
// or replayed at the first one, takes linear work: fed whole, as Convert
// feeds it, the records carry each text once, where sending the call whole
// at every text item carries hundreds of times the rollout's bytes. Fed in
// chunks, as a live stream is, the call is sent whole at most once per chunk.
func TestCodexResponseRolloutAdapterTextCost(t *testing.T) {
	t.Parallel()
	const items = 2000
	text := strings.Repeat("model text ", 8)
	build := func(snapshotFirst, tools bool) []byte {
		lines := []string{cxUser("t0", "go")}
		if snapshotFirst {
			lines = append(lines, cxTokens("t", 10, 0, 5))
		}
		for i := range items {
			lines = append(lines, cxMessage("t", text))
			if tools {
				id := fmt.Sprintf("c%d", i)
				lines = append(lines, cxCall("t", id), cxOutput("t", id, "ok"))
			}
		}
		if !snapshotFirst {
			lines = append(lines, cxTokens("t", 10, 0, 5))
		}
		return cxJoin(lines...)
	}
	for _, tc := range []struct {
		name                 string
		snapshotFirst, tools bool
	}{
		{"texts after a snapshot", true, false},
		{"texts and tools after a snapshot", true, true},
		{"texts replayed at the first snapshot", false, false},
		{"texts and tools replayed at the first snapshot", false, true},
	} {
		content := build(tc.snapshotFirst, tc.tools)
		records := feedCodexResponse(content, 0)
		sent := 0
		for _, r := range records {
			sent += len(r.Content)
		}
		if sent > 2*len(content) {
			t.Errorf("%s: records carry %d content bytes for a %d-byte rollout", tc.name, sent, len(content))
		}
		want, err := Convert(content, agentOpts("codex"))
		if err != nil {
			t.Fatalf("%s: Convert: %v", tc.name, err)
		}
		if got, err := Fold(records, agentOpts("codex")); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: fold differs from Convert (err %v)", tc.name, err)
		}

		const chunk = 64 << 10
		feeds := (len(content) + chunk - 1) / chunk
		messages := map[string]int{}
		most := 0
		for _, r := range feedCodexResponse(content, chunk) {
			if r.Op == OpMessage && r.Role == TypeAssistant {
				messages[r.ID]++
				most = max(most, messages[r.ID])
			}
		}
		// A call is sent when it opens, whole once per chunk its text
		// grows in, and once more by the snapshot's regrouping.
		if most > feeds+2 {
			t.Errorf("%s: a call sent whole %d times over %d chunks", tc.name, most, feeds)
		}
	}
}

// Without a snapshot, the adapter keeps the lines it would replay; a chunk
// that ends mid-line yields nothing for that line until its newline.
func TestCodexResponseRolloutAdapterPartialLineAndFlush(t *testing.T) {
	t.Parallel()
	user := cxUser("t1", "go")
	a := NewCodexResponseRolloutAdapter()
	if recs := a.Feed([]byte(user[:10])); len(recs) != 0 {
		t.Fatalf("half a line gave %d records, want 0", len(recs))
	}
	if recs := a.Feed([]byte(user[10:])); len(recs) != 0 || a.Lines() != 0 {
		t.Fatalf("a line without its newline gave %d records, Lines %d; want 0, 0", len(recs), a.Lines())
	}
	recs := a.Flush()
	if len(recs) != 1 || recs[0].ID != "codex-user:line-1" || a.Lines() != 1 {
		t.Fatalf("Flush gave %+v, Lines %d; want the user record, 1", recs, a.Lines())
	}
	if again := a.Flush(); again != nil {
		t.Fatalf("second Flush gave %+v", again)
	}
	if len(a.kept) != 1 {
		t.Fatalf("kept %d lines before any snapshot, want 1", len(a.kept))
	}
}

// A started SubAgentActivity for a non-spawn call's ID adds nothing, read
// after its output or before it: only a spawn_agent call's result takes a
// thread, as on the item path. (The old converter added it to any call with
// that ID.)
func TestCodexResponseLateActivityOnlyForSpawn(t *testing.T) {
	t.Parallel()
	content := cxJoin(cxUser("t1", "go"), cxCall("t2", "c1"), cxOutput("t3", "c1", "ok"),
		cxSubagentStarted("t4", "c1", "th-x"), cxTokens("t5", 10, 0, 4))
	got, err := Convert(content, agentOpts("codex"))
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if bytes.Contains(got, []byte(`"agent":{`)) || !bytes.Contains(got, []byte(`"output":"ok"`)) {
		t.Fatalf("want c1's result without an agent:\n%s", got)
	}
	for name, content := range map[string][]byte{
		"before the output": cxJoin(cxUser("t1", "go"), cxCall("t2", "c1"), cxSubagentStarted("t3", "c1", "th-x"),
			cxOutput("t4", "c1", "ok"), cxTokens("t5", 10, 0, 4)),
		"after a snapshot": cxJoin(cxUser("t1", "go"), cxTokens("t2", 5, 0, 1), cxCall("t3", "c1"),
			cxOutput("t4", "c1", "ok"), cxSubagentStarted("t5", "c1", "th-x"), cxTokens("t6", 10, 0, 4)),
	} {
		got, err := Convert(content, agentOpts("codex"))
		if err != nil || bytes.Contains(got, []byte(`"agent":{`)) {
			t.Fatalf("an activity %s: err %v, want no agent:\n%s", name, err, got)
		}
		if folded, err := Fold(feedCodexResponse(content, 1), agentOpts("codex")); err != nil || !bytes.Equal(folded, got) {
			t.Fatalf("an activity %s: fold differs from Convert (err %v)", name, err)
		}
	}
}

// codexRandomRollout is a random response_item rollout from r: prompts,
// reasoning, text, tool and spawn calls (unique call IDs) and outputs, one
// started activity per spawn at a random later point, snapshots (repeated,
// growing or decreasing), model switches, anchors, blank and malformed
// lines, and sometimes a final line without a newline.
func codexRandomRollout(r *rand.Rand) []byte {
	var lines []string
	var total int64
	var calls, spawns, unstarted []string
	pick := func(l []string) string {
		if len(l) == 0 {
			return "none"
		}
		return l[r.Intn(len(l))]
	}
	n := 5 + r.Intn(30)
	for i := range n {
		ts := fmt.Sprintf("t%02d", i)
		if r.Intn(8) == 0 {
			ts = ""
		}
		id := fmt.Sprintf("c%d", i)
		switch r.Intn(17) {
		case 0:
			lines = append(lines, cxUser(ts, "u"))
		case 1:
			lines = append(lines, cxReasoning(ts))
		case 2, 3:
			lines = append(lines, cxMessage(ts, fmt.Sprintf("m%d", i)))
		case 4, 5:
			calls = append(calls, id)
			lines = append(lines, cxCall(ts, id))
		case 6, 7:
			lines = append(lines, cxOutput(ts, pick(calls), fmt.Sprintf("o%d", i)))
		case 8:
			if r.Intn(3) == 0 {
				calls = append(calls, id)
				lines = append(lines, cxCustomCall(ts, id))
			} else {
				lines = append(lines, cxCustomOutput(ts, pick(calls), "co"))
			}
		case 9:
			spawns = append(spawns, id)
			unstarted = append(unstarted, id)
			lines = append(lines, cxSpawn(ts, id))
		case 10:
			lines = append(lines, cxSpawnOutput(ts, pick(spawns)))
		case 11:
			if len(unstarted) > 0 {
				k := r.Intn(len(unstarted))
				s := unstarted[k]
				unstarted = append(unstarted[:k], unstarted[k+1:]...)
				lines = append(lines, cxSubagentStarted(ts, s, "th-"+s))
			}
		case 12, 13:
			switch r.Intn(6) {
			case 0: // repeated
			case 1:
				total -= 3 // a decrease
			default:
				total += int64(1 + r.Intn(20))
			}
			lines = append(lines, cxTokens(ts, total, total/3, total/2, total/4))
		case 14:
			lines = append(lines, cxModel(fmt.Sprintf("g%d", r.Intn(3))))
		case 15:
			lines = append(lines, codexDeveloper(ts, fmt.Sprintf("dev%d", i), cxAnchorText))
		case 16:
			lines = append(lines, []string{"", "{not json",
				`{"timestamp":"tx","type":"event_msg","payload":{"type":"token_count","info":null}}`}[r.Intn(3)])
		}
	}
	out := cxJoin(lines...)
	if r.Intn(4) == 0 {
		out = out[:len(out)-1]
	}
	return out
}

// Random rollouts, fixed seeds: at every line the live fold, and at every
// StartLine Convert, match the old converter (but for usage-only content).
func TestCodexResponseRandomAgainstOracle(t *testing.T) {
	t.Parallel()
	const seeds, groups = 500, 10
	for group := range int64(groups) {
		t.Run(fmt.Sprintf("group %d", group), func(t *testing.T) {
			t.Parallel()
			for seed := group; seed < seeds; seed += groups {
				checkCodexRandomSeed(t, seed)
			}
		})
	}
}

// checkCodexRandomSeed is TestCodexResponseRandomAgainstOracle for one seed.
func checkCodexRandomSeed(t *testing.T, seed int64) {
	t.Helper()
	opts := agentOpts("codex")
	content := codexRandomRollout(rand.New(rand.NewSource(seed)))
	if hasCodexItems(content) {
		t.Fatalf("seed %d: the rollout takes the item path", seed)
	}
	a := NewCodexResponseRolloutAdapter()
	f := NewFolder(opts)
	parts := strings.SplitAfter(string(content), "\n")
	prefix := 0
	for i, part := range parts {
		if part == "" {
			continue
		}
		records := a.Feed([]byte(part))
		if !strings.HasSuffix(part, "\n") {
			records = append(records, a.Flush()...)
		}
		if _, err := f.Apply(records); err != nil {
			t.Fatalf("seed %d, line %d: Apply: %v\n%s", seed, i+1, err, content)
		}
		prefix += len(part)
		old, err := legacyCompactCodexResponse(content[:prefix], opts)
		if err != nil {
			t.Fatalf("seed %d, line %d: old converter: %v", seed, i+1, err)
		}
		assertCodexOracleOutput(t, fmt.Sprintf("seed %d, after line %d", seed, i+1), f.Lines(), old)
	}
	for start := 1; start <= len(parts)+1; start++ {
		o := opts
		o.StartLine = start
		old, err := legacyCompactCodexResponse(content, o)
		if err != nil {
			t.Fatalf("seed %d, StartLine %d: old converter: %v", seed, start, err)
		}
		got, err := Convert(content, o)
		if err != nil {
			t.Fatalf("seed %d, StartLine %d: Convert: %v", seed, start, err)
		}
		assertCodexOracleOutput(t, fmt.Sprintf("seed %d, StartLine %d", seed, start), got, old)
	}
}
