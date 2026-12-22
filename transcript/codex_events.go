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
// output that did not finish the execution.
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
	var ts string
	if err := json.Unmarshal(line, &header); err == nil {
		ts = header.ts()
	}
	for _, r := range records {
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
					l.issue(ts, b)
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

func (l *codexToolLog) issue(ts string, b codexItemToolUse) {
	if _, ok := l.calls[b.ID]; ok && b.ID != "" {
		return
	}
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
	if call, ok := l.calls[id]; ok && !e.Orphan && id != "" {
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
	if e.Name == "Bash" {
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
		e.execDelivery()
	}
	l.Events = append(l.Events, e)
}

// A native tool can report its process envelope as text. Only consume a
// recognized header with an output marker, a yield, or a Command: line.
// Do not re-parse program output from decoded JSON envelopes. Leave arbitrary
// output (including lines resembling an exit status) untouched.
func (e *CodexToolEvent) execDelivery() {
	header, body, ok := strings.Cut(e.Result.Output, "\nOutput:\n")
	if !ok {
		// Codex can yield without a body. Do not treat plain program
		// output resembling an exit status as an envelope.
		header = strings.TrimSuffix(e.Result.Output, "\n")
	}
	// Older Command: envelopes omit the output marker on empty results.
	command := strings.HasPrefix(header, "Command: ")
	if command {
		_, header, _ = strings.Cut(header, "\n")
	}
	var running string
	var exit *int
	complete := false
	for part := range strings.SplitSeq(header, "\n") {
		switch {
		case strings.HasPrefix(part, "Process running with session ID "):
			running = strings.TrimPrefix(part, "Process running with session ID ")
		case strings.HasPrefix(part, "Script running with cell ID "):
			running = strings.TrimPrefix(part, "Script running with cell ID ")
		case strings.HasPrefix(part, "Process exited with code "):
			n, err := strconv.Atoi(strings.TrimPrefix(part, "Process exited with code "))
			if err != nil {
				return
			}
			exit = &n
		case part == "Script completed":
			complete = true
		case strings.HasPrefix(part, "Chunk ID: "), strings.HasPrefix(part, "Wall time: "), strings.HasPrefix(part, "Original token count: "):
		default:
			return
		}
	}
	if running == "" && ((!ok && !command) || (exit == nil && !complete)) {
		return
	}
	if running != "" {
		e.Partial = true
		e.ExecutionID = running
	}
	e.Result.Output = body
	e.Result.ExitCode = exit
	if exit != nil && *exit != 0 {
		e.Result.Status = ToolStatusError
	}
}
