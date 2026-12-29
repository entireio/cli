package transcript

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// --- Grok Build format support ---
//
// Grok keeps two files per session. updates.jsonl, which Entire stores, is a
// stream of JSON-RPC notifications whose payload sits at params.update.
// chat_history.jsonl holds the model-facing messages; checkpoints written
// through the external entire-agent-grok plugin contain that one, so both are
// read. The content, never a file name, decides which is which.

// GrokUpdate is one entry of a Grok updates.jsonl.
type GrokUpdate struct {
	Kind string `json:"sessionUpdate"`
	// Content is one block on a message chunk and an array on a tool update.
	Content json.RawMessage `json:"content"`

	ToolCallID string          `json:"toolCallId"`
	Status     string          `json:"status"`
	ToolKind   string          `json:"kind"`
	Title      string          `json:"title"`
	Locations  []GrokPath      `json:"locations"`
	RawInput   json.RawMessage `json:"rawInput"`
	RawOutput  json.RawMessage `json:"rawOutput"`
	Meta       struct {
		ModelID     string `json:"modelId"`
		PromptIndex *int   `json:"promptIndex"`
		Tool        struct {
			Name string `json:"name"`
		} `json:"x.ai/tool"`
	} `json:"_meta"`

	Usage *GrokUsage `json:"usage"`
}

// GrokPath is a file a tool call touched.
type GrokPath struct {
	Path string `json:"path"`
}

// GrokUsage is the usage of one turn. InputTokens includes the cache shares
// and OutputTokens the reasoning.
type GrokUsage struct {
	InputTokens         int `json:"inputTokens"`
	OutputTokens        int `json:"outputTokens"`
	CachedReadTokens    int `json:"cachedReadTokens"`
	CacheCreationTokens int `json:"cacheCreationTokens"`
	ReasoningTokens     int `json:"reasoningTokens"`
	ModelCalls          int `json:"modelCalls"`
}

// Kinds of GrokUpdate that Entire reads.
const (
	GrokUserChunk      = "user_message_chunk"
	GrokAssistantChunk = "agent_message_chunk"
	GrokToolCall       = "tool_call"
	GrokToolUpdate     = "tool_call_update"
	GrokTurnCompleted  = "turn_completed"

	grokStatusCompleted = "completed"
	grokStatusFailed    = "failed"
)

