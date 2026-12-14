package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// CodexResponseRolloutAdapter turns a Codex rollout that takes the
// response_item path into transcript records as it grows. Convert's
// response_item path is this adapter's records folded, so folding every
// record from Feed and a final Flush reproduces Convert's output for the
// same bytes, usage and model included, and so does folding the records of
// any whole number of lines.
//
// Use it for a rollout decided item false (CodexItemRolloutDecider, or
// CodexItemRolloutDecided on the whole file), or still undecided once final:
// older Codex rollouts, and thread_spawn subagents' rollouts. An item-path
// rollout takes CodexRolloutAdapter.
//
// Every message is keyed by the line that started it, counted from 1 over
// every line fed, empty ones included: "codex-user:line-N" for a prompt,
// "codex-anchor:line-N" for a turn anchor, and "codex-call:line-N" for a
// model call. A consumer that resumes replays from line 1 with a fresh
// adapter. A final line without a newline is held until it completes, or
// until Flush.
//
// A model call is sent as an empty message when it opens, which the fold
// hides, so it keeps its place before an anchor that follows it, and is
// filled in as it grows. Its text leads its content as one block, which no
// record extends, so text that grows a call sends it whole again, once per
// Feed or Flush however many text items the chunk holds: when it closes or
// at the chunk's end, with the call's other changes in that chunk. Until
// the first usable total_token_usage snapshot a tool output ends its call;
// from then on only a snapshot or a prompt does. That snapshot regroups
// the calls read before it once: the adapter keeps those lines until then,
// replays them, drops the calls that merged into earlier ones and sends the
// others again. After it, it keeps only the open call's content, and per
// tool call its message and, for spawn_agent, its output, so a
// SubAgentActivity read after the output can add the subagent's thread to
// the result. Only a spawn_agent call's result takes a thread, as on the
// item path. A rollout with no usable total_token_usage snapshot keeps its
// lines and its calls' content for the adapter's lifetime; Codex writes
// totals in current rollouts, subagents' included.
type CodexResponseRolloutAdapter struct {
	lines lineSplitter
	line  int // lines consumed so far
	conv  *codexResponseConv
	// snapshots is whether a usable total_token_usage snapshot has been read.
	snapshots bool
	// kept are the lines read before it, replayed when it arrives; nil after.
	kept []codexKeptLine
	// threads maps spawn_agent call IDs to their subagents' threads.
	threads map[string]string
	// fixed are the call IDs whose thread preset took from the whole file;
	// the rollout's own SubAgentActivity lines don't change them.
	fixed map[string]bool
}

type codexKeptLine struct {
	n  int
	cl codexLine
}

// NewCodexResponseRolloutAdapter returns an adapter for a Codex
// response_item rollout, to be fed from its first line.
func NewCodexResponseRolloutAdapter() *CodexResponseRolloutAdapter {
	threads := map[string]string{}
	return &CodexResponseRolloutAdapter{conv: newCodexResponseConv(false, threads, true), threads: threads}
}

// Lines returns the number of source lines consumed so far: every
// newline-terminated line fed, including blank and skipped ones, plus a
// partial line once Flush has consumed it. A held partial line is not
// counted. Record keys use the same numbering.
func (a *CodexResponseRolloutAdapter) Lines() int {
	return a.line
}

// Feed consumes the next chunk of the rollout and returns the records of
// every line it completed. A trailing partial line is held until a later
// chunk completes it, or until Flush.
func (a *CodexResponseRolloutAdapter) Feed(chunk []byte) []Record {
	var out []Record
	a.lines.feed(chunk, func(line []byte) bool {
		out = append(out, a.consume(line)...)
		return true
	})
	return append(out, a.conv.settle()...)
}

// Flush treats a held partial line as complete. Call it only once the
// rollout is final; while Codex is still writing, a partial line is usually
// an unfinished write.
func (a *CodexResponseRolloutAdapter) Flush() []Record {
	line := a.lines.flush()
	if line == nil {
		return nil
	}
	return append(a.consume(line), a.conv.settle()...)
}

// preset sets what a whole-file conversion knows before reading the
// rollout: whether it has snapshots, and the subagents' threads, the last
// started activity of each call ID winning, as it did. Convert
// uses it to slice at StartLine as the whole-file converter did; a live
// stream never does.
func (a *CodexResponseRolloutAdapter) preset(snapshots bool, threads map[string]string) {
	a.fixed = make(map[string]bool, len(threads))
	for id, thread := range threads {
		a.threads[id] = thread
		a.fixed[id] = true
	}
	if snapshots {
		a.snapshots, a.kept = true, nil
		a.conv = newCodexResponseConv(true, a.threads, false)
	}
}

