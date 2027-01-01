package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

const accountingHeader = `{"type":"session","version":3}` + "\n"

func accountingOptions() PiAccountingOptions {
	return PiAccountingOptions{MaxLineBytes: 1024 * 1024, MaxEntries: 1000, MaxChargedBytes: 1024 * 1024}
}

func TestReadPiAccounting_Branch(t *testing.T) {
	t.Parallel()
	// Moving the tip through an invalid full message must still choose its branch.
	input := accountingHeader + strings.Join([]string{
		`{"type":"message","id":"u","message":{"role":"user","content":[{"type":"image","data":"discard"}]}}`,
		`{"type":"message","id":"old","parentId":"u","message":{"role":"assistant","content":"abandoned"}}`,
		`{"type":"custom","id":"link","parentId":"u"}`,
		`{"type":"message","id":"a","parentId":"link","timestamp":"now","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"read","arguments":{"path":"file"}},42],"usage":{}}}`,
		`{"type":"message","id":"bad","parentId":"a","timestamp":42,"message":{"role":"assistant","content":"invalid"}}`,
	}, "\n")
	got, err := ReadPiAccounting(strings.NewReader(input), accountingOptions())
	if err != nil {
		t.Fatal(err)
	}
	want := []PiAccountingMessage{{ID: "u", Role: "user"}, {ID: "a", Role: "assistant", Timestamp: "now", Usage: &CallUsage{}, Tools: []PiAccountingTool{{ID: "call", Name: "Read"}}}}
	if !reflect.DeepEqual(got.Messages, want) {
		t.Fatalf("messages = %#v, want %#v", got.Messages, want)
	}
	if got.Lines != 6 || got.Entries != 5 {
		t.Fatalf("stats = %#v", got)
	}
}

func TestReadPiAccounting_NativeSemantics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, lines string
		ids         []string
	}{
		{"flat", `{"type":"message","id":"a","message":{"role":"user","content":"a"}}
{"type":"message","id":"b","message":{"role":"assistant","content":"b"}}`, []string{"a", "b"}},
		{"missing parent", `{"type":"message","id":"a","message":{"role":"user","content":"a"}}
{"type":"message","id":"b","parentId":"missing","message":{"role":"assistant","content":"b"}}`, []string{"b"}},
		{"cycle", `{"type":"message","id":"a","parentId":"b","message":{"role":"user","content":"a"}}
{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":"b"}}`, []string{"a", "b"}},
		{"invisible replacement", `{"type":"message","id":"a","message":{"role":"user","content":"a"}}
{"type":"message","id":"a","message":{"role":"user","content":[]}}`, nil},
		{"invalid replacement", `{"type":"message","id":"a","message":{"role":"user","content":"a"}}
{"type":"message","id":"a","message":{"role":"user","content":"bad","stopReason":42}}`, []string{"a"}},
		{"first position unsupported role", `{"type":"message","id":"a","message":{"role":"system","content":"hidden"}}
{"type":"message","id":"b","message":{"role":"assistant","content":"b"}}
{"type":"message","id":"a","message":{"role":"user","content":"a"}}`, []string{"a", "b"}},
		{"nil parent preserves edge", `{"type":"message","id":"a","message":{"role":"user","content":"a"}}
{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":"b"}}
{"type":"message","id":"b","parentId":null,"message":{"role":"assistant","content":"new"}}`, []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ReadPiAccounting(strings.NewReader(accountingHeader+tc.lines), accountingOptions())
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, m := range got.Messages {
				ids = append(ids, m.ID)
			}
			if !reflect.DeepEqual(ids, tc.ids) {
				t.Fatalf("ids = %v, want %v", ids, tc.ids)
			}
		})
	}
}

