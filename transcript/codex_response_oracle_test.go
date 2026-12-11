package transcript

// This file preserves the response_item converter that Convert used for
// Codex rollouts before it became "CodexResponseRolloutAdapter, then fold".
// It is the byte-for-byte oracle for the equivalence tests in
// codex_response_adapter_test.go. Do not edit it to match new behavior.
//
// Intentional divergences, which the tests allow or avoid:
//   - A usage-only call (usage, no text or tools) prints "content":null where
//     this printed "content":[], which the fold hides.
//   - A SubAgentActivity "started" adds its thread only to a spawn_agent
//     call's result, as the item path maps "started" to spawn_agent only;
//     this added it to any call with that ID, wherever it was read.
//   - A second function_call with the same call_id replaces the first's
//     slot, so a SubAgentActivity read after it no longer reaches the first
//     call's result; this applied the thread to both. Codex never writes a
//     call_id twice.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// legacyCodexCall accumulates the items of one model call. Its usage arrives with
// the token_count event that closes it.
type legacyCodexCall struct {
	ts    string
	text  string
	tools []map[string]json.RawMessage
	usage *CallUsage
}

// legacyCodexEntry is one output line: a user or anchor line, or an assistant call
// rendered once the whole transcript has been read so late tool outputs can
// land.
type legacyCodexEntry struct {
	line transcriptLine
	call *legacyCodexCall
}

type legacyCodexToolSlot struct {
	call       *legacyCodexCall
	block      map[string]json.RawMessage
	outputType string
	name       string
	namespace  string
}

type legacyCodexConverter struct {
	base    transcriptLine
	tracker *codexUsageTracker
	// snapshots is true when the transcript has a usable total_token_usage
	// snapshot. Calls then end only at a snapshot or user line; otherwise a
	// tool output also ends its call.
	snapshots bool
	model     string
	entries   []legacyCodexEntry
	open      *legacyCodexCall
	tools     map[string]legacyCodexToolSlot
	// subagents maps spawn_agent call IDs to the launched subagent's thread.
	subagents map[string]string
}

// legacyCompactCodexResponse is compactCodex as it was: the item path, or the
// whole-file response_item converter.
func legacyCompactCodexResponse(content []byte, opts Options) ([]byte, error) {
	if hasCodexItems(content) {
		return compactCodexItems(content, opts)
	}
	full := content
	if opts.StartLine > 0 {
		content = SliceFromLine(full, opts.StartLine)
		if content == nil {
			return []byte{}, nil
		}
	}

	lines, err := legacyParseCodexLines(content)
	if err != nil {
		return nil, err
	}
	var prefix []codexLine
	if opts.StartLine > 0 {
		if prefix, err = legacyParseCodexLines(full[:len(full)-len(content)]); err != nil {
			return nil, err
		}
	}

	c := &legacyCodexConverter{
		base:      newTranscriptLine(opts),
		tracker:   newCodexUsageTracker(),
		snapshots: legacyCodexHasSnapshots(prefix) || legacyCodexHasSnapshots(lines),
		tools:     map[string]legacyCodexToolSlot{},
		subagents: legacyCodexSubagentThreads(full),
	}
	// Counters are cumulative for the whole session, so the skipped prefix
	// seeds the usage baseline. The last line before StartLine is part of the
	// slice when the slice adds its outputs or closing snapshot; reaching
	// further back would repeat earlier calls and their usage.
	for _, cl := range prefix {
		c.consume(cl)
	}
	before := c.renderEntries()
	start := len(before)
	for _, cl := range lines {
		c.consume(cl)
	}
	after := c.renderEntries()
	if start > 0 && !bytes.Equal(before[start-1], after[start-1]) {
		start--
	}
	return bytes.Join(after[start:], nil), nil
}
func legacyCodexHasSnapshots(lines []codexLine) bool {
	for _, cl := range lines {
		if !isCodexTokenCountLine(cl) {
			continue
		}
		if _, ok := codexTokenCountTotal(cl.Payload); ok {
			return true
		}
	}
	return false
}
func (c *legacyCodexConverter) consume(cl codexLine) {
	switch {
	case cl.Type == codexTypeTurnContext:
		c.noteModel(cl.Payload)
	case isCodexTokenCountLine(cl):
		c.tokenCount(cl)
	default:
		c.responseItem(cl)
	}
}

func (c *legacyCodexConverter) noteModel(payload json.RawMessage) {
	var tc struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(payload, &tc) == nil && tc.Model != "" {
		c.model = tc.Model
	}
}

// openCall returns the call being accumulated, starting one if needed, and
// moves its timestamp to ts unless ts is empty.
func (c *legacyCodexConverter) openCall(ts string) *legacyCodexCall {
	if c.open == nil {
		c.open = &legacyCodexCall{}
		c.entries = append(c.entries, legacyCodexEntry{call: c.open})
	}
	if ts != "" {
		c.open.ts = ts
	}
	return c.open
}

// tokenCount attaches the usage delta of a new snapshot to the open call, else
// to a new empty call, and closes it. Repeated snapshots change nothing; once a
// counter decrease has halted usage, every snapshot closes the call without usage.
func (c *legacyCodexConverter) tokenCount(cl codexLine) {
	total, ok := codexTokenCountTotal(cl.Payload)
	if !ok {
		return
	}
	d, ok := c.tracker.next(total)
	switch {
	case ok:
		d.Model = c.model
		c.openCall(cl.ts()).usage = &d
	case c.tracker.stopped():
		if c.open != nil {
			c.openCall(cl.ts())
		}
	default:
		return
	}
	c.open = nil
}

