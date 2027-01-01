package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/transcript"
	transcriptlib "github.com/entireio/cli/transcript"
)

// GetTranscriptPosition returns the transcript's line count.
func (g *GrokAgent) GetTranscriptPosition(path string) (int, error) {
	data, err := readIfPresent(path)
	if err != nil {
		return 0, err
	}
	return countLines(data), nil
}

// ExtractModifiedFilesFromOffset returns files Grok changed after startOffset
// lines, along with the transcript's current line count.
func (g *GrokAgent) ExtractModifiedFilesFromOffset(_ context.Context, path string, startOffset int) (files []string, currentPosition int, err error) {
	data, err := readIfPresent(path)
	if err != nil {
		return nil, 0, err
	}
	files, currentPosition = modifiedFilesFrom(data, startOffset)
	return files, currentPosition, nil
}

// readIfPresent reads a transcript that may not have been written yet.
func readIfPresent(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := agent.ReadTranscriptFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read transcript: %w", err)
	}
	return data, nil
}

func countLines(data []byte) int {
	n := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n
}

// modifiedFilesFrom returns the files changed after startOffset lines, without
// duplicates, and the total line count.
func modifiedFilesFrom(data []byte, startOffset int) ([]string, int) {
	scoped := transcriptlib.SliceFromLine(data, startOffset)
	var files []string
	switch {
	case transcriptlib.IsGrokAgentHost(scoped):
		if lines, err := transcript.ParseFromBytes(scoped); err == nil {
			files = cursor.ExtractModifiedFiles(lines)
		}
	case transcriptlib.IsGrokHistory(scoped):
		files = transcriptlib.GrokHistoryChangedFiles(scoped)
	default:
		for line := range bytes.SplitSeq(scoped, []byte{'\n'}) {
			if update, _, ok := transcriptlib.ParseGrokUpdate(line); ok {
				files = append(files, update.ChangedFiles()...)
			}
		}
	}
	seen := make(map[string]bool, len(files))
	unique := files[:0]
	for _, file := range files {
		if !seen[file] {
			seen[file] = true
			unique = append(unique, file)
		}
	}
	return unique, countLines(data)
}

// ExtractPrompts implements agent.PromptExtractor.
func (g *GrokAgent) ExtractPrompts(sessionRef string, fromOffset int) ([]string, error) {
	data, err := readIfPresent(sessionRef)
	if err != nil {
		return nil, err
	}
	return g.ExtractPromptsFromTranscript(data, fromOffset)
}

// ExtractPromptsFromTranscript implements agent.TranscriptPromptExtractor.
func (g *GrokAgent) ExtractPromptsFromTranscript(content []byte, fromOffset int) ([]string, error) {
	scoped := transcriptlib.SliceFromLine(content, fromOffset)
	if !transcriptlib.IsGrokAgentHost(scoped) {
		return transcriptlib.GrokPrompts(scoped), nil
	}
	lines, err := transcript.ParseFromBytes(scoped)
	if err != nil {
		return nil, fmt.Errorf("failed to parse transcript: %w", err)
	}
	var prompts []string
	for _, line := range lines {
		if line.Type != transcriptlib.TypeUser {
			continue
		}
		if prompt := transcript.ExtractUserContent(line.Message); prompt != "" {
			prompts = append(prompts, prompt)
		}
	}
	return prompts, nil
}

// turnUsage is what Grok reports for a turn or, in Grok 2, a whole session.
type turnUsage transcriptlib.GrokUsage

func (u turnUsage) tokens() *agent.TokenUsage {
	return &agent.TokenUsage{
		InputTokens:         agent.NonCacheInput(u.InputTokens, u.CachedReadTokens, u.CacheCreationTokens),
		CacheReadTokens:     u.CachedReadTokens,
		CacheCreationTokens: u.CacheCreationTokens,
		OutputTokens:        u.OutputTokens,
		APICallCount:        max(u.ModelCalls, 1),
	}
}

// CalculateTokenUsage sums the turns completed after fromOffset lines.
func (g *GrokAgent) CalculateTokenUsage(transcriptData []byte, fromOffset int) (*agent.TokenUsage, error) {
	return usageIn(transcriptlib.SliceFromLine(transcriptData, fromOffset)), nil
}

// usageIn sums the usage each completed turn reports, nil when none does (a
// chat_history.jsonl never does).
func usageIn(data []byte) *agent.TokenUsage {
	var total *agent.TokenUsage
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if !bytes.Contains(line, []byte(transcriptlib.GrokTurnCompleted)) {
			continue
		}
		update, _, ok := transcriptlib.ParseGrokUpdate(line)
		if !ok || update.Kind != transcriptlib.GrokTurnCompleted || update.Usage == nil {
			continue
		}
		total = types.AddTokenUsage(total, turnUsage(*update.Usage).tokens())
	}
	return total
}