func TestReadPiAccounting_Usage(t *testing.T) {
	t.Parallel()
	input := accountingHeader + `{"type":"message","id":"nil","message":{"role":"assistant","content":"visible"}}
{"type":"message","id":"zero","message":{"role":"assistant","content":"visible","usage":{}}}
{"type":"message","id":"hidden","message":{"role":"assistant","content":[],"usage":{}}}
{"type":"message","id":"counts","message":{"role":"assistant","content":[],"model":"model","usage":{"input":2,"output":3,"cacheRead":4,"cacheWrite":5,"cacheWrite1h":2,"reasoning":1}}}`
	got, err := ReadPiAccounting(strings.NewReader(input), accountingOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 3 || got.Messages[0].Usage != nil || got.Messages[1].Usage == nil || *got.Messages[1].Usage != (CallUsage{}) {
		t.Fatalf("nil/zero usage: %#v", got.Messages)
	}
	u := got.Messages[2].Usage
	if u == nil || u.Model != "model" || u.InputTokens != 2 || u.OutputTokens != 3 || u.CacheReadTokens != 4 || u.CacheWriteTokens != 5 || u.ReasoningTokens != 1 || u.CacheWrite1hTokens == nil || *u.CacheWrite1hTokens != 2 || u.CacheWrite5mTokens == nil || *u.CacheWrite5mTokens != 3 {
		t.Fatalf("usage = %#v", u)
	}
}

func TestReadPiAccounting_Limits(t *testing.T) {
	t.Parallel()
	line := `{"type":"custom","id":"x"}`
	for _, tc := range []struct {
		name, input, resource string
		opts                  PiAccountingOptions
		limit, observed       int64
		line                  int
	}{
		{"line exact", accountingHeader + strings.Repeat(" ", 40), "line_bytes", PiAccountingOptions{MaxLineBytes: 40, MaxEntries: 1, MaxChargedBytes: 1000}, 40, 40, 2},
		{"line CR", accountingHeader + strings.Repeat(" ", 39) + "\r\n", "line_bytes", PiAccountingOptions{MaxLineBytes: 40, MaxEntries: 1, MaxChargedBytes: 1000}, 40, 40, 2},
		{"entries repeat", accountingHeader + line + "\n" + line, "entries", PiAccountingOptions{MaxLineBytes: 100, MaxEntries: 1, MaxChargedBytes: 1000}, 1, 2, 3},
		{"topology charge", accountingHeader + line, "charged_bytes", PiAccountingOptions{MaxLineBytes: 100, MaxEntries: 1, MaxChargedBytes: 256}, 256, 257, 2},
		{"replacement cumulative", accountingHeader + line + "\n" + line, "charged_bytes", PiAccountingOptions{MaxLineBytes: 100, MaxEntries: 2, MaxChargedBytes: 513}, 513, 514, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ReadPiAccounting(strings.NewReader(tc.input), tc.opts)
			var limit *PiAccountingLimitError
			if got != nil || !errors.As(err, &limit) {
				t.Fatalf("got=%#v error=%v", got, err)
			}
			if limit.Resource != tc.resource || limit.Limit != tc.limit || limit.Observed != tc.observed || limit.Line != tc.line {
				t.Fatalf("limit=%#v", limit)
			}
		})
	}
	opts := accountingOptions()
	opts.MaxChargedBytes = 257
	opts.MaxEntries = 1
	got, err := ReadPiAccounting(strings.NewReader(accountingHeader+line), opts)
	if err != nil || got.ChargedBytes != 257 {
		t.Fatalf("exact charge: %#v %v", got, err)
	}
	got, err = ReadPiAccounting(strings.NewReader(accountingHeader+strings.Repeat(" ", 39)), PiAccountingOptions{MaxLineBytes: 40, MaxEntries: 1, MaxChargedBytes: 1})
	if err != nil || got.Lines != 2 {
		t.Fatalf("one under line: %#v %v", got, err)
	}
	// Empty IDs/names/arguments still pay a fixed charge for every tool.
	input := accountingHeader + `{"type":"message","id":"a","message":{"role":"assistant","content":[{"type":"toolCall"},{"type":"toolCall"}]}}`
	opts = accountingOptions()
	opts.MaxChargedBytes = 522 // 256 + id(1) + role(9) + 2*128
	got, err = ReadPiAccounting(strings.NewReader(input), opts)
	if err != nil || got.ChargedBytes != 522 || len(got.Messages[0].Tools) != 2 {
		t.Fatalf("empty tools exact: %#v %v", got, err)
	}
	opts.MaxChargedBytes--
	got, err = ReadPiAccounting(strings.NewReader(input), opts)
	var limit *PiAccountingLimitError
	if got != nil || !errors.As(err, &limit) || limit.Resource != "charged_bytes" {
		t.Fatalf("empty tools over: %#v %v", got, err)
	}
}

