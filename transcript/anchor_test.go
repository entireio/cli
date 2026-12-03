package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

const (
	testAnchorTurn = "a1b2c3d4e5f6"
	// testAnchorText is the anchor FormatTurnAnchor writes for
	// claude-code:sess-1 and testAnchorTurn.
	testAnchorText = `<entire-anchor v="1" session="claude-code:sess-1" turn="a1b2c3d4e5f6"/>`
	// testPointerText stands in for the context text that follows the anchor
	// on the turn where it goes out.
	testPointerText = "Entire is enabled for this repo."
)

// testAnchorLine is the claude-code anchor line folding testAnchorText gives,
// for the entry att1.
func testAnchorLine(ts string) string {
	return linePrefix + `"type":"anchor","ts":` + ts + `,"id":"att1","content":[{"type":"anchor","session":"claude-code:sess-1","turn":"a1b2c3d4e5f6"}]}`
}

func TestFormatTurnAnchor_RoundTrips(t *testing.T) {
	t.Parallel()

	text, err := FormatTurnAnchor("claude-code", "sess-1", testAnchorTurn)
	if err != nil {
		t.Fatal(err)
	}
	if text != testAnchorText {
		t.Fatalf("FormatTurnAnchor = %s, want %s", text, testAnchorText)
	}
	got, ok := ParseTurnAnchor(text + "\n\n" + testPointerText)
	if !ok || got != (TurnAnchor{Session: "claude-code:sess-1", Turn: testAnchorTurn}) {
		t.Fatalf("ParseTurnAnchor = %+v, %v", got, ok)
	}
	if got, ok := ParseTurnAnchor(text + "\r\nrest"); !ok || got.Turn != testAnchorTurn {
		t.Fatalf("ParseTurnAnchor with CRLF = %+v, %v", got, ok)
	}
}

func TestFormatTurnAnchor_RefusesValuesThatNeedEscaping(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ agent, session, turn string }{
		{"", "s", "t"},
		{"claude:code", "s", "t"},
		{"pi", "", "t"},
		{"pi", `a"b`, "t"},
		{"pi", "a:b", "t"},
		{"pi", "a b", "t"},
		{"pi", "sessión", "t"},
		{"pi", "s", ""},
		{"pi", "s", "a/b"},
	} {
		if got, err := FormatTurnAnchor(tt.agent, tt.session, tt.turn); err == nil {
			t.Errorf("FormatTurnAnchor(%q, %q, %q) = %q, want an error", tt.agent, tt.session, tt.turn, got)
		}
	}
}

func TestParseTurnAnchor_OnlyAnExactFirstLine(t *testing.T) {
	t.Parallel()

	for name, text := range map[string]string{
		"empty":                 "",
		"anchor on second line": testPointerText + "\n" + testAnchorText,
		"leading space":         " " + testAnchorText,
		"trailing text":         testAnchorText + " and more",
		"other version":         strings.Replace(testAnchorText, `v="1"`, `v="2"`, 1),
		"session without agent": strings.Replace(testAnchorText, "claude-code:sess-1", "sess-1", 1),
		"attributes reordered":  `<entire-anchor v="1" turn="a1b2c3d4e5f6" session="claude-code:sess-1"/>`,
		"quote in a value":      strings.Replace(testAnchorText, "sess-1", `se"ss`, 1),
		"not closed":            strings.TrimSuffix(testAnchorText, "/>"),
	} {
		if got, ok := ParseTurnAnchor(text); ok {
			t.Errorf("%s: ParseTurnAnchor(%q) = %+v, want none", name, text, got)
		}
	}
}