// consume reads one line and returns its records.
func (a *CodexResponseRolloutAdapter) consume(line []byte) []Record {
	a.line++
	n := a.line
	var records []Record
	if bytes.Contains(line, []byte(`"SubAgentActivity"`)) {
		if id, thread, ok := codexSubagentStart(line); ok && !a.fixed[id] {
			records = a.conv.subagent(id, thread)
		}
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return records
	}
	var cl codexLine
	if json.Unmarshal(line, &cl) != nil {
		return records
	}
	tokenCount := isCodexTokenCountLine(cl)
	if cl.Type != codexTypeResponseItem && cl.Type != codexTypeTurnContext && !tokenCount {
		return records
	}
	if !a.snapshots {
		if _, ok := codexTokenCountTotal(cl.Payload); tokenCount && ok {
			records = append(records, a.flip()...)
		} else {
			a.kept = append(a.kept, codexKeptLine{n: n, cl: cl})
		}
	}
	a.conv.consume(cl, n)
	return append(records, a.conv.take()...)
}

// flip switches to snapshot mode at the first usable snapshot: it replays
// the kept lines in that mode and returns the records that turn the calls
// sent so far into the replayed ones. Snapshot mode ends a call at fewer
// lines, so its calls are a subset of the ones sent, in the same order: a
// call that merged into an earlier one is dropped, and every other call is
// sent again whole. Users and anchors don't change.
func (a *CodexResponseRolloutAdapter) flip() []Record {
	old := a.conv
	fresh := newCodexResponseConv(true, a.threads, true)
	for _, k := range a.kept {
		fresh.consume(k.cl, k.n)
	}
	fresh.take()
	fresh.grown = nil
	keep := make(map[string]bool, len(fresh.calls))
	for _, call := range fresh.calls {
		keep[call.key] = true
	}
	var records []Record
	for _, call := range old.calls {
		if !keep[call.key] {
			records = append(records, Record{Op: OpDrop, ID: call.key})
		}
	}
	for _, call := range fresh.calls {
		call.grew = false
		records = append(records, call.message())
		if call != fresh.open {
			call.release()
		}
	}
	fresh.track, fresh.calls = false, nil
	a.conv, a.snapshots, a.kept = fresh, true, nil
	return records
}

// codexResponseSpawnAgent is the response_item name of the tool that starts
// a subagent; only its result carries the thread a SubAgentActivity names.
const codexResponseSpawnAgent = "spawn_agent"

// codexResponseConv is the response_item path's state: the open call, the
// tool calls whose outputs may still come, and the usage baseline.
type codexResponseConv struct {
	// snapshots is true when the rollout has a usable total_token_usage
	// snapshot. Calls then end only at a snapshot or user line; otherwise a
	// tool output also ends its call.
	snapshots bool
	tracker   *codexUsageTracker
	model     string
	threads   map[string]string
	open      *codexResponseCall
	slots     map[string]*codexResponseSlot
	// track keeps every call in calls, with its content, for a later
	// rebuild; otherwise a call's content is let go once it closes.
	track bool
	calls []*codexResponseCall
	// grown are the calls whose text grew since the last settle; each is
	// sent whole once, when it closes or at settle, and its other records
	// until then are left out, since that message carries them.
	grown []*codexResponseCall
	out   []Record
}

// codexResponseCall is one model call: the items since the previous call
// closed, with the usage of the token_count event that closed it.
type codexResponseCall struct {
	key string
	ts  string
	// texts are the call's text items, joined by blank lines into the
	// one text block that leads its content.
	texts []string
	tools []map[string]json.RawMessage
	usage *CallUsage
	// released is set once the call's content is let go; its tool slots
	// then update it with result records only.
	released bool
	// grew is set while the call's text has grown past what was sent.
	grew bool
}

// codexResponseSlot is a tool call whose output may still come.
type codexResponseSlot struct {
	call       *codexResponseCall
	index      int // the tool_use block's index in call.tools
	outputType string
	name       string
	namespace  string
	// spawn is the result read for a spawn_agent call, kept so a later
	// SubAgentActivity can add its thread.
	spawn *toolResultEntry
}

func newCodexResponseConv(snapshots bool, threads map[string]string, track bool) *codexResponseConv {
	return &codexResponseConv{
		snapshots: snapshots,
		tracker:   newCodexUsageTracker(),
		threads:   threads,
		slots:     map[string]*codexResponseSlot{},
		track:     track,
	}
}

// take returns the records of the lines consumed since the last take.
func (c *codexResponseConv) take() []Record {
	out := c.out
	c.out = nil
	return out
}

func (c *codexResponseConv) consume(cl codexLine, n int) {
	switch {
	case cl.Type == codexTypeTurnContext:
		var tc struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(cl.Payload, &tc) == nil && tc.Model != "" {
			c.model = tc.Model
		}
	case isCodexTokenCountLine(cl):
		c.tokenCount(cl, n)
	default:
		c.responseItem(cl, n)
	}
}