// ParseGrokUpdate parses a line of updates.jsonl, returning the update and its
// Unix timestamp. ok is false for a line of any other shape.
func ParseGrokUpdate(line []byte) (update GrokUpdate, timestamp int64, ok bool) {
	var envelope struct {
		Timestamp int64 `json:"timestamp"`
		Params    struct {
			Update GrokUpdate `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &envelope) != nil || envelope.Params.Update.Kind == "" {
		return GrokUpdate{}, 0, false
	}
	return envelope.Params.Update, envelope.Timestamp, true
}

// ChangedFiles returns the files a finished edit changed. Tools that only read
// report locations too, so those count only for a tool that writes.
func (u GrokUpdate) ChangedFiles() []string {
	if u.Kind != GrokToolUpdate || u.Status != grokStatusCompleted {
		return nil
	}
	var files []string
	for _, block := range u.blocks() {
		if block.Type == "diff" && block.Path != "" {
			files = append(files, block.Path)
		}
	}
	if len(files) > 0 {
		return files
	}
	switch u.ToolKind {
	case "edit", "delete", "move":
		for _, location := range u.Locations {
			if location.Path != "" {
				files = append(files, location.Path)
			}
		}
	}
	return files
}

type grokBlock struct {
	Type    string `json:"type"`
	Path    string `json:"path"`
	Text    string `json:"text"`
	Content struct {
		Text string `json:"text"`
	} `json:"content"`
}

func (u GrokUpdate) blocks() []grokBlock {
	var blocks []grokBlock
	if json.Unmarshal(u.Content, &blocks) != nil {
		return nil
	}
	return blocks
}

func (u GrokUpdate) chunkText() string {
	var block grokBlock
	if json.Unmarshal(u.Content, &block) != nil {
		return ""
	}
	return block.Text
}

// toolResult returns what the tool reported to the model.
func (u GrokUpdate) toolResult() toolResultEntry {
	result := toolResultEntry{toolUseID: u.ToolCallID, isError: u.Status == grokStatusFailed}
	var raw struct {
		Output       string `json:"output_for_prompt"`
		ExitCode     *int   `json:"exit_code"`
		MatchCount   int    `json:"match_count"`
		EditsApplied struct {
			Output string `json:"tool_output_for_prompt_concise"`
		} `json:"EditsApplied"`
		Content struct {
			Content string `json:"content"`
		} `json:"Content"`
	}
	if json.Unmarshal(u.RawOutput, &raw) == nil {
		result.exitCode, result.matchCount = raw.ExitCode, raw.MatchCount
		for _, output := range []string{raw.Output, raw.EditsApplied.Output, raw.Content.Content} {
			if output != "" {
				result.output = output
				return result
			}
		}
	}
	var texts []string
	for _, block := range u.blocks() {
		if block.Content.Text != "" {
			texts = append(texts, block.Content.Text)
		}
	}
	result.output = strings.Join(texts, "\n")
	return result
}

// GrokHistoryMessage is one line of a Grok chat_history.jsonl.
type GrokHistoryMessage struct {
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
	// PromptIndex is set only on what the user typed, not on context Grok
	// adds in the user role.
	PromptIndex     *int   `json:"prompt_index"`
	SyntheticReason string `json:"synthetic_reason"`
	ModelID         string `json:"model_id"`
	ToolCallID      string `json:"tool_call_id"`
	ToolCalls       []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"tool_calls"`
}

func (m GrokHistoryMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var blocks []grokBlock
	if json.Unmarshal(m.Content, &blocks) != nil {
		return ""
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n")
}

var grokUserQuery = regexp.MustCompile(`(?s)<user_query>\s*(.*?)\s*</user_query>`)

// UnwrapGrokPrompt returns what the user typed, without the <user_query>
// wrapper Grok can put around it.
func UnwrapGrokPrompt(text string) string {
	if match := grokUserQuery.FindStringSubmatch(text); match != nil {
		return match[1]
	}
	return strings.TrimSpace(text)
}

// prompt returns what the user typed, or "" for context Grok added.
func (m GrokHistoryMessage) prompt() string {
	if m.Type != TypeUser || m.SyntheticReason != "" {
		return ""
	}
	text := m.text()
	if m.PromptIndex == nil && !grokUserQuery.MatchString(text) {
		return ""
	}
	return UnwrapGrokPrompt(text)
}

// IsGrokHistory reports whether content is a chat_history.jsonl rather than an
// updates.jsonl. A slice may start with a cut line, so the first line that
// parses as either decides.
func IsGrokHistory(content []byte) bool {
	for line := range bytes.SplitSeq(content, []byte{'\n'}) {
		if _, _, ok := ParseGrokUpdate(line); ok {
			return false
		}
		var message GrokHistoryMessage
		if json.Unmarshal(line, &message) == nil && message.Type != "" {
			return true
		}
	}
	return false
}

// isGrokUpdates reports whether content is an updates.jsonl. A
// chat_history.jsonl is too close to Claude-style JSONL to detect; for that one
// Options.Agent decides.
func isGrokUpdates(content []byte) bool {
	for line := range bytes.SplitSeq(content, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		_, _, ok := ParseGrokUpdate(line)
		return ok
	}
	return false
}

// GrokPrompts returns the prompts in content, either format.
func GrokPrompts(content []byte) []string {
	var prompts []string
	for _, line := range grokLines(content) {
		if line.kind == TypeUser {
			prompts = append(prompts, line.text())
		}
	}
	return prompts
}

// compactGrok converts either Grok format into the compact format.
func compactGrok(content []byte, opts Options) []byte {
	var out []byte
	for _, line := range grokLines(content) {
		if compact, ok := line.compact(opts); ok {
			appendLine(&out, compact)
		}
	}
	return out
}

// grokLine is one compact line being assembled.
type grokLine struct {
	kind   string
	ts     int64
	blocks []grokOutBlock
	usage  *CallUsage
}

type grokOutBlock struct {
	Type   string          `json:"type,omitempty"`
	Text   string          `json:"text,omitempty"`
	ID     string          `json:"id,omitempty"`
	Name   string          `json:"name,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Result *ToolResult     `json:"result,omitempty"`
}

func (l *grokLine) text() string {
	var sb strings.Builder
	for _, block := range l.blocks {
		sb.WriteString(block.Text)
	}
	return sb.String()
}

func (l *grokLine) compact(opts Options) (transcriptLine, bool) {
	content, err := json.Marshal(l.blocks)
	if err != nil {
		return transcriptLine{}, false
	}
	line := newTranscriptLine(opts)
	line.Type, line.Content = l.kind, content
	if l.ts > 0 {
		if ts, err := json.Marshal(time.Unix(l.ts, 0).UTC().Format(time.RFC3339)); err == nil {
			line.TS = ts
		}
	}
	if l.usage != nil {
		applyCallUsage(&line, l.usage)
	}
	return line, true
}

// grokBuilder assembles lines. A line holds one message: the text the model
// wrote and the tool calls it made after it.
type grokBuilder struct {
	lines []*grokLine
	// calls finds a tool call's block for its result.
	calls map[string]*grokOutBlockRef
	// chunk is the kind of the last entry, which the next chunk continues.
	chunk string
	// prompt is the index of the last prompt; a new one starts a new line.
	prompt int
	model  string
}

type grokOutBlockRef struct {
	line  *grokLine
	index int
}

func grokLines(content []byte) []*grokLine {
	b := &grokBuilder{calls: map[string]*grokOutBlockRef{}}
	history := IsGrokHistory(content)
	for raw := range bytes.SplitSeq(content, []byte{'\n'}) {
		if history {
			var message GrokHistoryMessage
			if json.Unmarshal(raw, &message) == nil {
				b.addMessage(message)
			}
		} else if update, ts, ok := ParseGrokUpdate(raw); ok {
			b.addUpdate(update, ts)
		}
	}
	return b.lines
}

func (b *grokBuilder) add(line *grokLine) *grokLine {
	b.lines = append(b.lines, line)
	return line
}

// assistant returns the line a new block of the model's message belongs to.
func (b *grokBuilder) assistant(ts int64) *grokLine {
	if n := len(b.lines); n > 0 && b.lines[n-1].kind == TypeAssistant && b.lines[n-1].usage == nil {
		return b.lines[n-1]
	}
	return b.add(&grokLine{kind: TypeAssistant, ts: ts})
}

func (b *grokBuilder) addUpdate(u GrokUpdate, ts int64) {
	if u.Meta.ModelID != "" {
		b.model = u.Meta.ModelID
	}
	previous := b.chunk
	if index := u.Meta.PromptIndex; index != nil && *index != b.prompt {
		b.prompt, previous = *index, ""
	}
	switch u.Kind {
	case GrokUserChunk, GrokAssistantChunk:
		if b.addText(u, ts, previous == u.Kind) {
			b.chunk = u.Kind
		} else if previous != u.Kind {
			b.chunk = "" // an image: text after it has no line to continue
		}
	case GrokToolCall:
		b.chunk = u.Kind
		name := u.Meta.Tool.Name
		if name == "" {
			name = u.Title
		}
		b.addCall(ts, u.ToolCallID, name, u.RawInput)
	case GrokToolUpdate:
		if u.Status == grokStatusCompleted || u.Status == grokStatusFailed {
			b.setResult(u.toolResult())
		}
	case GrokTurnCompleted:
		b.chunk = u.Kind
		if n := len(b.lines); u.Usage != nil && n > 0 && b.lines[n-1].kind == TypeAssistant {
			b.lines[n-1].usage = &CallUsage{
				Model:            b.model,
				InputTokens:      int64(max(u.Usage.InputTokens-u.Usage.CachedReadTokens-u.Usage.CacheCreationTokens, 0)),
				OutputTokens:     int64(u.Usage.OutputTokens),
				CacheReadTokens:  int64(u.Usage.CachedReadTokens),
				CacheWriteTokens: int64(u.Usage.CacheCreationTokens),
				ReasoningTokens:  int64(u.Usage.ReasoningTokens),
			}
		}
	}
}

// addText adds a chunk of a message, joining it to the chunk it continues.
// False means the chunk has no text.
func (b *grokBuilder) addText(u GrokUpdate, ts int64, continues bool) bool {
	text := u.chunkText()
	if text == "" {
		return false
	}
	if n := len(b.lines); continues && n > 0 {
		blocks := b.lines[n-1].blocks
		blocks[len(blocks)-1].Text += text
		return true
	}
	if u.Kind == GrokUserChunk {
		b.add(&grokLine{kind: TypeUser, ts: ts, blocks: []grokOutBlock{{Text: text}}})
		return true
	}
	// Text after a tool call is the model's next message.
	b.add(&grokLine{kind: TypeAssistant, ts: ts, blocks: []grokOutBlock{{Type: ContentTypeText, Text: text}}})
	return true
}

func (b *grokBuilder) addCall(ts int64, id, name string, input json.RawMessage) {
	line := b.assistant(ts)
	line.blocks = append(line.blocks, grokOutBlock{Type: ContentTypeToolUse, ID: id, Name: name, Input: input})
	b.calls[id] = &grokOutBlockRef{line: line, index: len(line.blocks) - 1}
}

// setResult adds a result to its call. A slice can start after the call; its
// result is then dropped, as for the other formats.
func (b *grokBuilder) setResult(result toolResultEntry) {
	if call := b.calls[result.toolUseID]; call != nil {
		call.line.blocks[call.index].Result = toolResult(result)
	}
}

func (b *grokBuilder) addMessage(m GrokHistoryMessage) {
	switch m.Type {
	case TypeUser:
		if prompt := m.prompt(); prompt != "" {
			b.add(&grokLine{kind: TypeUser, blocks: []grokOutBlock{{Text: prompt}}})
		}
	case TypeAssistant:
		line := &grokLine{kind: TypeAssistant}
		if text := m.text(); text != "" {
			line.blocks = append(line.blocks, grokOutBlock{Type: ContentTypeText, Text: text})
		}
		for _, call := range m.ToolCalls {
			input := json.RawMessage(call.Arguments)
			if !json.Valid(input) {
				input = nil
			}
			line.blocks = append(line.blocks, grokOutBlock{Type: ContentTypeToolUse, ID: call.ID, Name: call.Name, Input: input})
			b.calls[call.ID] = &grokOutBlockRef{line: line, index: len(line.blocks) - 1}
		}
		if len(line.blocks) > 0 {
			b.add(line)
		}
	case "tool_result":
		b.setResult(toolResultEntry{toolUseID: m.ToolCallID, output: m.text()})
	}
}

// GrokHistoryChangedFiles returns the files a chat_history.jsonl's tool calls
// edited. Only those tools take the text to write.
func GrokHistoryChangedFiles(content []byte) []string {
	var files []string
	for line := range bytes.SplitSeq(content, []byte{'\n'}) {
		var message GrokHistoryMessage
		if json.Unmarshal(line, &message) != nil {
			continue
		}
		for _, call := range message.ToolCalls {
			var args struct {
				FilePath string  `json:"file_path"`
				NewText  *string `json:"new_string"`
				Contents *string `json:"contents"`
			}
			if json.Unmarshal([]byte(call.Arguments), &args) == nil && args.FilePath != "" &&
				(args.NewText != nil || args.Contents != nil) {
				files = append(files, args.FilePath)
			}
		}
	}
	return files
}
