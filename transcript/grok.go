package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// --- Grok Build format support ---
//
// Grok 1 keeps two files per session. updates.jsonl, which Entire stores, is a
// stream of JSON-RPC notifications whose payload sits at params.update.
// chat_history.jsonl holds the model-facing messages; checkpoints written
// through the external entire-agent-grok plugin contain that one, so both are
// read. Grok 2 writes Cursor's transcript format instead (IsGrokAgentHost). The
// content, never a file name, decides which is which.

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

	// RewindTo is, on a rewind marker, the first prompt /rewind undid.
	RewindTo *int `json:"target_prompt_index"`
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

	grokRewind = "rewind_marker"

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
	if IsGrokAgentHost(content) {
		return false
	}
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

// IsGrokAgentHost reports whether content is a Grok 2 transcript: Cursor's line
// format, a message under a top-level role. Of the lines without a role, only
// the end-of-turn marker can come before one.
func IsGrokAgentHost(content []byte) bool {
	for line := range bytes.SplitSeq(content, []byte{'\n'}) {
		var entry struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Message json.RawMessage `json:"message"`
			Params  json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		if entry.Role != "" && len(entry.Message) > 0 {
			return true
		}
		if len(entry.Params) > 0 || (entry.Type != "" && entry.Type != "turn_ended") {
			return false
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

// GrokPrompts returns the prompts in content, either Grok 1 format. A prompt undone
// by /rewind was still typed, so it is included.
func GrokPrompts(content []byte) []string {
	var prompts []string
	for _, message := range readGrok(content).messages {
		if message.role == TypeUser {
			prompts = append(prompts, message.text)
		}
	}
	return prompts
}

// compactGrok converts any Grok format into the compact format by folding
// its records, so checkpoints and live streams share one path. The whole
// transcript is read even for a slice, since a /rewind in the slice can undo
// turns that start before it. A message that spans the start is in the slice.
func compactGrok(content []byte, opts Options) ([]byte, error) {
	if IsGrokAgentHost(content) {
		return foldJSONL(SliceFromLine(content, opts.StartLine), opts, NewCursorAdapter())
	}
	r := readGrok(content)
	f := NewFolder(opts)
	if _, err := f.Apply(r.out); err != nil {
		return nil, fmt.Errorf("folding grok transcript records: %w", err)
	}
	var out []byte
	for _, message := range r.messages {
		if message.grew <= opts.StartLine {
			continue
		}
		if line, ok := f.Line(message.id); ok {
			out = append(out, line...)
			out = append(out, '\n')
		}
	}
	return out, nil
}

// GrokAdapter turns a Grok updates.jsonl into transcript records as it is
// written. Feed accepts the transcript in chunks split anywhere, and the
// records depend only on the bytes fed. Convert folds the same records.
//
// Grok only appends to the file. /rewind appends a marker naming the first
// turn it undoes, whose messages are then dropped (OpDrop). A message is keyed
// by the line it starts on. Records carry no redaction: redact the transcript
// before feeding it.
type GrokAdapter struct {
	lines  lineSplitter
	reader grokReader
}

// NewGrokAdapter returns an adapter for one updates.jsonl, to be fed from its
// first line.
func NewGrokAdapter() *GrokAdapter {
	return &GrokAdapter{reader: newGrokReader()}
}

// Feed consumes the next chunk of the transcript and returns the records
// implied by every line it completed. A trailing partial line is held until a
// later chunk completes it, or until Flush.
func (a *GrokAdapter) Feed(chunk []byte) []Record {
	a.reader.out = nil
	a.lines.feed(chunk, func(line []byte) bool {
		a.reader.update(line)
		return true
	})
	return a.reader.out
}

// Flush treats a held partial line as complete. Call it only once the
// transcript is final; while Grok is still writing, a partial line is usually
// an unfinished write.
func (a *GrokAdapter) Flush() []Record {
	a.reader.out = nil
	if line := a.lines.flush(); line != nil {
		a.reader.update(line)
	}
	return a.reader.out
}

// Lines returns the number of source lines consumed so far, a partial one
// only once Flush has consumed it.
func (a *GrokAdapter) Lines() int {
	return a.reader.line
}

// grokMessage is one message: a prompt, or the text the model wrote and the
// tool calls it made after it.
type grokMessage struct {
	id      string
	grew    int // the source line that last added text or a tool call, from 1
	role    string
	ts      json.RawMessage
	prompt  int    // the index of the prompt it is or answers
	text    string // its text so far
	ended   bool   // it has its turn's usage: a tool call starts a new message
	dropped bool
}

type grokOutBlock struct {
	Type  string          `json:"type,omitempty"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

// grokReader reads either format line by line into records.
type grokReader struct {
	out      []Record
	line     int
	messages []*grokMessage
	calls    map[string]*grokMessage // the message each tool call is in
	// chunk is the kind of the last entry, which the next chunk continues.
	chunk string
	// prompt is the index of the last prompt; a new one starts a new message.
	prompt int
	model  string
}

func newGrokReader() grokReader {
	return grokReader{calls: map[string]*grokMessage{}}
}

func readGrok(content []byte) grokReader {
	r := newGrokReader()
	read := r.update
	if IsGrokHistory(content) {
		read = r.history
	}
	for line := range bytes.SplitSeq(content, []byte{'\n'}) {
		read(line)
	}
	return r
}

// last returns the last message, or nil.
func (r *grokReader) last() *grokMessage {
	if len(r.messages) == 0 {
		return nil
	}
	return r.messages[len(r.messages)-1]
}

func (r *grokReader) emit(record Record, blocks ...grokOutBlock) {
	if len(blocks) > 0 {
		content, err := json.Marshal(blocks)
		if err != nil {
			return
		}
		record.Content = content
	}
	r.out = append(r.out, record)
}

// add starts a message.
func (r *grokReader) add(role string, ts int64, text string, blocks ...grokOutBlock) *grokMessage {
	m := &grokMessage{id: fmt.Sprintf("grok:line-%d", r.line), grew: r.line, role: role, prompt: r.prompt, text: text}
	if ts > 0 {
		if raw, err := json.Marshal(time.Unix(ts, 0).UTC().Format(time.RFC3339)); err == nil {
			m.ts = raw
		}
	}
	r.messages = append(r.messages, m)
	r.emit(Record{Op: OpMessage, ID: m.id, Role: role, TS: m.ts}, blocks...)
	return m
}

func grokTextBlock(role, text string) grokOutBlock {
	if role == TypeUser {
		return grokOutBlock{Text: text}
	}
	return grokOutBlock{Type: ContentTypeText, Text: text}
}

// update reads a line of updates.jsonl.
func (r *grokReader) update(line []byte) {
	r.line++
	u, ts, ok := ParseGrokUpdate(line)
	if !ok {
		return
	}
	if u.Meta.ModelID != "" {
		r.model = u.Meta.ModelID
	}
	previous := r.chunk
	if index := u.Meta.PromptIndex; index != nil && *index != r.prompt {
		r.prompt, previous = *index, ""
	}
	switch u.Kind {
	case GrokUserChunk, GrokAssistantChunk:
		if r.addText(u, ts, previous == u.Kind) {
			r.chunk = u.Kind
		} else if previous != u.Kind {
			r.chunk = "" // an image: text after it has no message to continue
		}
	case GrokToolCall:
		r.chunk = u.Kind
		name := u.Meta.Tool.Name
		if name == "" {
			name = u.Title
		}
		r.addCall(ts, grokOutBlock{Type: ContentTypeToolUse, ID: u.ToolCallID, Name: name, Input: u.RawInput})
	case GrokToolUpdate:
		if u.Status == grokStatusCompleted || u.Status == grokStatusFailed {
			r.setResult(u.toolResult())
		}
	case GrokTurnCompleted:
		r.chunk = u.Kind
		r.setUsage(u.Usage)
	case grokRewind:
		r.chunk = u.Kind
		if u.RewindTo != nil {
			r.rewind(*u.RewindTo)
		}
	}
}

// addText adds a chunk of a message, joining it to the chunk it continues.
// False means the chunk has no text.
func (r *grokReader) addText(u GrokUpdate, ts int64, continues bool) bool {
	text := u.chunkText()
	if text == "" {
		return false
	}
	if m := r.last(); continues && m != nil {
		m.text += text
		m.grew = r.line
		r.emit(Record{Op: OpMessage, ID: m.id, Role: m.role, TS: m.ts}, grokTextBlock(m.role, m.text))
		return true
	}
	role := TypeAssistant // after a tool call too: it is the model's next message
	if u.Kind == GrokUserChunk {
		role = TypeUser
	}
	r.add(role, ts, text, grokTextBlock(role, text))
	return true
}

// addCall adds a tool call to the model's message, or starts one.
func (r *grokReader) addCall(ts int64, call grokOutBlock) {
	m := r.last()
	if m == nil || m.role != TypeAssistant || m.ended || m.dropped {
		m = r.add(TypeAssistant, ts, "", call)
	} else {
		m.grew = r.line
		// An append without the message's time would clear it.
		r.emit(Record{Op: OpAppend, ID: m.id, TS: m.ts}, call)
	}
	r.calls[call.ID] = m
}

// setResult adds a result to its call. One whose call was never read is
// dropped, as for the other formats.
func (r *grokReader) setResult(result toolResultEntry) {
	if m := r.calls[result.toolUseID]; m != nil {
		r.emit(Record{Op: OpResult, ID: m.id, ToolUseID: result.toolUseID, Result: toolResult(result)})
	}
}

// setUsage puts a turn's usage on its last message.
func (r *grokReader) setUsage(usage *GrokUsage) {
	m := r.last()
	if usage == nil || m == nil || m.role != TypeAssistant || m.dropped {
		return
	}
	m.ended = true
	r.emit(Record{Op: OpUsage, ID: m.id, Usage: &CallUsage{
		Model:            r.model,
		InputTokens:      int64(max(usage.InputTokens-usage.CachedReadTokens-usage.CacheCreationTokens, 0)),
		OutputTokens:     int64(usage.OutputTokens),
		CacheReadTokens:  int64(usage.CachedReadTokens),
		CacheWriteTokens: int64(usage.CacheCreationTokens),
		ReasoningTokens:  int64(usage.ReasoningTokens),
	}})
}

// rewind drops the messages of prompt index to and every later one.
func (r *grokReader) rewind(to int) {
	for _, m := range r.messages {
		if m.prompt >= to && !m.dropped {
			m.dropped = true
			r.emit(Record{Op: OpDrop, ID: m.id})
		}
	}
}

// history reads a line of chat_history.jsonl.
func (r *grokReader) history(line []byte) {
	r.line++
	var m GrokHistoryMessage
	if json.Unmarshal(line, &m) != nil {
		return
	}
	switch m.Type {
	case TypeUser:
		if prompt := m.prompt(); prompt != "" {
			r.add(TypeUser, 0, prompt, grokTextBlock(TypeUser, prompt))
		}
	case TypeAssistant:
		var blocks []grokOutBlock
		text := m.text()
		if text != "" {
			blocks = append(blocks, grokTextBlock(TypeAssistant, text))
		}
		for _, call := range m.ToolCalls {
			input := json.RawMessage(call.Arguments)
			if !json.Valid(input) {
				input = nil
			}
			blocks = append(blocks, grokOutBlock{Type: ContentTypeToolUse, ID: call.ID, Name: call.Name, Input: input})
		}
		if len(blocks) == 0 {
			return
		}
		message := r.add(TypeAssistant, 0, text, blocks...)
		for _, call := range m.ToolCalls {
			r.calls[call.ID] = message
		}
	case "tool_result":
		r.setResult(toolResultEntry{toolUseID: m.ToolCallID, output: m.text()})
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