func TestReadPiAccounting_ScalarChargeBoundary(t *testing.T) {
	t.Parallel()
	input := accountingHeader + `{"type":"custom","id":"p"}` + "\n" + `{"type":"message","id":"a","parentId":"p","timestamp":"ts","message":{"role":"assistant","model":"m","usage":{"input":1},"content":[{"type":"toolCall","id":"c","name":"read","arguments":{"path":"xyz"}}]}}`
	opts := accountingOptions()
	opts.ToolInputKeys, opts.MaxToolInputBytes = []string{"path"}, 100
	// p: 256+1; a: 256+1+1; role/timestamp/model: 9+2+1; tool: 128+1+4+3.
	opts.MaxChargedBytes = 663
	got, err := ReadPiAccounting(strings.NewReader(input), opts)
	want := []PiAccountingMessage{{ID: "a", Role: "assistant", Timestamp: "ts", Usage: &CallUsage{Model: "m", InputTokens: 1}, Tools: []PiAccountingTool{{ID: "c", Name: "Read", Input: "xyz"}}}}
	if err != nil || got.ChargedBytes != 663 || got.Entries != 2 || !reflect.DeepEqual(got.Messages, want) {
		t.Fatalf("exact scalar charge: %#v %v", got, err)
	}
	opts.MaxChargedBytes = 662
	got, err = ReadPiAccounting(strings.NewReader(input), opts)
	var limit *PiAccountingLimitError
	if got != nil || !errors.As(err, &limit) || *limit != (PiAccountingLimitError{Resource: "charged_bytes", Line: 3, Limit: 662, Observed: 663}) {
		t.Fatalf("scalar charge one under: %#v %v", got, err)
	}
}

func TestReadPiAccounting_DuplicateValues(t *testing.T) {
	t.Parallel()
	input := accountingHeader + `{"type":"message","id":"a","timestamp":"old","message":{"role":"assistant","usage":{"input":1},"content":[{"type":"toolCall","id":"old","name":"read","arguments":{"path":"old"}}]}}
{"type":"message","id":"b","message":{"role":"user","content":"visible"}}
{"type":"message","id":"a","timestamp":"new","message":{"role":"assistant","usage":{"input":2},"content":[{"type":"toolCall","id":"new","name":"write","arguments":{"path":"new"}}]}}`
	invalid := "\n" + `{"type":"message","id":"a","timestamp":"bad","message":{"role":"assistant","stopReason":42,"usage":{"input":3},"content":[{"type":"toolCall","id":"bad","name":"edit","arguments":{"path":"bad"}}]}}`
	for _, tc := range []struct{ name, suffix string }{{"last valid replacement", ""}, {"invalid replacement preserves valid", invalid}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := accountingOptions()
			opts.ToolInputKeys, opts.MaxToolInputBytes = []string{"path"}, 100
			got, err := ReadPiAccounting(strings.NewReader(input+tc.suffix), opts)
			want := []PiAccountingMessage{{ID: "a", Role: "assistant", Timestamp: "new", Usage: &CallUsage{InputTokens: 2}, Tools: []PiAccountingTool{{ID: "new", Name: "Write", Input: "new"}}}, {ID: "b", Role: "user"}}
			if err != nil || !reflect.DeepEqual(got.Messages, want) {
				t.Fatalf("duplicate values: %#v %v; want %#v", got, err, want)
			}
		})
	}
}

func TestReadPiAccounting_Input(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, args string
		keys       []string
		cap        int
		want       string
		truncated  bool
	}{
		{"none", `{"command":"secret"}`, nil, 0, "", false},
		{"ordered", `{"command":"second","path":"first"}`, []string{"path", "command"}, 100, "first", false},
		{"skip", `{"a":42,"b":"","c":"  "}`, []string{"missing", "a", "b", "c"}, 2, "  ", false},
		{"rune", `{"path":"a界z"}`, []string{"path"}, 3, "a", true},
		{"too small", `{"path":"界"}`, []string{"path"}, 2, "", true},
		{"exact", `{"path":"界"}`, []string{"path"}, 3, "界", false},
		{"duplicate", `{"path":"first","path":"","other":"fallback"}`, []string{"path", "other"}, 100, "fallback", false},
		{"nonobject", `["path","value"]`, []string{"path"}, 100, "", false},
		{"escaped", `{"p\u0061th":"\ud800\n"}`, []string{"path"}, 100, "�\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := accountingOptions()
			opts.ToolInputKeys = tc.keys
			opts.MaxToolInputBytes = tc.cap
			input := accountingHeader + fmt.Sprintf(`{"type":"message","id":"a","message":{"role":"assistant","content":[{"type":"toolCall","id":"c","name":"bash","arguments":%s}]}}`, tc.args)
			got, err := ReadPiAccounting(strings.NewReader(input), opts)
			if err != nil {
				t.Fatal(err)
			}
			tool := got.Messages[0].Tools[0]
			if tool.Input != tc.want || tool.InputTruncated != tc.truncated || !utf8.ValidString(tool.Input) {
				t.Fatalf("tool=%#v", tool)
			}
		})
	}
}