// openCall returns the call being accumulated, starting one keyed by line n
// if needed, and moves its timestamp to ts unless ts is empty. created and
// moved tell what changed.
func (c *codexResponseConv) openCall(ts string, n int) (call *codexResponseCall, created, moved bool) {
	if c.open == nil {
		c.open = &codexResponseCall{key: fmt.Sprintf("codex-call:line-%d", n)}
		if c.track {
			c.calls = append(c.calls, c.open)
		}
		created = true
	}
	if ts != "" && ts != c.open.ts {
		c.open.ts, moved = ts, true
	}
	return c.open, created, moved
}

func (c *codexResponseConv) closeOpen() {
	if c.open != nil && !c.track {
		c.send(c.open)
		c.open.release()
	}
	c.open = nil
}

// emit adds r to the records unless it targets a call whose text grew,
// which is sent whole later.
func (c *codexResponseConv) emit(call *codexResponseCall, r Record) {
	if !call.grew {
		c.out = append(c.out, r)
	}
}

// send sends call whole if its text grew since it was last sent.
func (c *codexResponseConv) send(call *codexResponseCall) {
	if call.grew {
		call.grew = false
		c.out = append(c.out, call.message())
	}
}

// settle sends the calls whose text grew whole, and returns the records
// not yet taken.
func (c *codexResponseConv) settle() []Record {
	for _, call := range c.grown {
		c.send(call)
	}
	c.grown = nil
	return c.take()
}

// tokenCount attaches the usage delta of a new snapshot to the open call, else
// to a new empty call, and closes it. Repeated snapshots change nothing; once a
// counter decrease has halted usage, every snapshot closes the call without usage.
func (c *codexResponseConv) tokenCount(cl codexLine, n int) {
	total, ok := codexTokenCountTotal(cl.Payload)
	if !ok {
		return
	}
	d, ok := c.tracker.next(total)
	switch {
	case ok:
		d.Model = c.model
		call, created, _ := c.openCall(cl.ts(), n)
		call.usage = &d
		usage := d
		if created || call.empty() {
			// A usage-only call prints "content":null.
			c.out = append(c.out, Record{Op: OpMessage, ID: call.key, Role: TypeAssistant, TS: codexTSJSON(call.ts), Usage: &usage})
		} else {
			c.emit(call, Record{Op: OpAppend, ID: call.key, TS: codexTSJSON(call.ts), Content: json.RawMessage(`[]`), Usage: &usage})
		}
	case c.tracker.stopped():
		if c.open != nil {
			if call, _, moved := c.openCall(cl.ts(), n); moved {
				c.emit(call, call.touch())
			}
		}
	default:
		return
	}
	c.closeOpen()
}

func (c *codexResponseConv) responseItem(cl codexLine, n int) {
	callID, typ := codexCallIDAndType(cl.Payload)
	switch typ {
	case codexTypeFunctionCallOutput, codexTypeCustomToolCallOutput:
		c.toolOutput(cl, callID, typ)
		return
	case codexTypeReasoning:
		call, created, moved := c.openCall(cl.ts(), n)
		switch {
		case created:
			c.out = append(c.out, call.message())
		case moved:
			c.emit(call, call.touch())
		}
		return
	}

	var p codexPayload
	if json.Unmarshal(cl.Payload, &p) != nil {
		return
	}
	switch {
	case p.Type == transcriptTypeMessage && p.Role == codexRoleDeveloper:
		// An anchor comes right after the user message, before the call it
		// starts opens, so it leaves the open call as it is.
		if a, id, ok := codexTurnAnchor(cl.Payload); ok {
			c.out = append(c.out, anchorRecord(fmt.Sprintf("codex-anchor:line-%d", n), id, codexTSJSON(cl.ts()), a))
		}
	case p.Type == transcriptTypeMessage && p.Role == TypeUser:
		c.user(cl.ts(), codexUserText(p.Content), n)
	case (p.Type == transcriptTypeMessage && p.Role == TypeAssistant) ||
		(p.Type == codexTypeAgentMessage && p.Author.Role == TypeAssistant):
		text := codexAssistantText(p.Content)
		if text == "" {
			return
		}
		call, created, _ := c.openCall(cl.ts(), n)
		call.texts = append(call.texts, text)
		if created {
			c.out = append(c.out, call.message())
		} else if !call.grew {
			// The text block leads the content, so no append can grow it:
			// the call is sent whole, once, when it closes or at settle.
			call.grew = true
			c.grown = append(c.grown, call)
		}
	case p.Type == codexTypeFunctionCall:
		c.toolCall(cl.ts(), n, p, codexToolUseBlock(p), codexTypeFunctionCallOutput)
	case p.Type == codexTypeCustomToolCall:
		c.toolCall(cl.ts(), n, p, codexCustomToolUseBlock(p), codexTypeCustomToolCallOutput)
	}
}