func (c *legacyCodexConverter) responseItem(cl codexLine) {
	callID, typ := codexCallIDAndType(cl.Payload)
	switch typ {
	case codexTypeFunctionCallOutput, codexTypeCustomToolCallOutput:
		if slot, ok := c.tools[callID]; ok && slot.outputType == typ {
			entry := toolResultEntry{output: codexToolOutputText(cl.Payload, typ), agentID: c.subagents[callID]}
			if typ == codexTypeFunctionCallOutput && isCodexBuiltinTool(slot.name, slot.namespace) {
				unwrapCodexExecOutput(&entry)
			}
			slot.block["result"] = buildToolResult(entry)
			if !c.snapshots && c.open == slot.call {
				c.open = nil
			}
		}
		return
	case codexTypeReasoning:
		c.openCall(cl.ts())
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
			line := c.base
			line.Type = TypeAnchor
			line.TS = codexTSJSON(cl.ts())
			line.ID = id
			line.Content = anchorContent(a)
			c.entries = append(c.entries, legacyCodexEntry{line: line})
		}
	case p.Type == transcriptTypeMessage && p.Role == TypeUser:
		c.user(cl.ts(), codexUserText(p.Content))
	case (p.Type == transcriptTypeMessage && p.Role == TypeAssistant) ||
		(p.Type == codexTypeAgentMessage && p.Author.Role == TypeAssistant):
		text := codexAssistantText(p.Content)
		if text == "" {
			return
		}
		call := c.openCall(cl.ts())
		if call.text != "" {
			call.text += "\n\n"
		}
		call.text += text
	case p.Type == codexTypeFunctionCall:
		c.toolCall(cl.ts(), p, codexToolUseBlock(p), codexTypeFunctionCallOutput)
	case p.Type == codexTypeCustomToolCall:
		c.toolCall(cl.ts(), p, codexCustomToolUseBlock(p), codexTypeCustomToolCallOutput)
	}
}

func (c *legacyCodexConverter) toolCall(ts string, p codexPayload, block map[string]json.RawMessage, outputType string) {
	call := c.openCall(ts)
	call.tools = append(call.tools, block)
	if p.CallID != "" {
		c.tools[p.CallID] = legacyCodexToolSlot{call: call, block: block, outputType: outputType, name: p.Name, namespace: p.Namespace}
	}
}

func (c *legacyCodexConverter) user(ts, text string) {
	if text == "" {
		return
	}
	contentJSON, err := json.Marshal([]userTextBlock{{Text: text}})
	if err != nil {
		return
	}
	line := c.base
	line.Type = TypeUser
	line.TS = codexTSJSON(ts)
	line.Content = contentJSON
	c.open = nil
	c.entries = append(c.entries, legacyCodexEntry{line: line})
}

// renderEntries renders each entry to its output line, or to nothing for an
// empty call, so callers can compare entries before and after more input.
func (c *legacyCodexConverter) renderEntries() [][]byte {
	out := make([][]byte, len(c.entries))
	for i, e := range c.entries {
		if e.call == nil {
			appendLine(&out[i], e.line)
			continue
		}
		call := e.call
		if call.text == "" && len(call.tools) == 0 && call.usage == nil {
			continue
		}
		line := c.base
		line.Type = TypeAssistant
		line.TS = codexTSJSON(call.ts)
		line.Content = codexBuildContent(call.text, call.tools)
		if u := call.usage; u != nil {
			line.Model = u.Model
			line.InputTokens = u.InputTokens
			line.CacheReadTokens = u.CacheReadTokens
			line.OutputTokens = u.OutputTokens
			line.ReasoningTokens = u.ReasoningTokens
		}
		appendLine(&out[i], line)
	}
	return out
}

// legacyParseCodexLines reads all JSONL lines, keeping response_item,
// turn_context and token_count event_msg entries.
func legacyParseCodexLines(content []byte) ([]codexLine, error) {
	reader := bufio.NewReader(bytes.NewReader(content))
	var lines []codexLine

	for {
		lineBytes, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, fmt.Errorf("reading codex line: %w", err)
		}

		if len(bytes.TrimSpace(lineBytes)) > 0 {
			var cl codexLine
			if json.Unmarshal(lineBytes, &cl) == nil {
				if cl.Type == codexTypeResponseItem || cl.Type == codexTypeTurnContext || isCodexTokenCountLine(cl) {
					lines = append(lines, cl)
				}
			}
		}

		if err == io.EOF {
			break
		}
	}
	return lines, nil
}

// legacyCodexSubagentThreads maps each spawn_agent call ID to the thread of the
// subagent it started, from item_completed SubAgentActivity events.
func legacyCodexSubagentThreads(content []byte) map[string]string {
	if !bytes.Contains(content, []byte(`"SubAgentActivity"`)) {
		return nil
	}
	threads := make(map[string]string)
	reader := bufio.NewReader(bytes.NewReader(content))
	for {
		lineBytes, err := reader.ReadBytes('\n')
		if bytes.Contains(lineBytes, []byte(`"SubAgentActivity"`)) {
			var line struct {
				Type    string `json:"type"`
				Payload struct {
					Type string `json:"type"`
					Item struct {
						Type          string `json:"type"`
						Kind          string `json:"kind"`
						ID            string `json:"id"`
						AgentThreadID string `json:"agent_thread_id"`
					} `json:"item"`
				} `json:"payload"`
			}
			if json.Unmarshal(lineBytes, &line) == nil && line.Type == codexTypeEventMsg &&
				line.Payload.Type == "item_completed" && line.Payload.Item.Type == "SubAgentActivity" &&
				line.Payload.Item.Kind == "started" && line.Payload.Item.ID != "" && line.Payload.Item.AgentThreadID != "" {
				threads[line.Payload.Item.ID] = line.Payload.Item.AgentThreadID
			}
		}
		if err != nil {
			break
		}
	}
	return threads
}