func TestDecode_AnchorLine(t *testing.T) {
	t.Parallel()

	line := testAnchorLine(`"t0"`) + "\n"
	lines, err := Decode([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0].Type != TypeAnchor {
		t.Fatalf("Decode = %+v", lines)
	}
	got, ok := lines[0].Anchor()
	if !ok || got != (TurnAnchor{Session: "claude-code:sess-1", Turn: testAnchorTurn}) {
		t.Fatalf("Anchor() = %+v, %v", got, ok)
	}

	user, err := Decode([]byte(linePrefix + `"type":"user","content":[{"text":"hi"}]}` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := user[0].Anchor(); ok {
		t.Error("a user line has no anchor")
	}
}

// anchorRec is an anchor record keyed "x" for the entry att1.
func anchorRec(turn string) Record {
	return Record{Op: OpAnchor, ID: "x", SourceID: "att1", TS: rawMsg(`"t0"`), Anchor: &TurnAnchor{Session: "claude-code:sess-1", Turn: turn}}
}

func TestFold_Anchor(t *testing.T) {
	t.Parallel()

	got := foldLines(t,
		Record{Op: OpMessage, ID: "u", Role: TypeUser, TS: rawMsg(`"t0"`), Content: rawMsg(`[{"text":"hi"}]`)},
		anchorRec(testAnchorTurn),
		assistantRecord("a", "a", `[{"type":"text","text":"yo"}]`),
	)
	assertLines(t, got,
		linePrefix+`"type":"user","ts":"t0","content":[{"text":"hi"}]}`,
		testAnchorLine(`"t0"`),
		linePrefix+`"type":"assistant","ts":"t1","id":"a","content":[{"type":"text","text":"yo"}]}`,
	)
}

func TestFold_AnchorIgnoresAppendResultAndUsage(t *testing.T) {
	t.Parallel()

	got := foldLines(t,
		anchorRec(testAnchorTurn),
		Record{Op: OpAppend, ID: "x", TS: rawMsg(`"t9"`), Content: rawMsg(`[{"type":"text","text":"more"}]`)},
		Record{Op: OpResult, ID: "x", Result: &ToolResult{Output: "o", Status: ToolStatusSuccess}},
		Record{Op: OpUsage, ID: "x", InputTokens: 5, Usage: &CallUsage{OutputTokens: 2}},
	)
	assertLines(t, got, testAnchorLine(`"t0"`))
}

func TestFold_AnchorDropAndRestore(t *testing.T) {
	t.Parallel()

	f := NewFolder(testMeta)
	if _, err := f.Apply([]Record{anchorRec(testAnchorTurn), {Op: OpDrop, ID: "x"}}); err != nil {
		t.Fatal(err)
	}
	if out := f.Lines(); len(out) != 0 {
		t.Fatalf("dropped anchor still has a line: %s", out)
	}
	if _, err := f.Apply([]Record{anchorRec("ffffffffffff")}); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(testAnchorLine(`"t0"`), testAnchorTurn, "ffffffffffff", 1) + "\n"
	if out := string(f.Lines()); out != want {
		t.Fatalf("restored anchor:\n got %s\nwant %s", out, want)
	}
}

func TestFold_AnchorRecordNeedsAValidAnchor(t *testing.T) {
	t.Parallel()

	for name, r := range map[string]Record{
		"no anchor":            {Op: OpAnchor, ID: "x"},
		"no session":           {Op: OpAnchor, ID: "x", Anchor: &TurnAnchor{Turn: testAnchorTurn}},
		"no turn":              {Op: OpAnchor, ID: "x", Anchor: &TurnAnchor{Session: "pi:s"}},
		"session without name": {Op: OpAnchor, ID: "x", Anchor: &TurnAnchor{Session: "s", Turn: testAnchorTurn}},
		"quote in turn":        {Op: OpAnchor, ID: "x", Anchor: &TurnAnchor{Session: "pi:s", Turn: `a"b`}},
	} {
		if _, err := Fold([]Record{r}, testMeta); err == nil {
			t.Errorf("%s: Fold accepted %+v", name, r)
		}
	}
}

// An anchor record never turns a message into an anchor, whether the message
// came in an earlier batch or earlier in the same one. Restating an anchor is
// still fine.
func TestFold_AnchorCannotTakeOverAMessage(t *testing.T) {
	t.Parallel()

	user := Record{Op: OpMessage, ID: "x", Role: TypeUser, Content: rawMsg(`[{"text":"hi"}]`)}

	f := NewFolder(testMeta)
	if _, err := f.Apply([]Record{user}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Apply([]Record{anchorRec(testAnchorTurn)}); err == nil {
		t.Error("an anchor on an earlier batch's message was accepted")
	}
	if _, err := Fold([]Record{user, anchorRec(testAnchorTurn)}, testMeta); err == nil {
		t.Error("an anchor on a message from the same batch was accepted")
	}

	f = NewFolder(testMeta)
	if _, err := f.Apply([]Record{anchorRec(testAnchorTurn)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Apply([]Record{anchorRec("ffffffffffff")}); err != nil {
		t.Errorf("restating an anchor was refused: %v", err)
	}
}

// The anchor travels nested under "anchor", like result and usage. The live
// path stores records verbatim, so this shape is fixed once a CLI streams it.
func TestRecord_AnchorWireShape(t *testing.T) {
	t.Parallel()

	r := anchorRecord("k", "att1", rawMsg(`"t0"`), TurnAnchor{Session: "claude-code:sess-1", Turn: testAnchorTurn})
	got, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"op":"anchor","id":"k","sourceId":"att1","ts":"t0","anchor":{"session":"claude-code:sess-1","turn":"a1b2c3d4e5f6"}}`
	if string(got) != want {
		t.Fatalf("anchor record:\n got %s\nwant %s", got, want)
	}
	var back Record
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatal(err)
	}
	if back.Anchor == nil || *back.Anchor != *r.Anchor {
		t.Fatalf("anchor did not round-trip: %+v", back.Anchor)
	}
}

// Each value may be up to MaxTurnAnchorTokenLen characters, in the anchor
// FormatTurnAnchor writes and in the text ParseTurnAnchor reads.
func TestTurnAnchor_CapsEachValue(t *testing.T) {
	t.Parallel()

	atCap := strings.Repeat("a", MaxTurnAnchorTokenLen)
	over := atCap + "a"
	text, err := FormatTurnAnchor(atCap, atCap, atCap)
	if err != nil {
		t.Fatalf("values at the cap were refused: %v", err)
	}
	if got, ok := ParseTurnAnchor(text); !ok || got != (TurnAnchor{Session: atCap + ":" + atCap, Turn: atCap}) {
		t.Fatalf("values at the cap did not parse back: %+v, %v", got, ok)
	}

	for name, values := range map[string][3]string{
		"agent name": {over, "s", "t"},
		"session ID": {"pi", over, "t"},
		"turn ID":    {"pi", "s", over},
	} {
		if _, err := FormatTurnAnchor(values[0], values[1], values[2]); err == nil {
			t.Errorf("%s over the cap: FormatTurnAnchor accepted it", name)
		}
		text := fmt.Sprintf(`<entire-anchor v="1" session="%s:%s" turn="%s"/>`, values[0], values[1], values[2])
		if _, ok := ParseTurnAnchor(text); ok {
			t.Errorf("%s over the cap: ParseTurnAnchor accepted it", name)
		}
	}
}

// Codex reads every input_text part of a developer message, not only the
// first: another hook's context may come first.
func TestCodexTurnAnchor_ChecksEveryInputTextPart(t *testing.T) {
	t.Parallel()

	anchor := strings.Replace(testAnchorText, "claude-code", "codex", 1)
	payload, err := json.Marshal(map[string]any{
		"type": "message", "role": "developer", "id": "dev1",
		"content": []map[string]string{
			{"type": "input_text", "text": "context from another hook"},
			{"type": "input_text", "text": anchor + "\n\n" + testPointerText},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, id, ok := codexTurnAnchor(payload)
	if !ok || id != "dev1" || a != (TurnAnchor{Session: "codex:sess-1", Turn: testAnchorTurn}) {
		t.Fatalf("anchor in the second part: got %+v, %q, %v", a, id, ok)
	}
}

// withoutAnchorLines drops anchor lines from compact output.
func withoutAnchorLines(t *testing.T, out []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	for _, line := range bytes.SplitAfter(out, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var l struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &l); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		if l.Type != TypeAnchor {
			buf.Write(line)
		}
	}
	return buf.Bytes()
}

// claudeHookContext is a Claude Code hook_additional_context attachment line
// holding texts, one per hook.
func claudeHookContext(uuid string, texts ...string) string {
	content, err := json.Marshal(texts)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf(`{"type":"attachment","uuid":%q,"parentUuid":"u1","timestamp":"t0b","attachment":{"type":"hook_additional_context","content":%s,"hookName":"UserPromptSubmit","toolUseID":"hook-1","hookEvent":"UserPromptSubmit"}}`, uuid, content)
}

const (
	claudeTestUser      = `{"type":"user","uuid":"u1","timestamp":"t0","promptId":"p1","message":{"role":"user","content":"hi"}}`
	claudeTestAssistant = `{"type":"assistant","uuid":"a1","timestamp":"t1","message":{"id":"msg1","role":"assistant","model":"m","content":[{"type":"text","text":"yo"}],"usage":{"input_tokens":3,"output_tokens":2}}}`
)

func TestConvert_ClaudeCodeAnchor(t *testing.T) {
	t.Parallel()

	withAnchor := []byte(strings.Join([]string{claudeTestUser, claudeHookContext("att1", testAnchorText+"\n\n"+testPointerText), claudeTestAssistant}, "\n") + "\n")
	withoutAnchor := []byte(strings.Join([]string{claudeTestUser, claudeHookContext("att1", testPointerText), claudeTestAssistant}, "\n") + "\n")

	got, err := Convert(withAnchor, defaultOpts)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != 3 || lines[1] != testAnchorLine(`"t0b"`) {
		t.Fatalf("want the anchor line between the user and assistant lines, got:\n%s", got)
	}
	want, err := Convert(withoutAnchor, defaultOpts)
	if err != nil {
		t.Fatal(err)
	}
	if rest := withoutAnchorLines(t, got); !bytes.Equal(rest, want) {
		t.Fatalf("the anchor changed other lines:\n got:\n%s\nwant:\n%s", rest, want)
	}

	// Cursor shares the line format but gets no anchors.
	cursor := defaultOpts
	cursor.Agent = "cursor"
	if out, err := Convert(withAnchor, cursor); err != nil || bytes.Contains(out, []byte(`"type":"anchor"`)) {
		t.Fatalf("cursor output (%v):\n%s", err, out)
	}
}

func TestConvert_ClaudeCodeAnchorShapes(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		line string
		want bool
	}{
		// What the storage sanitizer leaves: the anchor alone.
		"sanitized":                  {claudeHookContext("att1", testAnchorText), true},
		"second hook's context":      {claudeHookContext("att1", "other hook", testAnchorText+"\n\n"+testPointerText), true},
		"string content":             {strings.Replace(claudeHookContext("att1", "x"), `["x"]`, fmt.Sprintf("%q", testAnchorText), 1), true},
		"anchor not on first line":   {claudeHookContext("att1", testPointerText+"\n"+testAnchorText), false},
		"other attachment type":      {strings.Replace(claudeHookContext("att1", testAnchorText), "hook_additional_context", "hook_system_message", 1), false},
		"anchor typed in the prompt": {`{"type":"user","uuid":"u2","timestamp":"t2","message":{"role":"user","content":` + fmt.Sprintf("%q", testAnchorText) + `}}`, false},
	} {
		input := []byte(claudeTestUser + "\n" + tt.line + "\n" + claudeTestAssistant + "\n")
		out, err := Convert(input, defaultOpts)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := bytes.Contains(out, []byte(`"type":"anchor"`)); got != tt.want {
			t.Errorf("%s: anchor line = %v, want %v\n%s", name, got, tt.want, out)
		}
	}
}

// insertAnchors puts a hook context attachment after random lines of input,
// with the anchor when anchored is true and the pointer text alone otherwise,
// so both results have the same line numbers.
func insertAnchors(rng *rand.Rand, input []byte, anchored bool) []byte {
	var out bytes.Buffer
	for i, line := range bytes.SplitAfter(input, []byte("\n")) {
		out.Write(line)
		if len(line) == 0 || line[len(line)-1] != '\n' || rng.IntN(3) != 0 {
			continue
		}
		text := testPointerText
		if anchored {
			text = testAnchorText + "\n\n" + testPointerText
		}
		out.WriteString(claudeHookContext(fmt.Sprintf("att%d", i), text) + "\n")
	}
	return out.Bytes()
}

// TestClaudeAdapter_AnchorsChangeNothingElse checks, on random transcripts,
// that anchors only add their own lines, and that the adapter's records fold
// to Convert's output however the input is chunked.
func TestClaudeAdapter_AnchorsChangeNothingElse(t *testing.T) {
	t.Parallel()

	for seed := range uint64(300) {
		preprocess, input := randomTranscript(rand.New(rand.NewPCG(seed, 7)))
		if preprocess != nil {
			continue // Droid: no anchors
		}
		withAnchors := insertAnchors(rand.New(rand.NewPCG(seed, 11)), input, true)
		withoutAnchors := insertAnchors(rand.New(rand.NewPCG(seed, 11)), input, false)

		got, err := Convert(withAnchors, defaultOpts)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		want, err := Convert(withoutAnchors, defaultOpts)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if rest := withoutAnchorLines(t, got); !bytes.Equal(rest, want) {
			t.Fatalf("seed %d: anchors changed other lines\ninput:\n%s\n got:\n%s\nwant:\n%s", seed, withAnchors, rest, want)
		}
		if n, inserted := bytes.Count(got, []byte(`[{"type":"anchor","session"`)), bytes.Count(withAnchors, []byte("entire-anchor")); n != inserted {
			t.Fatalf("seed %d: %d anchor lines for %d anchors", seed, n, inserted)
		}

		a := NewClaudeAdapter()
		var records []Record
		for _, chunk := range randomChunks(rand.New(rand.NewPCG(seed, 13)), withAnchors) {
			records = append(records, a.Feed(chunk)...)
		}
		records = append(records, a.Flush()...)
		if folded := foldRecords(t, records); !bytes.Equal(folded, got) {
			t.Fatalf("seed %d: chunked fold differs from Convert\n got:\n%s\nwant:\n%s", seed, folded, got)
		}
	}
}

// codexDeveloper is a Codex developer response_item carrying text.
func codexDeveloper(ts, id, text string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"developer","id":%q,"content":[{"type":"input_text","text":%q}]}}`, ts, id, text)
}

// withLineAfter inserts line after the first line of content containing marker.
func withLineAfter(t *testing.T, content, marker, line string) string {
	t.Helper()
	i := strings.Index(content, marker)
	if i < 0 {
		t.Fatalf("no %q in content", marker)
	}
	end := i + strings.IndexByte(content[i:], '\n') + 1
	return content[:end] + line + "\n" + content[end:]
}

const codexLinePrefix = `{"v":1,"agent":"codex","cli_version":"0.5.1",`

func TestConvert_CodexItemPathAnchor(t *testing.T) {
	t.Parallel()

	const ts = "2030-01-01T00:00:02.500Z"
	anchor := strings.Replace(testAnchorText, "claude-code", "codex", 1)
	withAnchor := withLineAfter(t, codexItemsRollout, `"UserMessage"`, codexDeveloper(ts, "dev1", anchor+"\n\n"+testPointerText))
	withoutAnchor := withLineAfter(t, codexItemsRollout, `"UserMessage"`, codexDeveloper(ts, "dev1", testPointerText))

	got, err := Convert([]byte(withAnchor), codexItemsOpts)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	wantAnchor := codexLinePrefix + `"type":"anchor","ts":"` + ts + `","id":"dev1","content":[{"type":"anchor","session":"codex:sess-1","turn":"a1b2c3d4e5f6"}]}`
	if len(lines) < 2 || lines[1] != wantAnchor {
		t.Fatalf("want the anchor line right after the user line, got:\n%s", got)
	}
	want, err := Convert([]byte(withoutAnchor), codexItemsOpts)
	if err != nil {
		t.Fatal(err)
	}
	if rest := withoutAnchorLines(t, got); !bytes.Equal(rest, want) {
		t.Fatalf("the anchor changed other lines:\n got:\n%s\nwant:\n%s", rest, want)
	}

	for _, size := range []int{0, 1, 7, 64} {
		if folded := foldCodex(t, feedCodexAdapter([]byte(withAnchor), size)); !bytes.Equal(folded, got) {
			t.Fatalf("chunks of %d: adapter fold differs from Convert\n got:\n%s\nwant:\n%s", size, folded, got)
		}
	}
	assertCodexItemsBoundary(t, []byte(withAnchor))
}

func TestConvert_CodexResponseItemPathAnchor(t *testing.T) {
	t.Parallel()

	anchor := strings.Replace(testAnchorText, "claude-code", "codex", 1)
	rollout := func(developer string) []byte {
		return []byte(strings.Join([]string{
			`{"timestamp":"t0","type":"session_meta","payload":{"id":"s1"}}`,
			`{"timestamp":"t0","type":"turn_context","payload":{"model":"m"}}`,
			`{"timestamp":"t1","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`,
			codexDeveloper("t2", "dev1", developer),
			`{"timestamp":"t3","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"yo"}]}}`,
			`{"timestamp":"t4","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10,"cached_input_tokens":0,"output_tokens":2,"reasoning_output_tokens":0}}}}`,
		}, "\n") + "\n")
	}

	got, err := Convert(rollout(anchor+"\n\n"+testPointerText), codexItemsOpts)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	wantAnchor := codexLinePrefix + `"type":"anchor","ts":"t2","id":"dev1","content":[{"type":"anchor","session":"codex:sess-1","turn":"a1b2c3d4e5f6"}]}`
	if len(lines) != 3 || lines[1] != wantAnchor {
		t.Fatalf("want user, anchor, assistant lines, got:\n%s", got)
	}
	want, err := Convert(rollout(testPointerText), codexItemsOpts)
	if err != nil {
		t.Fatal(err)
	}
	if rest := withoutAnchorLines(t, got); !bytes.Equal(rest, want) {
		t.Fatalf("the anchor changed other lines:\n got:\n%s\nwant:\n%s", rest, want)
	}
}

// piAnchor is Entire's entire-context custom_message for turn, starting with
// its anchor.
func piAnchor(id, p, turn string) string {
	text := strings.NewReplacer("claude-code", "pi", testAnchorTurn, turn).Replace(testAnchorText) + "\n\n" + testPointerText
	return fmt.Sprintf(`{"type":"custom_message","id":%q,"parentId":%s,"timestamp":"2026-01-01T00:00:01Z","customType":"entire-context","display":false,"content":%q}`, id, piPar(p), text)
}

func piAnchorLine(id, turn string) string {
	return `{"v":1,"agent":"pi","cli_version":"0.1","type":"anchor","ts":"2026-01-01T00:00:01Z","id":"` + id + `","content":[{"type":"anchor","session":"pi:sess-1","turn":"` + turn + `"}]}`
}

// requirePiAnchorFold feeds data to a new adapter (nil rng: one line at a
// time; else 1 to 40 bytes) and checks after every complete line that the
// fold equals Convert of the bytes so far and, without its anchor lines, the
// legacy compactor's output, which knows no anchors. It returns the final
// fold.
func requirePiAnchorFold(t *testing.T, data []byte, rng *rand.Rand) []byte {
	t.Helper()
	a := NewPiAdapter()
	f := NewFolder(piFoldOpts)
	for fed := 0; fed < len(data); {
		n := bytes.IndexByte(data[fed:], '\n') + 1
		if rng != nil {
			n = min(len(data)-fed, 1+rng.IntN(40))
		}
		if _, err := f.Apply(a.Feed(data[fed : fed+n])); err != nil {
			t.Fatalf("apply after byte %d: %v", fed+n, err)
		}
		fed += n
		if data[fed-1] != '\n' {
			continue
		}
		got := f.Lines()
		if conv, err := Convert(data[:fed], piFoldOpts); err != nil || !bytes.Equal(got, conv) {
			t.Fatalf("Convert after line %d (%v):\n got:\n%s\nwant:\n%s", a.Lines(), err, got, conv)
		}
		legacy, err := legacyCompactPi(data[:fed], piFoldOpts)
		if err != nil {
			t.Fatal(err)
		}
		if rest := withoutAnchorLines(t, got); !bytes.Equal(rest, legacy) {
			t.Fatalf("after line %d, anchors changed other lines:\n got:\n%s\nwant:\n%s", a.Lines(), rest, legacy)
		}
	}
	return f.Lines()
}

func TestPiAdapter_Anchors(t *testing.T) {
	t.Parallel()

	user := func(id string) string {
		return `{"v":1,"agent":"pi","cli_version":"0.1","type":"user","ts":"2026-01-01T00:00:01Z","content":[{"text":"` + id + `"}]}`
	}
	for _, tt := range []struct {
		name string
		data []byte
		want []string // the lines, assistant lines matched by prefix
	}{
		{
			name: "linear",
			data: piLines(piHdr, piUser("u1", "", "u1"), piAnchor("c1", "u1", "000000000001"), piAssistant("a1", "c1", "one")),
			want: []string{user("u1"), piAnchorLine("c1", "000000000001"), `{"v":1,"agent":"pi","cli_version":"0.1","type":"assistant"`},
		},
		{
			name: "no tree",
			data: piLines(piHdr, piUser("u1", "", "u1"), piAnchor("c1", "", "000000000001"), piAssistant("a1", "", "one")),
			want: []string{user("u1"), piAnchorLine("c1", "000000000001"), `{"v":1,"agent":"pi","cli_version":"0.1","type":"assistant"`},
		},
		{
			// The second turn's branch is left: its anchor goes with it.
			name: "branch switch",
			data: piLines(piHdr,
				piUser("u1", "", "u1"), piAnchor("c1", "u1", "000000000001"), piAssistant("a1", "c1", "one"),
				piUser("u2", "a1", "u2"), piAnchor("c2", "u2", "000000000002"), piAssistant("a2", "c2", "two"),
				piUser("u3", "a1", "u3"), piAnchor("c3", "u3", "000000000003"), piAssistant("a3", "c3", "three")),
			want: []string{
				user("u1"), piAnchorLine("c1", "000000000001"), `{"v":1,"agent":"pi","cli_version":"0.1","type":"assistant"`,
				user("u3"), piAnchorLine("c3", "000000000003"), `{"v":1,"agent":"pi","cli_version":"0.1","type":"assistant"`,
			},
		},
		{
			// An anchor with no message under it yet is not on the branch.
			name: "pending anchor",
			data: piLines(piHdr, piUser("u1", "", "u1"), piAnchor("c1", "u1", "000000000001")),
			want: []string{user("u1")},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := requirePiAnchorFold(t, tt.data, nil)
			for seed := range uint64(20) {
				if chunked := requirePiAnchorFold(t, tt.data, rand.New(rand.NewPCG(seed, 3))); !bytes.Equal(chunked, got) {
					t.Fatalf("seed %d: chunked fold differs:\n got:\n%s\nwant:\n%s", seed, chunked, got)
				}
			}
			lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
			if len(lines) != len(tt.want) {
				t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(tt.want), got)
			}
			for i, w := range tt.want {
				if !strings.HasPrefix(lines[i], w) {
					t.Errorf("line %d:\n got %s\nwant %s", i+1, lines[i], w)
				}
			}
		})
	}
}
