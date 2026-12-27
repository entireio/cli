package transcript

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/entireio/cli/internal/transcript/codexitem"
)

// CodexRollout is the tool and usage timeline of a single rollout. Input and
// output may contain sensitive data. It is intended for local analysis only.
type CodexRollout struct {
	SessionID string
	CWD       string
	Usage     CallUsage
	Events    []CodexToolEvent
}

// CodexToolEvent represents a call (Result and Usage nil), a delivery (Result
// set), or a usage delta (Usage set). CallID pairs a tool call with its own
// delivery. ExecutionID links a yielded command to later polls. Partial marks
// output that did not finish the execution. For Bash items, Input.command
// is a script string or a literal argv array.
type CodexToolEvent struct {
	Timestamp   string
	CallID      string
	ExecutionID string
	Name        string
	Input       json.RawMessage
	Result      *ToolResult
	Partial     bool
	Usage       *CallUsage
	// DeliveryID is an opaque identity for a source delivery, stable across
	// exact replay within a session even when a copy lacks the issuing call.
	// It is empty on calls and usage deltas.
	DeliveryID string
	// Orphan marks an output without a matching call. Name is empty.
	Orphan bool
	// OutputSnapshot holds a cumulative output that did not extend the
	// previous snapshot. Its new bytes cannot be identified. Result.Output
	// stays empty and Partial stays true, even on a completion line.
	OutputSnapshot *string
}

// CodexRolloutMetadata identifies a rollout using the same rules as Convert.
// A prefix containing the session header suffices. Older files and excerpts
// can be recognizable without either an ID or a directory.
func CodexRolloutMetadata(prefix []byte) (sessionID, cwd string, ok bool) {
	if !isCodexFormat(prefix) {
		return "", "", false
	}
	for line := range bytes.Lines(prefix) {
		if !bytes.Contains(line, []byte(`"session_meta"`)) && !bytes.Contains(line, []byte(`"turn_context"`)) {
			continue
		}
		var cl codexLine
		if json.Unmarshal(line, &cl) != nil || (cl.Type != codexTypeSessionMeta && cl.Type != codexTypeTurnContext) {
			continue
		}
		var meta struct {
			ID  string `json:"id"`
			CWD string `json:"cwd"`
		}
		if json.Unmarshal(cl.Payload, &meta) != nil {
			continue
		}
		if cl.Type == codexTypeSessionMeta {
			sessionID = meta.ID
		}
		if meta.CWD != "" {
			return sessionID, codexitem.PathOfFileURI(meta.CWD), true
		}
	}
	return sessionID, "", true
}

// ReadCodexRollout returns events in source order, before the compact fold
// moves results back into the calls that requested them. An item without a
// recorded start is first observable when it completes.
func ReadCodexRollout(raw []byte) (CodexRollout, bool) {
	id, cwd, ok := CodexRolloutMetadata(raw)
	if !ok {
		return CodexRollout{}, false
	}
	events := codexToolLog{
		CodexRollout: CodexRollout{SessionID: id, CWD: cwd},
		calls:        make(map[string]CodexToolEvent),
		seen:         make(map[codexDelivery]*ToolResult),
		itemOutput:   make(map[string]string),
	}
	// Feed a line at a time to retain the delivery timestamp. Presetting the
	// response adapter avoids the replay at the first usage snapshot.
	items := hasCodexItems(raw)
	var adapter interface {
		Feed(line []byte) []Record
		Flush() []Record
	}
	if items {
		adapter = NewCodexRolloutAdapter()
	} else {
		a := NewCodexResponseRolloutAdapter()
		a.preset(codexRolloutHasSnapshots(raw), nil)
		adapter = a
	}
	// An exact replay of an earlier usage line must not make the shared
	// cumulative usage tracker see a counter reset and stop collecting.
	usageLines := make(map[string]bool)
	for line := range bytes.Lines(raw) {
		if bytes.Contains(line, []byte(`"token_count"`)) {
			key := string(bytes.TrimSpace(line))
			if usageLines[key] {
				continue
			}
			usageLines[key] = true
		}
		if items && bytes.Contains(line, []byte(`"item_started"`)) {
			if it, ok := codexitem.DecodeRolloutStart(line); ok {
				events.records(line, codexItemRecords(it, cwd), true)
				continue
			}
		}
		records := adapter.Feed(line)
		if line[len(line)-1] != '\n' {
			records = append(records, adapter.Flush()...)
		}
		if len(records) > 0 {
			events.records(line, records, false)
		} else if !items && bytes.Contains(line, []byte("call_output")) {
			events.unmatchedOutput(line)
		}
	}
	return events.CodexRollout, true
}

