package grok

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// realTranscript is a complete updates.jsonl from a real Grok 1.0.5 session
// (one turn, two model calls, one file write).
func realTranscript(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "updates.jsonl"))
	if err != nil {
		t.Fatalf("read transcript fixture: %v", err)
	}
	return data
}

// TestCalculateTokenUsage_DerivesFreshInput is the important one: Grok reports
// inputTokens cache-inclusive, so the fresh figure has to be derived. The
// expected values come from the same session's headless JSON summary, which
// reports the fresh input directly — so this cross-checks the derivation
// against Grok's own arithmetic rather than against itself.
func TestCalculateTokenUsage_DerivesFreshInput(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	usage, err := g.CalculateTokenUsage(realTranscript(t), 0)
	if err != nil {
		t.Fatalf("CalculateTokenUsage: %v", err)
	}
	if usage == nil {
		t.Fatal("usage is nil; the turn_completed line was not found")
	}

	// inputTokens 31658 - cachedReadTokens 15744 - cacheCreationTokens 0
	if got, want := usage.InputTokens, 15914; got != want {
		t.Errorf("InputTokens = %d, want %d (fresh input, cache excluded)", got, want)
	}
	if got, want := usage.CacheReadTokens, 15744; got != want {
		t.Errorf("CacheReadTokens = %d, want %d", got, want)
	}
	if got, want := usage.CacheCreationTokens, 0; got != want {
		t.Errorf("CacheCreationTokens = %d, want %d", got, want)
	}
	if got, want := usage.OutputTokens, 399; got != want {
		t.Errorf("OutputTokens = %d, want %d", got, want)
	}
	if got, want := usage.APICallCount, 2; got != want {
		t.Errorf("APICallCount = %d, want %d", got, want)
	}
}

// TestCalculateTokenUsage_NilWhenNoUsage distinguishes "no data" from "zero" —
// the framework treats a nil result as unknown and a zero-valued struct as a
// genuine zero.
func TestCalculateTokenUsage_NilWhenNoUsage(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	usage, err := g.CalculateTokenUsage([]byte(`{"params":{"update":{"sessionUpdate":"agent_message_chunk"}}}`), 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if usage != nil {
		t.Errorf("got %+v, want nil for a transcript with no usage data", usage)
	}
}

// TestCalculateTokenUsage_RespectsOffset covers the checkpoint-scoping
// contract: usage before the offset belongs to an earlier checkpoint.
func TestCalculateTokenUsage_RespectsOffset(t *testing.T) {
	t.Parallel()

	data := realTranscript(t)
	g := &GrokAgent{}

	lines, err := g.GetTranscriptPosition(filepath.Join("testdata", "updates.jsonl"))
	if err != nil {
		t.Fatalf("GetTranscriptPosition: %v", err)
	}
	usage, err := g.CalculateTokenUsage(data, lines)
	if err != nil {
		t.Fatalf("CalculateTokenUsage: %v", err)
	}
	if usage != nil {
		t.Errorf("got %+v, want nil when the offset is past every usage line", usage)
	}
}

// TestModifiedFiles_FromDiffBlocks pins file extraction to the diff content
// blocks, which carry the absolute path, rather than to locations[], which is
// relative and also present on read-only tools.
func TestModifiedFiles_FromDiffBlocks(t *testing.T) {
	t.Parallel()

	files, lines := modifiedFilesFrom(realTranscript(t), 0)
	if lines == 0 {
		t.Fatal("no lines counted")
	}
	if len(files) != 1 {
		t.Fatalf("files = %v, want exactly one", files)
	}
	if !filepath.IsAbs(files[0]) {
		t.Errorf("files[0] = %q, want an absolute path from the diff block", files[0])
	}
	if filepath.Base(files[0]) != "hello.txt" {
		t.Errorf("files[0] = %q, want basename hello.txt", files[0])
	}
}

func TestModifiedFiles_ByTool(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		update string
		want   []string
	}{
		"diff wins over the relative location": {
			`"status":"completed","kind":"edit","content":[{"type":"diff","path":"/abs/a.go"}],"locations":[{"path":"a.go"}]`, []string{"/abs/a.go"},
		},
		"delete has only a location": {`"status":"completed","kind":"delete","locations":[{"path":"/abs/a.go"}]`, []string{"/abs/a.go"}},
		"read":                       {`"status":"completed","kind":"read","locations":[{"path":"/abs/a.go"}]`, nil},
		"failed edit":                {`"status":"failed","kind":"edit","locations":[{"path":"/abs/a.go"}]`, nil},
		"edit still running":         {`"kind":"edit","locations":[{"path":"/abs/a.go"}]`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			line := `{"params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c1",` + tt.update + `}}}`
			if files, _ := modifiedFilesFrom([]byte(line), 0); !slices.Equal(files, tt.want) {
				t.Errorf("files = %v, want %v", files, tt.want)
			}
		})
	}
}

