package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	transcriptTypeMessage         = "message"
	codexTypeResponseItem         = "response_item"
	codexTypeEventMsg             = "event_msg"
	codexTypeFunctionCall         = "function_call"
	codexTypeFunctionCallOutput   = "function_call_output"
	codexTypeCustomToolCall       = "custom_tool_call"
	codexTypeCustomToolCallOutput = "custom_tool_call_output"
	codexTypeReasoning            = "reasoning"
	codexTypeSessionMeta          = "session_meta"
	codexTypeTurnContext          = "turn_context"
	codexTypeInputText            = "input_text"
	codexTypeOutputText           = "output_text"
	codexTypeAgentMessage         = "agent_message"
)

// isCodexFormat checks whether JSONL content uses the Codex format.
func isCodexFormat(content []byte) bool {
	scanner := bufio.NewScanner(bytes.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &probe) != nil {
			continue
		}
		switch probe.Type {
		case codexTypeSessionMeta, codexTypeResponseItem, codexTypeEventMsg, codexTypeTurnContext:
			return true
		default:
			return false
		}
	}
	if scanner.Err() != nil {
		return false
	}
	return false
}

// codexLine is the raw parsed form of one Codex JSONL line.
type codexLine struct {
	Timestamp json.RawMessage `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// ts returns the timestamp string, or "" when absent or not a string.
func (cl codexLine) ts() string {
	var s string
	if json.Unmarshal(cl.Timestamp, &s) != nil {
		return ""
	}
	return s
}

// codexPayload captures the common fields across Codex payload types.
type codexPayload struct {
	Author struct {
		Role string `json:"role"`
	} `json:"author"`
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Phase     string          `json:"phase"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	CallID    string          `json:"call_id"`
	Output    string          `json:"output"`
	Namespace string          `json:"namespace"`
}

// compactCodex converts a Codex JSONL transcript into the compact format:
// through its items when it takes the item path (compactCodexItems), else
// through its response_items (compactCodexResponse).
func compactCodex(content []byte, opts Options) ([]byte, error) {
	if hasCodexItems(content) {
		return compactCodexItems(content, opts)
	}
	return compactCodexResponse(content, opts)
}

