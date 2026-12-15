package zcode

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

var (
	_ agent.TranscriptAnalyzer        = (*ZCodeAgent)(nil)
	_ agent.PromptExtractor           = (*ZCodeAgent)(nil)
	_ agent.TranscriptPromptExtractor = (*ZCodeAgent)(nil)
	_ agent.TokenCalculator           = (*ZCodeAgent)(nil)
	_ agent.ModelExtractor            = (*ZCodeAgent)(nil)
	_ agent.UsageCounterSource        = (*ZCodeAgent)(nil)
)

const (
	systemReminderOpen  = "<system-reminder>"
	systemReminderClose = "</system-reminder>"
)

// splitRawJSONLLines splits content into 0-indexed raw lines matching transcript.SliceFromLine.
// A single trailing empty element after the final '\n' is dropped.
func splitRawJSONLLines(content []byte) [][]byte {
	if len(content) == 0 {
		return nil
	}
	rawLines := bytes.Split(content, []byte("\n"))
	if len(rawLines) > 0 && len(bytes.TrimSpace(rawLines[len(rawLines)-1])) == 0 {
		rawLines = rawLines[:len(rawLines)-1]
	}
	return rawLines
}

func parseTranscriptLines(content []byte) ([]TranscriptLine, error) {
	rawLines := splitRawJSONLLines(content)
	if len(rawLines) == 0 {
		return nil, nil
	}
	lines := make([]TranscriptLine, 0, len(rawLines))
	for idx, raw := range rawLines {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			lines = append(lines, TranscriptLine{})
			continue
		}
		var rec TranscriptLine
		if err := json.Unmarshal(trimmed, &rec); err != nil {
			return nil, fmt.Errorf("parse zcode transcript line %d: %w", idx, err)
		}
		lines = append(lines, rec)
	}
	return lines, nil
}

// GetTranscriptPosition returns the current line count of a ZCode JSONL transcript.
func (a *ZCodeAgent) GetTranscriptPosition(path string) (int, error) {
	data, err := agent.ReadTranscriptFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("read zcode transcript position: %w", err)
	}
	return len(splitRawJSONLLines(data)), nil
}

// ExtractModifiedFilesFromOffset extracts files modified by ZCode tool parts
// starting at the 0-indexed JSONL line startOffset.
func (a *ZCodeAgent) ExtractModifiedFilesFromOffset(_ context.Context, path string, startOffset int) ([]string, int, error) {
	data, err := agent.ReadTranscriptFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("read zcode transcript for modified files: %w", err)
	}
	lines, err := parseTranscriptLines(data)
	if err != nil {
		return nil, 0, err
	}
	return modifiedFilesFromLines(lines, max(startOffset, 0)), len(lines), nil
}

// ExtractModifiedFiles extracts all modified file paths from raw ZCode JSONL bytes.
func ExtractModifiedFiles(data []byte) ([]string, error) {
	lines, err := parseTranscriptLines(data)
	if err != nil {
		return nil, err
	}
	return modifiedFilesFromLines(lines, 0), nil
}

func modifiedFilesFromLines(lines []TranscriptLine, startOffset int) []string {
	var files []string
	seen := make(map[string]bool)
	addFile := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		resolved := resolveExistingAncestorSymlinks(p)
		if !seen[resolved] {
			seen[resolved] = true
			files = append(files, resolved)
		}
	}

	revertedFrom := revertedMessageID(lines)
	for i := startOffset; i < len(lines); i++ {
		line := lines[i]
		if line.Type != recordTypeMessage {
			continue
		}
		if revertedFrom != "" && line.ID == revertedFrom {
			break
		}
		var msg MessageData
		if len(line.Data) == 0 || json.Unmarshal(line.Data, &msg) != nil || msg.Role != roleAssistant {
			continue
		}
		for _, partRow := range line.Parts {
			var part PartData
			if len(partRow.Data) == 0 || json.Unmarshal(partRow.Data, &part) != nil {
				continue
			}
			if part.Type != partTypeTool || part.State == nil || !slices.Contains(FileModificationTools, part.Tool) {
				continue
			}
			// Skip failed or unexecuted tool calls when status is recorded.
			if part.State.Status != "" && part.State.Status != "completed" {
				continue
			}
			for _, fp := range extractPartFilePaths(part.Tool, part.State) {
				addFile(fp)
			}
		}
	}
	return files
}

func extractPartFilePaths(toolName string, state *ToolState) []string {
	if state == nil {
		return nil
	}
	if paths := extractMetadataFilePaths(state.Metadata); len(paths) > 0 {
		return paths
	}
	return extractInputMapFilePaths(toolName, state.Input)
}