func TestModifiedFiles_History(t *testing.T) {
	t.Parallel()

	history := `{"type":"assistant","content":"","tool_calls":[{"id":"1","name":"read_file","arguments":"{\"file_path\":\"/r.go\"}"}]}
{"type":"assistant","content":"","tool_calls":[{"id":"2","name":"search_replace","arguments":"{\"file_path\":\"/w.go\",\"old_string\":\"\",\"new_string\":\"x\"}"}]}`
	if files, _ := modifiedFilesFrom([]byte(history), 0); !slices.Equal(files, []string{"/w.go"}) {
		t.Errorf("files = %v, want [/w.go]", files)
	}
}

func TestSanitizeStoredTranscript(t *testing.T) {
	t.Parallel()

	in := `{"type":"system","content":"SECRET system prompt"}
{"type":"user","content":[{"type":"text","text":"SECRET context"}],"synthetic_reason":"user_info"}
{"type":"user","content":"a <b>"}
{"type":"reasoning","id":"r1","encrypted_content":"SECRET","status":"completed"}
{"type":"assistant","content":"done"}
`
	out := string(SanitizeStoredTranscript([]byte(in)))
	if strings.Contains(out, "SECRET") || !strings.Contains(out, `"id":"r1"`) || !strings.Contains(out, "a <b>") || strings.Count(out, "\n") != 5 {
		t.Errorf("sanitized = %s", out)
	}
	updates := []byte(`{"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"encrypted_content"}}}}`)
	if got := SanitizeStoredTranscript(updates); !bytes.Equal(got, updates) {
		t.Errorf("updates.jsonl changed: %s", got)
	}
}

// Usage is per turn, so the counter adds turns up however the file arrives.
func TestUsageCounter(t *testing.T) {
	t.Parallel()

	turn := func(in, cached, out int) []byte {
		return fmt.Appendf(nil, `{"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":%d,"cachedReadTokens":%d,"outputTokens":%d,"modelCalls":1}}}}`+"\n", in, cached, out)
	}
	counter := (&GrokAgent{}).NewUsageCounter()
	counter.Add("", turn(100, 40, 10))
	counter.Add("", turn(50, 50, 5))
	total, _ := counter.Totals(t.Context(), agent.CumulativeTokenInput{})
	want := agent.TokenUsage{InputTokens: 60, CacheReadTokens: 90, OutputTokens: 15, APICallCount: 2}
	if total == nil || !reflect.DeepEqual(*total, want) {
		t.Errorf("total = %+v, want %+v", total, want)
	}
}

// TestModifiedFiles_IgnoresNonToolUpdates guards against counting reads or
// message chunks as edits.
func TestModifiedFiles_IgnoresNonToolUpdates(t *testing.T) {
	t.Parallel()

	line := `{"method":"_x.ai/session/update","params":{"update":{"sessionUpdate":"agent_message_chunk",` +
		`"content":[{"type":"diff","path":"/abs/nope.go"}]}}}`
	files, _ := modifiedFilesFrom([]byte(line), 0)
	if len(files) != 0 {
		t.Errorf("files = %v, want none", files)
	}
}