func (c *codexResponseConv) toolCall(ts string, n int, p codexPayload, block map[string]json.RawMessage, outputType string) {
	call, created, _ := c.openCall(ts, n)
	call.tools = append(call.tools, block)
	if p.CallID != "" {
		c.slots[p.CallID] = &codexResponseSlot{call: call, index: len(call.tools) - 1, outputType: outputType, name: p.Name, namespace: p.Namespace}
	}
	if created {
		c.out = append(c.out, call.message())
		return
	}
	if call.grew {
		return
	}
	add, err := json.Marshal([]map[string]json.RawMessage{block})
	if err != nil {
		c.out = append(c.out, call.message())
		return
	}
	c.out = append(c.out, Record{Op: OpAppend, ID: call.key, TS: codexTSJSON(call.ts), Content: add})
}

// toolOutput fills in the result of the tool call callID, if it is one of
// typ's kind.
func (c *codexResponseConv) toolOutput(cl codexLine, callID, typ string) {
	slot, ok := c.slots[callID]
	if !ok || slot.outputType != typ {
		return
	}
	entry := toolResultEntry{output: codexToolOutputText(cl.Payload, typ)}
	if typ == codexTypeFunctionCallOutput && isCodexBuiltinTool(slot.name, slot.namespace) {
		unwrapCodexExecOutput(&entry)
	}
	// Only a spawn_agent call starts a subagent, as on the item path.
	if slot.name == codexResponseSpawnAgent {
		entry.agentID = c.threads[callID]
		slot.spawn = &entry
	}
	c.setResult(slot, callID, entry)
	if !c.snapshots && c.open == slot.call {
		c.closeOpen()
	}
}

// subagent records that the spawn_agent call id started thread, and
// returns the records that add it to the call's result when its output was
// already read.
func (c *codexResponseConv) subagent(id, thread string) []Record {
	if c.threads[id] == thread {
		return nil
	}
	c.threads[id] = thread
	slot, ok := c.slots[id]
	if !ok || slot.spawn == nil {
		return nil
	}
	slot.spawn.agentID = thread
	c.setResult(slot, id, *slot.spawn)
	return c.take()
}

func (c *codexResponseConv) setResult(slot *codexResponseSlot, callID string, entry toolResultEntry) {
	if !slot.call.released {
		slot.call.tools[slot.index]["result"] = buildToolResult(entry)
	}
	c.emit(slot.call, Record{Op: OpResult, ID: slot.call.key, ToolUseID: callID, Result: toolResult(entry)})
}

func (c *codexResponseConv) user(ts, text string, n int) {
	if text == "" {
		return
	}
	contentJSON, err := json.Marshal([]userTextBlock{{Text: text}})
	if err != nil {
		return
	}
	c.closeOpen()
	c.out = append(c.out, Record{Op: OpMessage, ID: fmt.Sprintf("codex-user:line-%d", n), Role: TypeUser, TS: codexTSJSON(ts), Content: contentJSON})
}

func (call *codexResponseCall) empty() bool {
	return len(call.texts) == 0 && len(call.tools) == 0
}

// message is the record that sends the call whole. An empty call's content
// is [], which the fold hides, unless it has usage: a usage-only call has no
// content and prints "content":null.
func (call *codexResponseCall) message() Record {
	r := Record{Op: OpMessage, ID: call.key, Role: TypeAssistant, TS: codexTSJSON(call.ts)}
	switch {
	case !call.empty():
		r.Content = codexBuildContent(strings.Join(call.texts, "\n\n"), call.tools)
	case call.usage == nil:
		r.Content = json.RawMessage(`[]`)
	}
	if call.usage != nil {
		u := *call.usage
		r.Usage = &u
	}
	return r
}

// touch is the record that moves the call's timestamp and changes nothing
// else.
func (call *codexResponseCall) touch() Record {
	return Record{Op: OpAppend, ID: call.key, TS: codexTSJSON(call.ts), Content: json.RawMessage(`[]`)}
}

func (call *codexResponseCall) release() {
	call.texts, call.tools, call.released = nil, nil, true
}

// codexRolloutHasSnapshots reports whether content has a usable
// total_token_usage snapshot.
func codexRolloutHasSnapshots(content []byte) bool {
	for rest := content; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i+1], rest[i+1:]
		} else {
			rest = nil
		}
		if !bytes.Contains(line, []byte(`"token_count"`)) {
			continue
		}
		var cl codexLine
		if json.Unmarshal(line, &cl) != nil || !isCodexTokenCountLine(cl) {
			continue
		}
		if _, ok := codexTokenCountTotal(cl.Payload); ok {
			return true
		}
	}
	return false
}