// NewUsageCounter implements agent.UsageCounterSource. Grok 1 reports usage once
// per turn in the transcript, not as a running total, including after a resume.
// Grok 2 keeps the session's total in a usage.json instead.
func (g *GrokAgent) NewUsageCounter() agent.UsageCounter { return &usageCounter{} }

type usageCounter struct {
	Total *agent.TokenUsage `json:"total,omitempty"`
	// Host and Children are what a usage.json holds: the session's own usage
	// and each subagent's.
	Host     *agent.TokenUsage            `json:"host,omitempty"`
	Children map[string]*agent.TokenUsage `json:"children,omitempty"`
}

func (u *usageCounter) Files(in agent.CumulativeTokenInput) []agent.UsageFile {
	if usage := agentHostUsagePath(in.TranscriptPath); usage != "" {
		return []agent.UsageFile{{Path: in.TranscriptPath, NoRestart: true}, {Path: usage, Whole: true}}
	}
	return []agent.UsageFile{{Path: in.TranscriptPath}}
}

func (u *usageCounter) Add(path string, data []byte) {
	if filepath.Base(path) == agentHostUsageName {
		u.Host, u.Children = agentHostUsage(data)
		return
	}
	u.Total = types.AddTokenUsage(u.Total, usageIn(data))
}

func (u *usageCounter) Reset(path string) {
	if filepath.Base(path) == agentHostUsageName {
		u.Host, u.Children = nil, nil
		return
	}
	u.Total = nil
}

func (u *usageCounter) Totals(context.Context, agent.CumulativeTokenInput) (*agent.TokenUsage, map[string]*agent.TokenUsage) {
	return types.AddTokenUsage(u.Total, u.Host), u.Children
}

// ExtractModel returns the last model named in the transcript. Hook payloads
// carry none.
func (g *GrokAgent) ExtractModel(transcriptData []byte) (string, error) {
	history := transcriptlib.IsGrokHistory(transcriptData)
	model := ""
	for line := range bytes.SplitSeq(transcriptData, []byte{'\n'}) {
		if history {
			var message transcriptlib.GrokHistoryMessage
			if json.Unmarshal(line, &message) == nil && message.ModelID != "" {
				model = message.ModelID
			}
		} else if update, _, ok := transcriptlib.ParseGrokUpdate(line); ok && update.Meta.ModelID != "" {
			model = update.Meta.ModelID
		}
	}
	return model, nil
}

// TranscriptMoved reports whether a session moves from the chat_history.jsonl the
// external entire-agent-grok plugin tracked to updates.jsonl, as one that was
// open when this agent replaced the plugin does, or between Grok 1's files and
// Grok 2's. Line offsets in one file mean nothing in the other.
func (g *GrokAgent) TranscriptMoved(from, to string) bool {
	if from != "" && to != "" && (agentHostDir(from) == "") != (agentHostDir(to) == "") {
		return true
	}
	return filepath.Base(from) == historyFileName && filepath.Base(to) == transcriptFileName
}

// SanitizeStoredTranscript drops what a chat_history.jsonl holds that Grok, not
// the user, put there: its system prompt, the context it injects in the user
// role (both rebuilt when a session resumes), and encrypted reasoning only the
// original session can use. updates.jsonl has none. Lines keep their positions.
func SanitizeStoredTranscript(data []byte) []byte {
	if !transcriptlib.IsGrokHistory(data) {
		return data
	}
	lines := bytes.Split(data, []byte{'\n'})
	for i, line := range lines {
		var entry map[string]json.RawMessage
		var message transcriptlib.GrokHistoryMessage
		if json.Unmarshal(line, &entry) != nil || json.Unmarshal(line, &message) != nil {
			continue
		}
		_, encrypted := entry["encrypted_content"]
		injected := message.Type == "system" || message.SyntheticReason != ""
		if !encrypted && !injected {
			continue
		}
		delete(entry, "encrypted_content")
		if injected {
			blank := json.RawMessage(`""`)
			if bytes.HasPrefix(message.Content, []byte("[")) {
				blank = json.RawMessage(`[{"type":"text","text":""}]`)
			}
			entry["content"] = blank
		}
		if out, err := jsonutil.MarshalWithNoHTMLEscape(entry); err == nil {
			lines[i] = bytes.TrimSpace(out)
		}
	}
	return bytes.Join(lines, []byte{'\n'})
}