// TestTranscriptEnvelopeIsNested is a regression guard for the shape mistake
// that costs the most: reading sessionUpdate off the top level of a line
// instead of params.update yields an empty result on every real transcript.
func TestTranscriptEnvelopeIsNested(t *testing.T) {
	t.Parallel()

	topLevel := `{"sessionUpdate":"tool_call_update","toolCallId":"c1","content":[{"type":"diff","path":"/abs/x.go"}]}`
	if files, _ := modifiedFilesFrom([]byte(topLevel), 0); len(files) != 0 {
		t.Errorf("files = %v, want none: sessionUpdate lives at params.update, not the top level", files)
	}
}

func TestGetTranscriptPosition(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}

	lines, err := g.GetTranscriptPosition(filepath.Join("testdata", "updates.jsonl"))
	if err != nil {
		t.Fatalf("GetTranscriptPosition: %v", err)
	}
	if lines != 16 {
		t.Errorf("lines = %d, want 16", lines)
	}

	// A missing file is not an error — sessions are created before their
	// transcript exists.
	missing, err := g.GetTranscriptPosition(filepath.Join("testdata", "does-not-exist.jsonl"))
	if err != nil {
		t.Errorf("missing file: unexpected error %v", err)
	}
	if missing != 0 {
		t.Errorf("missing file: got %d, want 0", missing)
	}

	if empty, err := g.GetTranscriptPosition(""); err != nil || empty != 0 {
		t.Errorf(`empty path: got (%d, %v), want (0, nil)`, empty, err)
	}
}

func TestExtractModel(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	model, err := g.ExtractModel(realTranscript(t))
	if err != nil {
		t.Fatalf("ExtractModel: %v", err)
	}
	if model != "grok-4.6" {
		t.Errorf("model = %q, want grok-4.6", model)
	}

	none, err := g.ExtractModel([]byte(`{"params":{"update":{"sessionUpdate":"tool_call"}}}`))
	if err != nil {
		t.Fatalf("ExtractModel (no model): %v", err)
	}
	if none != "" {
		t.Errorf("model = %q, want empty", none)
	}
}

func TestChunkAndReassembleRoundTrip(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	original := realTranscript(t)

	chunks, err := g.ChunkTranscript(t.Context(), original, 2048)
	if err != nil {
		t.Fatalf("ChunkTranscript: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("got %d chunk(s), want the fixture to actually split", len(chunks))
	}

	rejoined, err := g.ReassembleTranscript(chunks)
	if err != nil {
		t.Fatalf("ReassembleTranscript: %v", err)
	}

	if string(rejoined) != string(original) {
		t.Errorf("round trip changed the transcript: %d bytes, want %d", len(rejoined), len(original))
	}
}

func TestLateTurnEnd(t *testing.T) {
	t.Parallel()
	const before = `{"params":{"update":{"sessionUpdate":"turn_completed"}}}` + "\n"
	const answer = `{"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"bye"}}}}` + "\n"
	const after = `{"params":{"update":{"sessionUpdate":"rewind_marker","target_prompt_index":0}}}` + "\n"
	g := &GrokAgent{}
	from := int64(len(before))
	if end, ok := g.LateTurnEnd([]byte(before+answer+before+after), from); !ok || end != int64(len(before+answer+before)) {
		t.Errorf("end = %d, %v", end, ok)
	}
	for name, size := range map[string]int64{"turn not completed": from, "file shrank": 1 << 20} {
		if end, ok := g.LateTurnEnd([]byte(before+answer), size); ok {
			t.Errorf("%s: end = %d, want none", name, end)
		}
	}
}