func extractMetadataFilePaths(meta *ToolStateMetadata) []string {
	if meta == nil {
		return nil
	}
	if len(meta.Files) > 0 {
		var out []string
		for _, f := range meta.Files {
			if target := cmp.Or(f.MovePath, f.FilePath); target != "" {
				out = append(out, target)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if meta.Display != nil && meta.Display.FilePath != "" {
		return []string{meta.Display.FilePath}
	}
	if meta.ReadFileState != nil && meta.ReadFileState.Path != "" {
		return []string{meta.ReadFileState.Path}
	}
	return nil
}

func extractInputMapFilePaths(toolName string, input map[string]any) []string {
	for _, key := range []string{"file_path", "filePath", "notebook_path", "path"} {
		if s, ok := input[key].(string); ok && s != "" {
			return []string{s}
		}
	}
	if toolName == ToolApplyPatch || toolName == ToolApplyPatchSnake {
		if patchText, ok := input["patch_text"].(string); ok && patchText != "" {
			return extractPathsFromPatchText(patchText)
		}
	}
	return nil
}

// ExtractPrompts extracts visible user prompts from a ZCode transcript file starting at fromOffset.
func (a *ZCodeAgent) ExtractPrompts(sessionRef string, fromOffset int) ([]string, error) {
	data, err := agent.ReadTranscriptFile(sessionRef)
	if err != nil {
		return nil, fmt.Errorf("read zcode transcript for prompt extraction: %w", err)
	}
	return a.ExtractPromptsFromTranscript(data, fromOffset)
}

// ExtractPromptsFromTranscript extracts visible user prompts from raw ZCode JSONL bytes
// starting at fromOffset, skipping ZCode's synthetic model-only runtime reminders.
func (a *ZCodeAgent) ExtractPromptsFromTranscript(content []byte, fromOffset int) ([]string, error) {
	lines, err := parseTranscriptLines(content)
	if err != nil {
		return nil, err
	}
	revertedFrom := revertedMessageID(lines)
	var prompts []string
	for i := max(fromOffset, 0); i < len(lines); i++ {
		line := lines[i]
		if line.Type != recordTypeMessage {
			continue
		}
		if revertedFrom != "" && line.ID == revertedFrom {
			break
		}
		var msg MessageData
		if len(line.Data) == 0 || json.Unmarshal(line.Data, &msg) != nil {
			continue
		}
		if msg.Role != roleUser || msg.isHiddenOrSynthetic() {
			continue
		}
		text := extractVisibleTextFromParts(line.Parts)
		text = stripSystemReminders(text)
		if text != "" {
			prompts = append(prompts, text)
		}
	}
	return prompts, nil
}

func extractVisibleTextFromParts(parts []TranscriptPart) string {
	var texts []string
	for _, partRow := range parts {
		var part PartData
		if len(partRow.Data) == 0 || json.Unmarshal(partRow.Data, &part) != nil {
			continue
		}
		if part.Type != partTypeText || part.Synthetic || part.Ignored {
			continue
		}
		if trimmed := strings.TrimSpace(part.Text); trimmed != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func stripSystemReminders(content string) string {
	result := content
	for {
		start := strings.Index(result, systemReminderOpen)
		if start == -1 {
			break
		}
		end := strings.Index(result[start:], systemReminderClose)
		if end == -1 {
			break
		}
		end += start + len(systemReminderClose)
		result = result[:start] + result[end:]
	}
	return strings.TrimSpace(result)
}

// CalculateTokenUsage sums assistant token counts from raw ZCode JSONL bytes starting at fromOffset.
func (a *ZCodeAgent) CalculateTokenUsage(transcriptData []byte, fromOffset int) (*agent.TokenUsage, error) {
	if len(bytes.TrimSpace(transcriptData)) == 0 {
		return nil, nil //nolint:nilnil // nil usage is expected for empty transcript data
	}
	lines, err := parseTranscriptLines(transcriptData)
	if err != nil {
		return nil, err
	}
	return sumTokensFromLines(lines, max(fromOffset, 0)), nil
}

func sumTokensFromLines(lines []TranscriptLine, fromOffset int) *agent.TokenUsage {
	usage := &agent.TokenUsage{}
	revertedFrom := revertedMessageID(lines)
	for i := fromOffset; i < len(lines); i++ {
		line := lines[i]
		if line.Type != recordTypeMessage {
			continue
		}
		if revertedFrom != "" && line.ID == revertedFrom {
			break
		}
		var msg MessageData
		if len(line.Data) == 0 || json.Unmarshal(line.Data, &msg) != nil {
			continue
		}
		if msg.Role != roleAssistant || msg.Tokens == nil {
			continue
		}
		usage.InputTokens += msg.Tokens.Input
		usage.OutputTokens += msg.Tokens.OutputWithReasoning()
		usage.CacheReadTokens += msg.Tokens.Cache.Read
		usage.CacheCreationTokens += msg.Tokens.Cache.Write
		usage.APICallCount++
	}
	return usage
}

// ExtractModel implements agent.ModelExtractor by returning the most recent model ID
// recorded on an assistant (or user) message in the transcript.
func (a *ZCodeAgent) ExtractModel(transcriptData []byte) (string, error) {
	lines, err := parseTranscriptLines(transcriptData)
	if err != nil {
		return "", err
	}
	revertedFrom := revertedMessageID(lines)
	var latestAssistantModel, latestUserModel string
	for _, line := range lines {
		if line.Type != recordTypeMessage {
			continue
		}
		if revertedFrom != "" && line.ID == revertedFrom {
			break
		}
		var msg MessageData
		if len(line.Data) == 0 || json.Unmarshal(line.Data, &msg) != nil {
			continue
		}
		model := msg.resolvedModel()
		if model == "" {
			continue
		}
		switch msg.Role {
		case roleAssistant:
			latestAssistantModel = model
		case roleUser:
			latestUserModel = model
		}
	}
	if latestAssistantModel != "" {
		return latestAssistantModel, nil
	}
	return latestUserModel, nil
}

// NewUsageCounter implements agent.UsageCounterSource for ZCode transcripts.
// Like OpenCode, ZCode transcripts are re-exported whole from SQLite at each checkpoint/stop.
func (a *ZCodeAgent) NewUsageCounter() agent.UsageCounter { return &usageCounter{} }

type usageCounter struct {
	Total *agent.TokenUsage `json:"total,omitempty"`
}

func (u *usageCounter) Files(in agent.CumulativeTokenInput) []agent.UsageFile {
	return []agent.UsageFile{{Path: in.TranscriptPath, Whole: true}}
}

func (u *usageCounter) Add(_ string, data []byte) {
	lines, err := parseTranscriptLines(data)
	if err != nil || len(lines) == 0 {
		return
	}
	sum := sumTokensFromLines(lines, 0)
	if sum.APICallCount == 0 {
		return
	}
	u.Total = sum
}

func (u *usageCounter) Reset(string) { u.Total = nil }

func (u *usageCounter) Totals(context.Context, agent.CumulativeTokenInput) (*agent.TokenUsage, map[string]*agent.TokenUsage) {
	return u.Total, nil
}

type sessionRevertPayload struct {
	MessageID string `json:"messageID"`
}

func revertedMessageID(lines []TranscriptLine) string {
	for _, line := range lines {
		if line.Type != recordTypeSession || len(line.Revert) == 0 {
			continue
		}
		var rev sessionRevertPayload
		if json.Unmarshal(line.Revert, &rev) == nil && rev.MessageID != "" {
			return rev.MessageID
		}
	}
	return ""
}

// CondenseTranscript extracts ordered user prompts, assistant replies, and tool calls
// from raw ZCode JSONL bytes for summarization and `entire checkpoint explain`.
func CondenseTranscript(content []byte) ([]CondensedItem, error) {
	lines, err := parseTranscriptLines(content)
	if err != nil {
		return nil, err
	}
	revertedFrom := revertedMessageID(lines)
	var items []CondensedItem
	for _, line := range lines {
		if line.Type != recordTypeMessage {
			continue
		}
		if revertedFrom != "" && line.ID == revertedFrom {
			break
		}
		var msg MessageData
		if len(line.Data) == 0 || json.Unmarshal(line.Data, &msg) != nil {
			continue
		}
		items = append(items, condenseMessageItems(msg, line.Parts)...)
	}
	return items, nil
}

func condenseMessageItems(msg MessageData, parts []TranscriptPart) []CondensedItem {
	switch msg.Role {
	case roleUser:
		if msg.isHiddenOrSynthetic() {
			return nil
		}
		if text := stripSystemReminders(extractVisibleTextFromParts(parts)); text != "" {
			return []CondensedItem{{Role: CondensedRoleUser, Text: text}}
		}
		return nil
	case roleAssistant:
		var items []CondensedItem
		if text := strings.TrimSpace(extractVisibleTextFromParts(parts)); text != "" {
			items = append(items, CondensedItem{Role: CondensedRoleAssistant, Text: text})
		}
		return append(items, extractToolCondensedItems(parts)...)
	default:
		return nil
	}
}

func extractToolCondensedItems(parts []TranscriptPart) []CondensedItem {
	var items []CondensedItem
	for _, partRow := range parts {
		var part PartData
		if len(partRow.Data) == 0 || json.Unmarshal(partRow.Data, &part) != nil {
			continue
		}
		if part.Type == partTypeTool && part.State != nil {
			items = append(items, CondensedItem{
				Role:     CondensedRoleTool,
				ToolName: part.Tool,
				ToolArgs: part.State.Input,
			})
		}
	}
	return items
}
