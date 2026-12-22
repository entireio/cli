package transcript

import (
	"bytes"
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
		seen:         make(map[codexDelivery]bool),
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
		}
	}
	return events.CodexRollout, true
}

type codexToolLog struct {
	CodexRollout

	calls      map[string]CodexToolEvent
	seen       map[codexDelivery]bool
	itemOutput map[string]string
}

type codexDelivery struct {
	id, output string
	running    bool
}

func (l *codexToolLog) records(line []byte, records []Record, running bool) {
	var header struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &header) != nil {
		return
	}
	for _, r := range records {
		if d := r.Usage; d != nil {
			l.Usage.InputTokens += d.InputTokens
			l.Usage.CacheReadTokens += d.CacheReadTokens
			l.Usage.OutputTokens += d.OutputTokens
			l.Usage.ReasoningTokens += d.ReasoningTokens
			l.Events = append(l.Events, CodexToolEvent{Timestamp: header.Timestamp, Usage: d})
		}
		switch {
		case r.Op == OpResult && r.Result != nil:
			l.deliver(header.Timestamp, r.ToolUseID, r.Result, running)
		case r.Role != TypeUser && bytes.Contains(r.Content, []byte(BlockToolUse)):
			var blocks []codexItemToolUse
			if json.Unmarshal(r.Content, &blocks) != nil {
				continue
			}
			for _, b := range blocks {
				if b.Type == BlockToolUse {
					l.issue(header.Timestamp, b)
				}
			}
		}
	}
}

func (l *codexToolLog) issue(ts string, b codexItemToolUse) {
	if _, ok := l.calls[b.ID]; ok && b.ID != "" {
		return
	}
	e := CodexToolEvent{Timestamp: ts, CallID: b.ID, Name: b.Name, Input: b.Input}
	switch b.Name {
	case "write_stdin", "functions.write_stdin", "wait", "functions.wait":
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

func (l *codexToolLog) deliver(ts, id string, r *ToolResult, partial bool) {
	call, ok := l.calls[id]
	if !ok {
		return
	}
	// The same output can be replayed, including a spawn result enriched
	// with a thread ID. A poll is a separate call even for identical text.
	key := codexDelivery{id: id, output: r.Output, running: partial}
	if l.seen[key] {
		return
	}
	l.seen[key] = true
	// Item outputs are cumulative, whereas exec_command polls are chunks.
	if call.Name == "Bash" {
		snapshot := r.Output
		r.Output = strings.TrimPrefix(snapshot, l.itemOutput[id])
		if partial {
			l.itemOutput[id] = snapshot
		} else {
			delete(l.itemOutput, id)
		}
	}
	e := CodexToolEvent{Timestamp: ts, CallID: id, ExecutionID: call.ExecutionID, Name: call.Name, Result: r, Partial: partial}
	switch e.Name {
	case "exec_command", "functions.exec_command", "write_stdin", "functions.write_stdin", "functions.exec", "functions.wait", "exec", "wait":
		e.execDelivery()
	}
	l.Events = append(l.Events, e)
}

// A native tool can report its process envelope as text. Only consume a
// recognized header ending at the output marker. Leave arbitrary command
// output (including lines resembling an exit status) untouched.
func (e *CodexToolEvent) execDelivery() {
	header, body, ok := strings.Cut(e.Result.Output, "\nOutput:\n")
	if !ok {
		// Codex can yield without a body. Do not treat plain program
		// output resembling an exit status as an envelope.
		header = strings.TrimSuffix(e.Result.Output, "\n")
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
	if running == "" && (!ok || (exit == nil && !complete)) {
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