type accountingErrorReader struct{ err error }

func (r accountingErrorReader) Read([]byte) (int, error) { return 0, r.err }

func TestReadPiAccounting_Errors(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("read failed")
	for _, opts := range []PiAccountingOptions{{}, {MaxLineBytes: 11 * 1024 * 1024, MaxEntries: 1, MaxChargedBytes: 1}, {MaxLineBytes: 100, MaxEntries: 1, MaxChargedBytes: 1, ToolInputKeys: []string{"path"}}} {
		got, err := ReadPiAccounting(accountingErrorReader{sentinel}, opts)
		if got != nil || err == nil || errors.Is(err, sentinel) {
			t.Fatalf("options read input: %#v %v", got, err)
		}
	}
	got, err := ReadPiAccounting(io.MultiReader(strings.NewReader(accountingHeader), accountingErrorReader{sentinel}), accountingOptions())
	if got != nil || !errors.Is(err, sentinel) {
		t.Fatalf("reader error: %#v %v", got, err)
	}
}

func TestReadPiAccounting_Header(t *testing.T) {
	t.Parallel()
	for _, input := range []string{`{`, `{"type":"message"}`, `{"type":"session","version":0}`, `{"type":"session","version":"3"}`} {
		got, err := ReadPiAccounting(strings.NewReader("\n"+input), accountingOptions())
		if got != nil || err == nil {
			t.Fatalf("header %q: %#v %v", input, got, err)
		}
	}
	got, err := ReadPiAccounting(strings.NewReader("\n \r\n"), accountingOptions())
	if err != nil || got.Lines != 2 || got.Entries != 0 || got.Messages != nil {
		t.Fatalf("blank: %#v %v", got, err)
	}
}

func TestReadPiAccounting_DisplayAgreement(t *testing.T) {
	t.Parallel()
	cases := slices.Clone(piAdapterCases)
	for seed := range 12 {
		lines := []string{piHdr, piUser("0", "", "root")}
		for i := 1; i <= 40; i++ {
			id := strconv.Itoa(i)
			parent := strconv.Itoa((i*7 + seed) % i)
			lines = append(lines, piToolCall(id, parent, "call"+id))
		}
		cases = append(cases, struct {
			name string
			data []byte
		}{
			name: fmt.Sprintf("generated forks %d", seed), data: piLines(lines...),
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := accountingOptions()
			opts.ToolInputKeys = []string{"path"}
			opts.MaxToolInputBytes = 100
			got, err := ReadPiAccounting(bytes.NewReader(tc.data), opts)
			if err != nil {
				t.Fatal(err)
			}
			compact, err := Convert(tc.data, piFoldOpts)
			if err != nil {
				t.Fatal(err)
			}
			lines, err := Decode(compact)
			if err != nil {
				t.Fatal(err)
			}
			var actual, want []PiAccountingMessage
			for _, m := range got.Messages {
				if m.Role == "user" {
					m.ID = "" // Compact user lines omit IDs; native IDs are asserted directly above.
				}
				actual = append(actual, m)
			}
			for _, line := range lines {
				if line.Type != "assistant" && line.Type != "user" {
					continue
				}
				m := PiAccountingMessage{ID: line.ID, Role: line.Type, Timestamp: line.Timestamp}
				if line.Model != "" || line.InputTokens != 0 || line.OutputTokens != 0 || line.CacheReadTokens != 0 || line.CacheWriteTokens != 0 || line.ReasoningTokens != 0 || line.CacheWrite1hTokens != nil || line.CacheWrite5mTokens != nil {
					m.Usage = &CallUsage{Model: line.Model, InputTokens: line.InputTokens, OutputTokens: line.OutputTokens, CacheReadTokens: line.CacheReadTokens, CacheWriteTokens: line.CacheWriteTokens, ReasoningTokens: line.ReasoningTokens, CacheWrite1hTokens: line.CacheWrite1hTokens, CacheWrite5mTokens: line.CacheWrite5mTokens}
				}
				for _, b := range line.Blocks {
					if b.Type == BlockToolUse {
						var input struct {
							Path string `json:"path"`
						}
						if err := json.Unmarshal(b.Input, &input); err != nil {
							t.Fatal(err)
						}
						m.Tools = append(m.Tools, PiAccountingTool{ID: b.ID, Name: b.Name, Input: input.Path})
					}
				}
				want = append(want, m)
			}
			if !reflect.DeepEqual(actual, want) {
				t.Fatalf("accounting=%#v display=%#v", actual, want)
			}
		})
	}
}