// compactCodexResponse converts a response_item rollout by folding a
// CodexResponseRolloutAdapter's records, so checkpoints and live streams
// share one path. Each assistant line is one model call: the items since the
// previous call closed, with the usage of the token_count event that closed
// it.
//
// With StartLine, counters are cumulative for the whole session, so the
// skipped prefix seeds the usage baseline, and the result is the lines of
// the messages started from StartLine on. The last message before StartLine
// is part of the slice when the slice changes it (its outputs or closing
// snapshot arrive after it); reaching further back would repeat earlier
// calls and their usage. The slice is cut as the whole-file converter cut
// it: knowing from the start whether the rollout has snapshots and which
// threads its spawns started.
func compactCodexResponse(content []byte, opts Options) ([]byte, error) {
	a := NewCodexResponseRolloutAdapter()
	f := NewFolder(opts)
	apply := func(records []Record) error {
		if _, err := f.Apply(records); err != nil {
			return fmt.Errorf("folding codex transcript records: %w", err)
		}
		return nil
	}
	if opts.StartLine <= 0 {
		if err := apply(append(a.Feed(content), a.Flush()...)); err != nil {
			return nil, err
		}
		return nonNilBytes(f.Lines()), nil
	}
	rest := SliceFromLine(content, opts.StartLine)
	if rest == nil {
		return []byte{}, nil
	}
	a.preset(codexRolloutHasSnapshots(content), codexSubagentThreads(content))
	if err := apply(a.Feed(content[:len(content)-len(rest)])); err != nil {
		return nil, err
	}
	// Every message, an empty call included, is in f.msgs from its first
	// record, in order, as the whole-file converter's entries were.
	start := len(f.msgs)
	var last []byte
	if start > 0 {
		last, _ = f.line(f.msgs[start-1])
	}
	if err := apply(append(a.Feed(rest), a.Flush()...)); err != nil {
		return nil, err
	}
	if start > 0 {
		if now, _ := f.line(f.msgs[start-1]); !bytes.Equal(last, now) {
			start--
		}
	}
	out := []byte{}
	for _, m := range f.msgs[start:] {
		if line, ok := f.line(m); ok {
			out = append(out, line...)
			out = append(out, '\n')
		}
	}
	return out, nil
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

func codexTSJSON(ts string) json.RawMessage {
	if ts == "" {
		return nil
	}
	return mustJSON(ts)
}

// codexSubagentThreads maps each spawn_agent call ID to the thread of the
// subagent it started, from item_completed SubAgentActivity events.
func codexSubagentThreads(content []byte) map[string]string {
	if !bytes.Contains(content, []byte(`"SubAgentActivity"`)) {
		return nil
	}
	threads := make(map[string]string)
	reader := bufio.NewReader(bytes.NewReader(content))
	for {
		lineBytes, err := reader.ReadBytes('\n')
		if id, thread, ok := codexSubagentStart(lineBytes); ok {
			threads[id] = thread
		}
		if err != nil {
			break
		}
	}
	return threads
}

// codexSubagentStart reads an item_completed SubAgentActivity event of kind
// "started": the spawn_agent call ID it names (the item's ID) and the thread
// of the subagent it started.
func codexSubagentStart(lineBytes []byte) (id, thread string, ok bool) {
	if !bytes.Contains(lineBytes, []byte(`"SubAgentActivity"`)) {
		return "", "", false
	}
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
	if json.Unmarshal(lineBytes, &line) != nil || line.Type != codexTypeEventMsg ||
		line.Payload.Type != "item_completed" || line.Payload.Item.Type != "SubAgentActivity" ||
		line.Payload.Item.Kind != "started" || line.Payload.Item.ID == "" || line.Payload.Item.AgentThreadID == "" {
		return "", "", false
	}
	return line.Payload.Item.ID, line.Payload.Item.AgentThreadID, true
}

// isCodexTokenCountLine checks if a codexLine is an event_msg with token_count payload.
func isCodexTokenCountLine(cl codexLine) bool {
	if cl.Type != codexTypeEventMsg {
		return false
	}
	var p struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(cl.Payload, &p) == nil && p.Type == "token_count"
}

// codexRoleDeveloper is the role of the messages Codex adds to the model's
// context itself, among them the context a hook returned.
const codexRoleDeveloper = "developer"

// codexTurnAnchor reads the turn anchor from a response_item payload: a
// developer message, the form in which Codex stores the context a hook added,
// with an input_text part that starts with an anchor; the first such part
// wins, as with Claude Code's content strings. It also returns the message's
// ID, empty when it has none.
func codexTurnAnchor(payload json.RawMessage) (TurnAnchor, string, bool) {
	var p struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		ID      string `json:"id"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(payload, &p) != nil || p.Type != transcriptTypeMessage || p.Role != codexRoleDeveloper {
		return TurnAnchor{}, "", false
	}
	for _, part := range p.Content {
		if part.Type != codexTypeInputText {
			continue
		}
		if a, ok := ParseTurnAnchor(part.Text); ok {
			return a, p.ID, true
		}
	}
	return TurnAnchor{}, "", false
}

// codexUserText extracts the actual user prompt text from a Codex user message,
// dropping system-injected content (AGENTS.md, environment_context, permissions,
// turn_aborted, etc.).
func codexUserText(raw json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}

	var parts []string
	for _, b := range blocks {
		if b.Type == codexTypeInputText {
			parts = append(parts, b.Text)
		}
	}
	return codexUserPartsText(parts)
}

// codexUserPartsText is the user prompt of a Codex user message's text parts:
// system-injected parts dropped, IDE context tags stripped, and the non-empty
// rest joined by blank lines.
func codexUserPartsText(parts []string) string {
	var texts []string
	for _, p := range parts {
		if isCodexSystemContent(p) {
			continue
		}
		if stripped := StripIDEContextTags(p); stripped != "" {
			texts = append(texts, stripped)
		}
	}
	return strings.Join(texts, "\n\n")
}

// isCodexSystemContent returns true for content blocks that are system-injected
// rather than user-authored. The prefix list is shared with the session-title and
// turn-counting paths (IsInjectedPrompt) so the two cannot drift.
func isCodexSystemContent(text string) bool {
	return IsInjectedPrompt(text)
}

// codexAssistantText extracts text from a Codex assistant message content array.
func codexAssistantText(raw json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var texts []string
	for _, b := range blocks {
		if (b.Type == codexTypeOutputText || b.Type == codexTypeInputText) && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// codexToolUseBlock builds a compact tool_use content block from a function_call.
func codexToolUseBlock(p codexPayload) map[string]json.RawMessage {
	block := map[string]json.RawMessage{
		"type": mustJSON(ContentTypeToolUse),
		"name": mustJSON(p.Name),
	}
	if p.CallID != "" {
		block["id"] = mustJSON(p.CallID)
	}

	// Parse the arguments JSON string into a raw object for the "input" field.
	var args json.RawMessage
	if json.Unmarshal([]byte(p.Arguments), &args) == nil {
		block["input"] = args
	}

	return block
}

// isCodexBuiltinTool reports whether a function call is one of the agent's
// own tools rather than an MCP or other namespaced tool. Codex names MCP tools
// "server__tool" (later "mcp__server__tool"), and newer versions put the
// server in a separate namespace ("mcp__server") next to a bare name. Those
// tools return their own schemas, so their output is never read as a Codex
// exec envelope.
func isCodexBuiltinTool(name, namespace string) bool {
	return namespace == "" && !strings.Contains(name, "__")
}

// unwrapCodexExecOutput reads the exit code out of the JSON envelope older
// Codex shell tools (and forks built on them, such as Sarvam Code, which wrap
// every built-in tool's result) write as a function_call_output:
// {"output":"...","metadata":{"exit_code":N,...}}. The envelope's output
// becomes the result's output, and a non-zero exit code marks the call failed.
// Only an object whose keys are exactly "output" (a string) and "metadata"
// (an object with an integer "exit_code"), matched case-sensitively, is
// unwrapped; any other output is left as it is.
func unwrapCodexExecOutput(entry *toolResultEntry) {
	if !strings.HasPrefix(entry.output, "{") {
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(entry.output), &fields) != nil || len(fields) != 2 {
		return
	}
	var output *string
	var metadata map[string]json.RawMessage
	var exitCode *int
	if json.Unmarshal(fields["output"], &output) != nil || output == nil ||
		json.Unmarshal(fields["metadata"], &metadata) != nil ||
		json.Unmarshal(metadata["exit_code"], &exitCode) != nil || exitCode == nil {
		return
	}
	entry.output = *output
	entry.exitCode = exitCode
	entry.isError = *exitCode != 0
}

// codexToolOutputText extracts the output text from a tool call output payload.
// For function_call_output, the output field is a plain string.
// For custom_tool_call_output, it is an object {"type":"text","text":"..."}.
func codexToolOutputText(payload json.RawMessage, outputType string) string {
	if outputType == codexTypeCustomToolCallOutput {
		return codexCustomOutputText(payload)
	}
	var p codexPayload
	if json.Unmarshal(payload, &p) == nil {
		return p.Output
	}
	return ""
}

// codexCallIDAndType extracts just the type and call_id from a payload without
// failing on fields with unexpected types (e.g., custom_tool_call_output has an
// object "output" field that can't unmarshal into codexPayload.Output string).
func codexCallIDAndType(payload json.RawMessage) (callID, typ string) {
	var p struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
	}
	if json.Unmarshal(payload, &p) == nil {
		return p.CallID, p.Type
	}
	return "", ""
}

// codexCustomToolUseBlock builds a tool_use block from a custom_tool_call payload.
// Unlike function_call, the input is plain text (e.g., apply_patch content) rather
// than a JSON arguments string.
func codexCustomToolUseBlock(p codexPayload) map[string]json.RawMessage {
	block := map[string]json.RawMessage{
		"type": mustJSON(ContentTypeToolUse),
		"name": mustJSON(p.Name),
	}
	if p.CallID != "" {
		block["id"] = mustJSON(p.CallID)
	}
	if p.Input != "" {
		if inputJSON, err := json.Marshal(map[string]string{"input": p.Input}); err == nil {
			block["input"] = inputJSON
		}
	}
	return block
}

// codexCustomOutputText extracts the output text from a custom_tool_call_output payload.
// The output field may be a string, a text block, or an array of text blocks.
func codexCustomOutputText(payload json.RawMessage) string {
	var p struct {
		Output json.RawMessage `json:"output"`
	}
	if json.Unmarshal(payload, &p) != nil || p.Output == nil {
		return ""
	}
	// Try as plain string first (for forward compatibility).
	var s string
	if json.Unmarshal(p.Output, &s) == nil {
		return s
	}
	// Try as object with "text" field.
	var obj struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(p.Output, &obj) == nil {
		if obj.Type == "text" {
			return obj.Text
		}
		return ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(p.Output, &blocks) == nil {
		var texts []string
		for _, block := range blocks {
			if block.Type == "text" && block.Text != "" {
				texts = append(texts, block.Text)
			}
		}
		return strings.Join(texts, "\n\n")
	}
	return ""
}

// mustJSON marshals v to JSON, panicking on error (only used for simple types).
func mustJSON(v interface{}) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("compact: mustJSON: %v", err))
	}
	return b
}

// codexBuildContent builds the compact content array from assistant text and
// optional tool_use blocks.
func codexBuildContent(text string, toolBlocks []map[string]json.RawMessage) json.RawMessage {
	content := []map[string]json.RawMessage{}

	if text != "" {
		content = append(content, map[string]json.RawMessage{
			"type": mustJSON(ContentTypeText),
			"text": mustJSON(text),
		})
	}
	content = append(content, toolBlocks...)

	b, err := json.Marshal(content)
	if err != nil {
		return nil
	}
	return b
}