type codexToolLog struct {
	CodexRollout

	calls      map[string]CodexToolEvent
	seen       map[codexDelivery]*ToolResult
	itemOutput map[string]string
}

type codexDelivery struct {
	id     string
	source [sha256.Size]byte
}

func (l *codexToolLog) records(line []byte, records []Record, running bool) {
	// The adapters already validated the line. As in Convert a missing
	// or non-string timestamp must not suppress the records themselves.
	var header codexLine
	if err := json.Unmarshal(line, &header); err != nil {
		header = codexLine{}
	}
	lineTS := header.ts()
	for _, r := range records {
		// Item records already prefer started_at_ms or completed_at_ms.
		// Response records can carry an earlier call's time, so use the
		// source line for those and for usage deltas.
		ts := lineTS
		if header.Type == codexTypeEventMsg && r.SourceID != "" && len(r.TS) > 0 {
			ts = codexLine{Timestamp: r.TS}.ts()
		}
		if d := r.Usage; d != nil {
			l.Usage.InputTokens += d.InputTokens
			l.Usage.CacheReadTokens += d.CacheReadTokens
			l.Usage.OutputTokens += d.OutputTokens
			l.Usage.ReasoningTokens += d.ReasoningTokens
			l.Events = append(l.Events, CodexToolEvent{Timestamp: ts, Usage: d})
		}
		switch {
		case r.Op == OpResult && r.Result != nil:
			l.deliver(line, CodexToolEvent{Timestamp: ts, CallID: r.ToolUseID, Result: r.Result, Partial: running})
		case r.Role != TypeUser && bytes.Contains(r.Content, []byte(BlockToolUse)):
			var blocks []codexItemToolUse
			if json.Unmarshal(r.Content, &blocks) != nil {
				continue
			}
			for _, b := range blocks {
				if b.Type == BlockToolUse {
					l.issue(ts, b, header)
				}
			}
		}
	}
}

// The compact adapter has no tool block to update for a missing call.
// Keep that delivery separate, using the same payload decoders.
func (l *codexToolLog) unmatchedOutput(line []byte) {
	var cl codexLine
	if json.Unmarshal(line, &cl) != nil || cl.Type != codexTypeResponseItem {
		return
	}
	id, typ := codexCallIDAndType(cl.Payload)
	if typ != codexTypeFunctionCallOutput && typ != codexTypeCustomToolCallOutput {
		return
	}
	output := codexToolOutputText(cl.Payload, typ)
	l.deliver(line, CodexToolEvent{Timestamp: cl.ts(), CallID: id, Result: toolResult(toolResultEntry{output: output}), Orphan: true})
}

// Only polls take their execution ID from input. Initial executions
// receive theirs with the first yield.
func codexExecTool(name string) (exec, poll bool) {
	switch strings.TrimPrefix(name, "functions.") {
	case "exec_command", "exec":
		return true, false
	case "write_stdin", "wait":
		return true, true
	default:
		return false, false
	}
}

// The compact block is for display. Recover distinctions needed to interpret
// commands from the issuing line, without changing the compact wire format.
func (b *codexItemToolUse) restoreCallDetails(line codexLine) {
	switch line.Type {
	case codexTypeEventMsg:
		if b.Name != codexCommandTool {
			return
		}
		var p struct {
			Item struct {
				Command []string `json:"command"`
			} `json:"item"`
		}
		if json.Unmarshal(line.Payload, &p) == nil && p.Item.Command != nil && !codexitem.IsShellScript(p.Item.Command) {
			b.Input = mustJSON(p.Item)
		}
	case codexTypeResponseItem:
		var p struct {
			Namespace string `json:"namespace"`
		}
		if json.Unmarshal(line.Payload, &p) != nil {
			return
		}
		// Keep Codex's own wrapper and collaboration tool names. Qualify
		// external tools so their inputs and outputs stay opaque.
		switch p.Namespace {
		case "", "functions", "collaboration":
			return
		}
		b.Name = p.Namespace + "." + b.Name
	}
}

func (l *codexToolLog) issue(ts string, b codexItemToolUse, header codexLine) {
	if _, ok := l.calls[b.ID]; ok && b.ID != "" {
		return
	}
	b.restoreCallDetails(header)
	e := CodexToolEvent{Timestamp: ts, CallID: b.ID, Name: b.Name, Input: b.Input}
	if _, poll := codexExecTool(b.Name); poll {
		var args struct {
			Session json.RawMessage `json:"session_id"`
			Cell    json.RawMessage `json:"cell_id"`
		}
		if json.Unmarshal(b.Input, &args) == nil {
			key := args.Session
			if len(key) == 0 {
				key = args.Cell
			}
			e.ExecutionID = strings.Trim(string(key), `"`)
		}
	}
	l.Events = append(l.Events, e)
	l.calls[b.ID] = e
}