// accountingBodyReader generates bounded lines without holding the stream.
// Its EOF heap sample runs while ReadPiAccounting still needs its maps to
// finish, not after the reader has discarded its private state.
type accountingBodyReader struct {
	size, index int
	pending     string
	live        uint64
}

func (r *accountingBodyReader) Read(p []byte) (int, error) {
	if r.pending == "" {
		if r.index == 241 {
			r.live = liveHeap()
			return 0, io.EOF
		}
		if r.index == 0 {
			r.pending = accountingHeader
		} else {
			body := strings.Repeat("x", r.size)
			var message string
			switch r.index % 5 {
			case 0:
				message = fmt.Sprintf(`{"role":"user","content":%q}`, body)
			case 1:
				message = fmt.Sprintf(`{"role":"user","content":[{"type":"image","data":%q}]}`, body)
			case 2:
				message = fmt.Sprintf(`{"role":"assistant","content":%q}`, body)
			case 3:
				message = fmt.Sprintf(`{"role":"toolResult","content":%q}`, body)
			case 4:
				message = fmt.Sprintf(`{"role":"assistant","content":[{"type":"toolCall","arguments":{"path":%q,"unused":%q}}]}`, body, body)
			}
			r.pending = fmt.Sprintf("{\"type\":\"message\",\"id\":\"%03d\",\"message\":%s}\n", r.index, message)
		}
		r.index++
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func TestReadPiAccounting_Retention(t *testing.T) {
	t.Parallel()
	if os.Getenv("ENTIRE_PI_ACCOUNTING_HEAP_CHILD") != "1" {
		cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestReadPiAccounting_Retention$", "-test.v")
		cmd.Env = append(os.Environ(), "ENTIRE_PI_ACCOUNTING_HEAP_CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated heap test: %v\n%s", err, out)
		}
		t.Log(string(out))
		return
	}
	var live [2]uint64
	var results [2]*PiAccounting
	for i, size := range []int{32, 256 * 1024} {
		r := &accountingBodyReader{size: size}
		opts := accountingOptions()
		opts.ToolInputKeys = []string{"path"}
		opts.MaxToolInputBytes = 8
		var err error
		results[i], err = ReadPiAccounting(r, opts)
		if err != nil {
			t.Fatal(err)
		}
		live[i] = r.live
	}
	if !reflect.DeepEqual(results[0], results[1]) {
		t.Fatal("discarded bodies changed accounting")
	}
	// 60+ MiB of generated bodies versus at most a bounded line workspace.
	// Removing the selected-string clone alone pins 12 MiB and fails this bound.
	if live[1] > live[0]+6*1024*1024 {
		t.Fatalf("retained heap grew with bodies: small=%d large=%d", live[0], live[1])
	}
	t.Logf("live parser heap: small=%d large=%d; charged=%d entries=%d", live[0], live[1], results[1].ChargedBytes, results[1].Entries)
	runtime.KeepAlive(results)

	// Invisible entries fill the topology maps but leave the result empty, so
	// heap still live after return is private state the result keeps reachable.
	const entries = 50_000
	var session strings.Builder
	session.WriteString(accountingHeader)
	for i := range entries {
		fmt.Fprintf(&session, "{\"type\":\"message\",\"id\":\"%d\",\"parentId\":\"%d\",\"message\":{\"role\":\"toolResult\"}}\n", i+1, i)
	}
	input := strings.NewReader(session.String())
	opts := accountingOptions()
	opts.MaxEntries = entries
	opts.MaxChargedBytes = 1 << 30
	before := liveHeap()
	result, err := ReadPiAccounting(input, opts)
	if err != nil {
		t.Fatal(err)
	}
	after := liveHeap()
	if result.Entries != entries || len(result.Messages) != 0 {
		t.Fatalf("entries=%d messages=%d, want %d and 0", result.Entries, len(result.Messages), entries)
	}
	if after > before+1024*1024 {
		t.Fatalf("result retains working state: before=%d after=%d", before, after)
	}
	runtime.KeepAlive(input)
	runtime.KeepAlive(result)
}

func liveHeap() uint64 {
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return mem.HeapAlloc
}