func (l *codexToolLog) deliver(line []byte, e CodexToolEvent) {
	id, r := e.CallID, e.Result
	call, ok := l.calls[id]
	if ok && !e.Orphan && id != "" {
		e.Name, e.ExecutionID = call.Name, call.ExecutionID
	} else {
		e.Orphan = true
	}
	// Exact line replay is distinct from two notifications delivering
	// identical output. A spawn result can also be re-emitted by the
	// adapter solely to attach a thread ID, without a new delivery.
	source := sha256.Sum256(bytes.TrimSpace(line))
	key := codexDelivery{id: id}
	if e.Name != codexResponseSpawnAgent {
		key.source = source
	}
	if previous := l.seen[key]; previous != nil {
		if e.Name == codexResponseSpawnAgent && r.Agent != nil {
			previous.Agent = r.Agent
		}
		return
	}
	l.seen[key] = r
	e.DeliveryID = hex.EncodeToString(source[:])
	// Item outputs are cumulative, whereas exec_command polls are chunks.
	if e.Name == codexCommandTool {
		snapshot := r.Output
		if delta, extends := strings.CutPrefix(snapshot, l.itemOutput[id]); extends {
			r.Output = delta
			if e.Partial {
				l.itemOutput[id] = snapshot
			} else {
				delete(l.itemOutput, id)
			}
		} else {
			e.OutputSnapshot = &snapshot
			r.Output = ""
			e.Partial = true
		}
	}
	if exec, _ := codexExecTool(e.Name); exec && r.ExitCode == nil {
		e.execDelivery(call.Input)
	}
	l.Events = append(l.Events, e)
}

// A native tool can report its process envelope as text. Only consume a
// recognized header with an output marker, a yield, or a Command: line.
// Do not re-parse program output from decoded JSON envelopes. Leave arbitrary
// output (including lines resembling an exit status) untouched.
func (e *CodexToolEvent) execDelivery(input json.RawMessage) {
	output, command := strings.CutPrefix(e.Result.Output, "Command: ")
	if command {
		output = afterCodexCommand(output, input)
	}
	var h codexExecHeader
	var body string
	marked := false
	for output != "" {
		part, rest, _ := strings.Cut(output, "\n")
		output = rest
		if part == "Output:" && h.hasStatus() {
			body, marked = rest, true
			break
		}
		if !h.consume(part) {
			if !command {
				return
			}
			// A shell-wrapped echo can span several lines, including an
			// Output: line. Only the consecutive header after it counts.
			h = codexExecHeader{}
		}
	}
	if !h.hasStatus() || (!marked && !command && h.running == "") {
		return
	}
	if h.running != "" {
		e.Partial = true
		e.ExecutionID = h.running
	}
	e.Result.Output = body
	e.Result.ExitCode = h.exit
	if h.exit != nil && *h.exit != 0 {
		e.Result.Status = ToolStatusError
	}
}

type codexExecHeader struct {
	running  string
	exit     *int
	complete bool
}

func (h *codexExecHeader) hasStatus() bool {
	return h.running != "" || h.exit != nil || h.complete
}

func (h *codexExecHeader) consume(part string) bool {
	switch {
	case strings.HasPrefix(part, "Process running with session ID "):
		h.running = strings.TrimPrefix(part, "Process running with session ID ")
	case strings.HasPrefix(part, "Script running with cell ID "):
		h.running = strings.TrimPrefix(part, "Script running with cell ID ")
	case strings.HasPrefix(part, "Process exited with code "):
		n, err := strconv.Atoi(strings.TrimPrefix(part, "Process exited with code "))
		if err != nil {
			return false
		}
		h.exit = &n
	case part == "Script completed":
		h.complete = true
	case strings.HasPrefix(part, "Chunk ID: "), strings.HasPrefix(part, "Wall time: "),
		strings.HasPrefix(part, "Wall time "), strings.HasPrefix(part, "Original token count: "):
	default:
		return false
	}
	return true
}

// Skip the whole command when echoed verbatim. Shell wrappers and polls
// may not match the input, so leave their continuation lines to the scanner.
func afterCodexCommand(output string, input json.RawMessage) string {
	var args struct {
		Cmd string `json:"cmd"`
	}
	if json.Unmarshal(input, &args) == nil && args.Cmd != "" {
		if rest, ok := strings.CutPrefix(output, args.Cmd+"\n"); ok {
			return rest
		}
	}
	_, rest, _ := strings.Cut(output, "\n")
	return rest
}
