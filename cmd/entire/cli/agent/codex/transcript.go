package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	transcriptlib "github.com/entireio/cli/transcript"
)

// Compile-time interface assertions.
var (
	_ agent.TranscriptAnalyzer          = (*CodexAgent)(nil)
	_ agent.TokenCalculator             = (*CodexAgent)(nil)
	_ agent.InventoryAwareExtractor     = (*CodexAgent)(nil)
	_ agent.PromptExtractor             = (*CodexAgent)(nil)
	_ agent.ModelExtractor              = (*CodexAgent)(nil)
	_ agent.RestoredSessionPathResolver = (*CodexAgent)(nil)
	_ agent.TranscriptSanitizer         = (*CodexAgent)(nil)
)

func sessionMetaID(data []byte) (string, error) {
	lines := splitJSONL(data)
	if len(lines) == 0 {
		return "", errors.New("rollout is empty")
	}
	var line rolloutLine
	if err := json.Unmarshal(lines[0], &line); err != nil {
		return "", fmt.Errorf("parse first rollout record: %w", err)
	}
	if line.Type != rolloutLineTypeSessionMeta {
		return "", fmt.Errorf("first transcript line is %q, want session_meta", line.Type)
	}
	var meta sessionMetaPayload
	if err := json.Unmarshal(line.Payload, &meta); err != nil {
		return "", fmt.Errorf("parse session_meta payload: %w", err)
	}
	if meta.ID == "" {
		return "", errors.New("session_meta id is empty")
	}
	return meta.ID, nil
}

// rolloutLine is the top-level JSONL line structure in Codex rollout files.
type rolloutLine struct {
	Timestamp string          `json:"timestamp"`
	Ordinal   *int            `json:"ordinal,omitempty"`
	Type      string          `json:"type"` // "session_meta", "response_item", "event_msg", "turn_context"
	Payload   json.RawMessage `json:"payload"`
}

const (
	rolloutLineTypeResponseItem = "response_item"
	rolloutLineTypeSessionMeta  = "session_meta"
	rolloutLineTypeEventMsg     = "event_msg"
	rolloutLineTypeWorldState   = "world_state"
	rolloutLineTypeTurnContext  = "turn_context"
	eventMsgTypeTokenCount      = "token_count"
	// itemTypeAgentMessage is the type of a multi-agent message item, both as a
	// rollout response_item payload and as a `codex exec --json` event item.
	itemTypeAgentMessage = "agent_message"
	itemTypeMessage      = "message"
	messageRoleUser      = "user"
	messageRoleDeveloper = "developer"
	threadSourceUser     = "user"
)

// rolloutClassification identifies whether a rollout belongs to a root thread
// or a child thread. Uncertainty remains distinct so callers can diagnose it;
// root lifecycle hooks preserve their event unless the rollout is a confirmed child.
type rolloutClassification uint8

const (
	rolloutUnknown rolloutClassification = iota
	rolloutRoot
	rolloutChild
)

type rolloutClassificationIssue string

const (
	rolloutIssueNullPath           rolloutClassificationIssue = "null_transcript_path"
	rolloutIssueUnreadable         rolloutClassificationIssue = "unreadable_transcript"
	rolloutIssueMalformedMetadata  rolloutClassificationIssue = "malformed_session_metadata"
	rolloutIssueUnclassifiedSource rolloutClassificationIssue = "unclassified_source"
)

type rolloutClassificationResult struct {
	Classification rolloutClassification
	Issue          rolloutClassificationIssue
	Detail         string
}

// sessionMetaPayload is the payload for type="session_meta" lines.
type sessionMetaPayload struct {
	ID                          string          `json:"id"`
	ForkedFromID                string          `json:"forked_from_id,omitempty"`
	Timestamp                   string          `json:"timestamp"`
	ThreadSource                string          `json:"thread_source"`
	Source                      json.RawMessage `json:"source"`
	SubagentHistoryStartOrdinal *int            `json:"subagent_history_start_ordinal,omitempty"`
}

// classifyRolloutDetailed reads only the rollout's session_meta record. Newer
// Codex rollouts use thread_source; older rollouts use source.
func classifyRolloutDetailed(path string, roots []string) rolloutClassificationResult {
	if path == "" {
		return rolloutClassificationResult{Classification: rolloutUnknown, Issue: rolloutIssueNullPath}
	}

	file, _, err := openScopedRollout(roots, path)
	if err != nil {
		return rolloutClassificationResult{Classification: rolloutUnknown, Issue: rolloutIssueUnreadable, Detail: "open"}
	}
	defer file.Close()
	reader := &CodexAgent{}
	lineData, err := reader.readFallbackMetadata(file, path, newRolloutScanBudget(context.Background(), defaultRolloutScanLimits))
	if err != nil {
		return rolloutClassificationResult{Classification: rolloutUnknown, Issue: rolloutIssueUnreadable, Detail: "read"}
	}

	var line rolloutLine
	if json.Unmarshal(lineData, &line) != nil {
		return rolloutClassificationResult{Classification: rolloutUnknown, Issue: rolloutIssueMalformedMetadata, Detail: "first_record_json"}
	}
	if line.Type != rolloutLineTypeSessionMeta {
		return rolloutClassificationResult{Classification: rolloutUnknown, Issue: rolloutIssueMalformedMetadata, Detail: "first_record_type"}
	}

	var meta sessionMetaPayload
	if json.Unmarshal(line.Payload, &meta) != nil {
		return rolloutClassificationResult{Classification: rolloutUnknown, Issue: rolloutIssueMalformedMetadata, Detail: "session_meta_payload"}
	}

	switch meta.ThreadSource {
	case threadSourceUser:
		return rolloutClassificationResult{Classification: rolloutRoot}
	case "subagent":
		return rolloutClassificationResult{Classification: rolloutChild}
	case "":
		// Fall through to the legacy source encoding.
	default:
		return rolloutClassificationResult{
			Classification: rolloutUnknown,
			Issue:          rolloutIssueUnclassifiedSource,
			Detail:         safeRolloutSource(meta.ThreadSource),
		}
	}

	var source string
	if json.Unmarshal(meta.Source, &source) == nil {
		switch source {
		case "startup", "resume", "clear", "compact", "cli", codexExecCommand, "vscode", "mcp":
			return rolloutClassificationResult{Classification: rolloutRoot}
		default:
			return rolloutClassificationResult{
				Classification: rolloutUnknown,
				Issue:          rolloutIssueUnclassifiedSource,
				Detail:         safeRolloutSource(source),
			}
		}
	}

	var structuredSource struct {
		Subagent json.RawMessage `json:"subagent"`
	}
	if json.Unmarshal(meta.Source, &structuredSource) == nil &&
		len(structuredSource.Subagent) > 0 &&
		!bytes.Equal(structuredSource.Subagent, []byte("null")) {
		return rolloutClassificationResult{Classification: rolloutChild}
	}

	return rolloutClassificationResult{Classification: rolloutUnknown, Issue: rolloutIssueUnclassifiedSource, Detail: "missing_or_structured_legacy_source"}
}

func safeRolloutSource(source string) string {
	const maxSourceRunes = 128
	runes := []rune(strings.ToValidUTF8(source, "�"))
	if len(runes) > maxSourceRunes {
		runes = runes[:maxSourceRunes]
	}
	return string(runes)
}

// responseItemPayload is the payload for type="response_item" lines.
type responseItemPayload struct {
	Type    string          `json:"type"` // "message", "custom_tool_call", "custom_tool_call_output", "local_shell_call", "function_call", etc.
	Role    string          `json:"role,omitempty"`
	Name    string          `json:"name,omitempty"`
	Input   string          `json:"input,omitempty"`   // apply_patch input (plain text, not JSON)
	Content json.RawMessage `json:"content,omitempty"` // for messages
}

// contentItem is a single content block in a message.
type contentItem struct {
	Type string `json:"type"` // "input_text", "output_text"
	Text string `json:"text"`
}

// eventMsgPayload is the payload for type="event_msg" lines.
type eventMsgPayload struct {
	Type   string          `json:"type"` // "token_count", "task_started", "user_message", "agent_message", "task_complete", "turn_aborted"
	TurnID *string         `json:"turn_id,omitempty"`
	Info   json.RawMessage `json:"info,omitempty"`
	Item   json.RawMessage `json:"item,omitempty"`
}

type fileChangeItem struct {
	Type    string                     `json:"type"`
	Status  string                     `json:"status"`
	Changes map[string]json.RawMessage `json:"changes"`
}

// tokenCountInfo contains token usage data from event_msg.token_count.
type tokenCountInfo struct {
	TotalTokenUsage *tokenUsageData `json:"total_token_usage,omitempty"`
}

// tokenUsageData maps to Codex's token usage fields.
type tokenUsageData struct {
	InputTokens           int `json:"input_tokens"`
	CachedInputTokens     int `json:"cached_input_tokens"`
	OutputTokens          int `json:"output_tokens"`
	ReasoningOutputTokens int `json:"reasoning_output_tokens"`
	TotalTokens           int `json:"total_tokens"`
}

// exactTokenUsageData uses pointers so a native zero is distinguishable from a
// field Codex did not report. It is used for child cumulative snapshots, where
// approximation would turn an incomplete inventory into a misleading total.
type exactTokenUsageData struct {
	InputTokens           *int `json:"input_tokens"`
	CachedInputTokens     *int `json:"cached_input_tokens"`
	OutputTokens          *int `json:"output_tokens"`
	ReasoningOutputTokens *int `json:"reasoning_output_tokens"`
	TotalTokens           *int `json:"total_tokens"`
}

// Apply-patch envelope verbs Codex uses in tool_input.command — see
// codex-rs/core/src/tools/handlers/apply_patch.rs. Capture group 1 is the
// verb, group 2 is the path.
const (
	applyPatchVerbAdd    = "Add"
	applyPatchVerbUpdate = "Update"
	applyPatchVerbDelete = "Delete"
)

var (
	applyPatchFileRegex = regexp.MustCompile(`\*\*\* (Add|Update|Delete) File: (.+)`)
	applyPatchMoveRegex = regexp.MustCompile(`\*\*\* Move to: (.+)`)
)

// GetTranscriptPosition returns the current line count of a Codex rollout transcript.
func (c *CodexAgent) GetTranscriptPosition(path string) (int, error) {
	if path == "" {
		return 0, nil
	}

	file, err := os.Open(path) //nolint:gosec // Path comes from agent hook input
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to open transcript: %w", err)
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	lineCount := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil {
			if readErr == io.EOF {
				if len(line) > 0 {
					lineCount++
				}
				break
			}
			return 0, fmt.Errorf("failed to read transcript: %w", readErr)
		}
		lineCount++
	}
	return lineCount, nil
}

// ExtractModifiedFilesFromOffset extracts files modified since a given line offset.
func (c *CodexAgent) ExtractModifiedFilesFromOffset(_ context.Context, path string, startOffset int) (files []string, currentPosition int, err error) {
	if path == "" {
		return nil, 0, nil
	}

	file, openErr := os.Open(path) //nolint:gosec // Path comes from agent hook input
	if openErr != nil {
		return nil, 0, fmt.Errorf("failed to open transcript: %w", openErr)
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	seen := make(map[string]struct{})
	lineNum := 0

	for {
		lineData, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, 0, fmt.Errorf("failed to read transcript: %w", readErr)
		}

		if len(lineData) > 0 {
			lineNum++
			if lineNum > startOffset {
				for _, f := range extractFilesFromLine(lineData) {
					if _, ok := seen[f]; !ok {
						seen[f] = struct{}{}
						files = append(files, f)
					}
				}
			}
		}

		if readErr == io.EOF {
			break
		}
	}

	return files, lineNum, nil
}

// extractFilesFromLine extracts modified file paths from a single rollout JSONL line.
func extractFilesFromLine(lineData []byte) []string {
	var line rolloutLine
	if json.Unmarshal(lineData, &line) != nil {
		return nil
	}
	return extractFilesFromParsedLine(line)
}

// ApplyPatchFiles returns every file path an apply_patch envelope touches,
// across Add/Update/Delete entries (renames count as both paths), or nil when
// input is not a patch envelope.
func ApplyPatchFiles(input string) []string {
	return extractFilesFromApplyPatch(input)
}

// extractFilesFromApplyPatch returns every file path in an apply_patch envelope,
// across Add/Update/Delete entries, deduplicated.
func extractFilesFromApplyPatch(input string) []string {
	added, modified, deleted := classifyApplyPatchPaths(input)
	total := len(added) + len(modified) + len(deleted)
	if total == 0 {
		return nil
	}
	files := make([]string, 0, total)
	files = append(files, added...)
	files = append(files, modified...)
	files = append(files, deleted...)
	return files
}

// classifyApplyPatchPaths splits an apply_patch envelope into added, modified,
// and deleted file paths. The grammar (codex-rs/apply-patch/src/parser.rs)
// supports renames via "*** Update File: old\n*** Move to: new", which we
// reclassify as a Delete on the source path and an Add on the destination.
// Add and Delete are sticky — subsequent Updates on the same path don't
// downgrade them. Each bucket is sorted for deterministic output.
func classifyApplyPatchPaths(input string) (added, modified, deleted []string) {
	bucket := make(map[string]string)
	var lastUpdate string
	for _, line := range strings.Split(input, "\n") {
		if m := applyPatchFileRegex.FindStringSubmatch(line); m != nil {
			verb := m[1]
			path := strings.TrimSpace(m[2])
			if path == "" {
				continue
			}
			if verb == applyPatchVerbUpdate {
				lastUpdate = path
			} else {
				lastUpdate = ""
			}
			if existing, ok := bucket[path]; ok {
				if existing == applyPatchVerbAdd || existing == applyPatchVerbDelete {
					continue
				}
			}
			bucket[path] = verb
			continue
		}
		if m := applyPatchMoveRegex.FindStringSubmatch(line); m != nil {
			target := strings.TrimSpace(m[1])
			if target == "" {
				continue
			}
			if lastUpdate != "" {
				if existing, ok := bucket[lastUpdate]; !ok || (existing != applyPatchVerbAdd && existing != applyPatchVerbDelete) {
					bucket[lastUpdate] = applyPatchVerbDelete
				}
			}
			if existing, ok := bucket[target]; !ok || (existing != applyPatchVerbAdd && existing != applyPatchVerbDelete) {
				bucket[target] = applyPatchVerbAdd
			}
			lastUpdate = ""
		}
	}
	for path, verb := range bucket {
		switch verb {
		case applyPatchVerbAdd:
			added = append(added, path)
		case applyPatchVerbUpdate:
			modified = append(modified, path)
		case applyPatchVerbDelete:
			deleted = append(deleted, path)
		}
	}
	sort.Strings(added)
	sort.Strings(modified)
	sort.Strings(deleted)
	return added, modified, deleted
}

// CalculateTokenUsage computes token usage from the transcript starting at the given line offset.
// Codex reports cumulative total_token_usage, so we compute the delta between the last
// token_count at/before the offset and the last token_count after the offset.
func (c *CodexAgent) CalculateTokenUsage(transcriptData []byte, fromOffset int) (*agent.TokenUsage, error) {
	var baselineUsage *tokenUsageData // last token_count at or before offset
	var lastUsage *tokenUsageData     // last token_count after offset
	apiCalls := 0
	lineNum := 0

	for _, lineData := range splitJSONL(transcriptData) {
		lineNum++

		var line rolloutLine
		if json.Unmarshal(lineData, &line) != nil {
			continue
		}
		if line.Type != rolloutLineTypeEventMsg {
			continue
		}
		var evt eventMsgPayload
		if json.Unmarshal(line.Payload, &evt) != nil {
			continue
		}
		if evt.Type != eventMsgTypeTokenCount || len(evt.Info) == 0 {
			continue
		}
		var info tokenCountInfo
		if json.Unmarshal(evt.Info, &info) != nil || info.TotalTokenUsage == nil {
			continue
		}

		if lineNum <= fromOffset {
			baselineUsage = info.TotalTokenUsage
		} else {
			lastUsage = info.TotalTokenUsage
			apiCalls++
		}
	}

	if lastUsage == nil {
		return nil, nil //nolint:nilnil // no usage data found
	}

	// Subtract baseline to get the delta for this checkpoint range
	inputTokens := lastUsage.InputTokens
	cacheReadTokens := lastUsage.CachedInputTokens
	outputTokens := lastUsage.OutputTokens
	if baselineUsage != nil {
		inputTokens -= baselineUsage.InputTokens
		cacheReadTokens -= baselineUsage.CachedInputTokens
		outputTokens -= baselineUsage.OutputTokens
	}

	freshInputTokens := inputTokens - cacheReadTokens
	if freshInputTokens < 0 {
		freshInputTokens = 0
	}

	return &agent.TokenUsage{
		InputTokens:     freshInputTokens,
		CacheReadTokens: cacheReadTokens,
		OutputTokens:    outputTokens,
		APICallCount:    apiCalls,
	}, nil
}

type rolloutAnalysis struct {
	ModifiedFiles   []string
	TerminalTurnIDs []string
	ExactTokenUsage *agent.TokenUsage
}

func analyzeRolloutForTurns(ctx context.Context, data []byte, observedTurns []string) rolloutAnalysis {
	var result rolloutAnalysis
	terminalValid := true
	scopeValid := true
	openTurn := ""
	seenTurns := make(map[string]struct{})
	seenFiles := make(map[string]struct{})
	var lastTokenSnapshot *exactTokenUsageData
	foundToken := false
	// Every token_count event carrying a usage snapshot is one model turn —
	// the same test CalculateTokenUsage applies when counting the parent's API
	// calls. Counting them here keeps a child's APICallCount comparable with
	// its parent's, and with the Claude Code and Droid subagent rollups, which
	// both sum their children's counts.
	tokenSnapshots := 0
	// The child's model comes from its own turn_context lines; a fork's
	// inherited ones fall below the start ordinal and are skipped with the rest
	// of the parent's history.
	var models modelTracker
	lines := splitJSONL(data)
	var localStartOrdinal *int
	inherited := false
	knownTurns := make(map[string]bool, len(observedTurns))
	for _, turnID := range observedTurns {
		knownTurns[turnID] = true
	}
	if len(lines) > 0 {
		var first rolloutLine
		if json.Unmarshal(lines[0], &first) == nil && first.Type == rolloutLineTypeSessionMeta {
			var meta sessionMetaPayload
			if json.Unmarshal(first.Payload, &meta) == nil {
				inherited = meta.ForkedFromID != ""
				if meta.SubagentHistoryStartOrdinal != nil && *meta.SubagentHistoryStartOrdinal >= 0 {
					localStartOrdinal = meta.SubagentHistoryStartOrdinal
				}
			}
		}
	}

	for _, lineData := range lines {
		if ctx.Err() != nil {
			return rolloutAnalysis{}
		}
		var line rolloutLine
		if json.Unmarshal(lineData, &line) != nil {
			terminalValid = false
			if localStartOrdinal != nil {
				scopeValid = false
			}
			continue
		}
		if localStartOrdinal != nil {
			if line.Ordinal == nil {
				scopeValid = false
				continue
			}
			if *line.Ordinal < *localStartOrdinal {
				continue
			}
		}
		if !inherited || localStartOrdinal != nil || knownTurns[openTurn] {
			for _, file := range extractFilesFromParsedLine(line) {
				if _, seen := seenFiles[file]; !seen {
					seenFiles[file] = struct{}{}
					result.ModifiedFiles = append(result.ModifiedFiles, file)
				}
			}
		}
		models.observe(line)
		if line.Type != rolloutLineTypeEventMsg {
			continue
		}

		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line.Payload, &header) != nil {
			terminalValid = false
			continue
		}
		if header.Type != eventMsgTypeTokenCount && header.Type != "task_started" && header.Type != "task_complete" && header.Type != "turn_aborted" {
			continue
		}
		var event eventMsgPayload
		if json.Unmarshal(line.Payload, &event) != nil {
			if header.Type != eventMsgTypeTokenCount {
				terminalValid = false
			} else {
				foundToken = true
				lastTokenSnapshot = nil
			}
			continue
		}
		switch header.Type {
		case eventMsgTypeTokenCount:
			foundToken = true
			lastTokenSnapshot = decodeTotalTokenUsage(event.Info)
			if lastTokenSnapshot != nil {
				tokenSnapshots++
				models.snapshot(lastTokenSnapshot)
			}
		case "task_started":
			// Forks copy an unfinished parent turn. A later explicit turn start
			// replaces that orphan; only balanced pairs can yield terminal IDs.
			if inherited && localStartOrdinal == nil && event.TurnID != nil && *event.TurnID != openTurn {
				openTurn = ""
			}
			if openTurn != "" || event.TurnID == nil || *event.TurnID == "" {
				terminalValid = false
				continue
			}
			if _, duplicate := seenTurns[*event.TurnID]; duplicate {
				terminalValid = false
				continue
			}
			openTurn = *event.TurnID
		case "task_complete", "turn_aborted":
			// An aborted turn (a user interrupt, or a daemon restart that
			// resumes in a new turn) has ended as surely as a completed one.
			if openTurn == "" || (event.TurnID != nil && (*event.TurnID == "" || *event.TurnID != openTurn)) {
				terminalValid = false
				continue
			}
			result.TerminalTurnIDs = append(result.TerminalTurnIDs, openTurn)
			seenTurns[openTurn] = struct{}{}
			openTurn = ""
		}
	}
	if !scopeValid {
		return rolloutAnalysis{}
	}
	if !terminalValid || openTurn != "" {
		result.TerminalTurnIDs = nil
	}
	if foundToken && (!inherited || localStartOrdinal != nil) {
		result.ExactTokenUsage = exactUsageFromSnapshot(lastTokenSnapshot)
		if result.ExactTokenUsage != nil {
			// Reported only alongside exact usage: an unusable final snapshot
			// makes the child's whole total unavailable, and a bare call count
			// with no tokens would read as a child that burned nothing.
			result.ExactTokenUsage.APICallCount = tokenSnapshots
			result.ExactTokenUsage = withChildModels(result.ExactTokenUsage, models.segments)
		}
	}
	return result
}

// modelSegment is a run of consecutive token snapshots taken while one model
// was current: last is the run's final cumulative snapshot.
type modelSegment struct {
	model string
	last  *exactTokenUsageData
	calls int
}

// modelTracker follows a rollout's current model (its turn_context lines) and
// groups the token snapshots taken under each into segments.
type modelTracker struct {
	current  string
	segments []modelSegment
}

// observe records the model a turn_context line names; other lines, and one
// that does not decode, leave the current model as it is.
func (m *modelTracker) observe(line rolloutLine) {
	if line.Type != rolloutLineTypeTurnContext {
		return
	}
	var turnContext struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(line.Payload, &turnContext) == nil {
		m.current = turnContext.Model
	}
}

// snapshot adds a token snapshot taken under the current model.
func (m *modelTracker) snapshot(snapshot *exactTokenUsageData) {
	if n := len(m.segments); n > 0 && m.segments[n-1].model == m.current {
		m.segments[n-1].last = snapshot
		m.segments[n-1].calls++
		return
	}
	m.segments = append(m.segments, modelSegment{model: m.current, last: snapshot, calls: 1})
}

// withChildModels records on exact (a child's whole-run usage) the model that
// produced it. A child that stayed on one model gets that model on its exact
// total, whatever its snapshots did. A child that switched model mid-run is
// split: each model is credited the growth of the cumulative snapshot while it
// was current. When that growth is not well-defined (a run's snapshot is
// unusable or smaller than the one before), exact is returned with no model
// rather than attributed to one.
func withChildModels(exact *agent.TokenUsage, segments []modelSegment) *agent.TokenUsage {
	if model, ok := singleModel(segments); ok {
		return types.LabelModel(exact, model)
	}
	var split *agent.TokenUsage
	prev := &agent.TokenUsage{}
	for _, seg := range segments {
		cur := exactUsageFromSnapshot(seg.last)
		if cur == nil || cur.InputTokens < prev.InputTokens || cur.CacheReadTokens < prev.CacheReadTokens || cur.OutputTokens < prev.OutputTokens {
			return exact
		}
		split = types.AddTokenUsage(split, &agent.TokenUsage{
			InputTokens:     cur.InputTokens - prev.InputTokens,
			CacheReadTokens: cur.CacheReadTokens - prev.CacheReadTokens,
			OutputTokens:    cur.OutputTokens - prev.OutputTokens,
			APICallCount:    seg.calls,
			Model:           seg.model,
		})
		prev = cur
	}
	if split == nil || split.InputTokens != exact.InputTokens || split.CacheReadTokens != exact.CacheReadTokens ||
		split.OutputTokens != exact.OutputTokens || split.APICallCount != exact.APICallCount {
		return exact
	}
	labelled := *exact
	labelled.Model, labelled.ByModel = split.Model, split.ByModel
	return &labelled
}

// singleModel reports the one model every segment ran on, if there is one.
func singleModel(segments []modelSegment) (string, bool) {
	if len(segments) == 0 {
		return "", false
	}
	for _, seg := range segments[1:] {
		if seg.model != segments[0].model {
			return "", false
		}
	}
	return segments[0].model, true
}

func extractFilesFromParsedLine(line rolloutLine) []string {
	switch line.Type {
	case rolloutLineTypeResponseItem:
		var payload responseItemPayload
		if json.Unmarshal(line.Payload, &payload) != nil || payload.Type != "custom_tool_call" || payload.Name != "apply_patch" {
			return nil
		}
		return extractFilesFromApplyPatch(payload.Input)
	case rolloutLineTypeEventMsg:
		var event eventMsgPayload
		if json.Unmarshal(line.Payload, &event) != nil || event.Type != "item_completed" {
			return nil
		}
		var item fileChangeItem
		if json.Unmarshal(event.Item, &item) != nil || item.Type != "FileChange" || item.Status != "completed" {
			return nil
		}
		files := make([]string, 0, len(item.Changes))
		for path := range item.Changes {
			if path != "" {
				files = append(files, path)
			}
		}
		sort.Strings(files)
		return files
	default:
		return nil
	}
}

// decodeTotalTokenUsage pulls the cumulative usage snapshot out of a
// token_count event's info payload, or nil when it is absent or malformed.
// The API-call count and the exact-usage read share it so both agree on what
// counts as a usage-bearing event.
func decodeTotalTokenUsage(info json.RawMessage) *exactTokenUsageData {
	if len(info) == 0 {
		return nil
	}
	var payload struct {
		TotalTokenUsage *exactTokenUsageData `json:"total_token_usage"`
	}
	if json.Unmarshal(info, &payload) != nil {
		return nil
	}
	return payload.TotalTokenUsage
}

// exactUsageFromSnapshot converts a decoded snapshot into usage, rejecting any
// snapshot whose fields are absent or mutually inconsistent.
func exactUsageFromSnapshot(usage *exactTokenUsageData) *agent.TokenUsage {
	if usage == nil {
		return nil
	}
	if usage.InputTokens == nil || usage.CachedInputTokens == nil || usage.OutputTokens == nil {
		return nil
	}
	input, cached, output := *usage.InputTokens, *usage.CachedInputTokens, *usage.OutputTokens
	if input < 0 || cached < 0 || output < 0 || cached > input {
		return nil
	}
	if usage.ReasoningOutputTokens != nil && (*usage.ReasoningOutputTokens < 0 || *usage.ReasoningOutputTokens > output) {
		return nil
	}
	if usage.TotalTokens != nil && (*usage.TotalTokens < 0 || *usage.TotalTokens != input+output) {
		return nil
	}
	return &agent.TokenUsage{InputTokens: input - cached, CacheReadTokens: cached, OutputTokens: output}
}

// ExtractWithSubagentInventoryUnderHome is ExtractWithSubagentInventory with
// child rollouts looked up in the live and archived session stores beneath
// home, replacing any RolloutRoots override. home must have passed
// agent.ResolveTrustedHome.
func (c *CodexAgent) ExtractWithSubagentInventoryUnderHome(ctx context.Context, parent []byte, fromOffset int, refs []agent.SubagentReference, home string) (agent.InventoryExtraction, error) {
	scoped := *c // a shallow copy: CodexAgent holds no locks
	scoped.RolloutRoots = codexHomeLayout().StoresUnder(home)
	return scoped.ExtractWithSubagentInventory(ctx, parent, fromOffset, refs)
}

var _ agent.HomeScopedInventoryExtractor = (*CodexAgent)(nil)

// ExtractWithSubagentInventory gathers evidence only for refs supplied by the
// caller's authoritative ledger. It never discovers children from transcript
// text, filenames, timestamps, or token-count events.
func (c *CodexAgent) ExtractWithSubagentInventory(ctx context.Context, parent []byte, fromOffset int, refs []agent.SubagentReference) (agent.InventoryExtraction, error) {
	var result agent.InventoryExtraction
	parentUsage, err := c.CalculateTokenUsage(parent, fromOffset)
	if err != nil {
		return result, err
	}
	complete := true
	var childTotal *agent.TokenUsage
	result.Children = make([]agent.SubagentAnalysis, len(refs))
	unresolvedIDs := make(map[string]struct{})
	for index, ref := range refs {
		if loaded, ok := c.loadDirectRollout(ctx, ref); ok {
			// Analyze and release each direct body before reading the next child.
			result.Children[index] = analyzeLoadedChild(ctx, ref, loaded)
		} else {
			result.Children[index].AgentID = ref.AgentID
			if ref.AgentID != "" {
				unresolvedIDs[ref.AgentID] = struct{}{}
			}
		}
	}
	fallback, fallbackErr := c.scanFallbackRollouts(ctx, unresolvedIDs)
	if fallbackErr != nil {
		fallback = nil
		logging.Debug(ctx, "codex: fallback rollout scan incomplete", slog.String("error", fallbackErr.Error()))
	}
	for index, ref := range refs {
		if result.Children[index].ResolvedPath == "" {
			result.Children[index] = analyzeLoadedChild(ctx, ref, fallback[ref.AgentID])
		}
		child := result.Children[index]
		if child.TokenUsage == nil {
			complete = false
		} else {
			childTotal = types.AddTokenUsage(childTotal, child.TokenUsage)
		}
	}
	result.TokenUsage = types.WithClearedSubagentTokens(parentUsage, complete)
	if complete && len(refs) > 0 {
		result.TokenUsage.SubagentTokens = childTotal
	}
	return result, nil
}

func analyzeLoadedChild(ctx context.Context, ref agent.SubagentReference, loaded loadedRollout) agent.SubagentAnalysis {
	analysis := agent.SubagentAnalysis{AgentID: ref.AgentID, ResolvedPath: loaded.Path}
	if loaded.Path == "" {
		return analysis
	}
	rollout := analyzeRolloutForTurns(ctx, loaded.Data, ref.ObservedTurnIDs)
	analysis.ModifiedFiles = rollout.ModifiedFiles
	analysis.TerminalTurnIDs = rollout.TerminalTurnIDs
	analysis.TokenUsage = rollout.ExactTokenUsage
	return analysis
}

// ExtractPrompts returns user prompts from the transcript starting at the given offset.
func (c *CodexAgent) ExtractPrompts(sessionRef string, fromOffset int) ([]string, error) {
	data, err := os.ReadFile(sessionRef) //nolint:gosec // Path comes from agent hook input
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read transcript: %w", err)
	}

	var prompts []string
	lineNum := 0

	for _, lineData := range splitJSONL(data) {
		lineNum++
		if lineNum <= fromOffset {
			continue
		}

		var line rolloutLine
		if json.Unmarshal(lineData, &line) != nil {
			continue
		}

		if line.Type != rolloutLineTypeResponseItem {
			continue
		}

		var payload responseItemPayload
		if json.Unmarshal(line.Payload, &payload) != nil {
			continue
		}

		if payload.Type != itemTypeMessage || payload.Role != messageRoleUser {
			continue
		}

		// Extract text from content items
		var items []contentItem
		if json.Unmarshal(payload.Content, &items) != nil {
			continue
		}
		for _, item := range items {
			text := strings.TrimSpace(item.Text)
			if text != "" && item.Type == "input_text" {
				prompts = append(prompts, text)
			}
		}
	}

	return prompts, nil
}

// SanitizePortableTranscript strips what Entire must not keep in its copy of a
// Codex rollout: encrypted history fragments that cannot be replayed outside
// their original session, and the instruction text Codex attaches to its model
// requests (its base instructions and the AGENTS.md files it loads), which
// comes from outside the conversation and can carry a developer's private
// notes. Codex re-reads its instructions when it resumes a rollout without them.
func SanitizePortableTranscript(data []byte) []byte {
	if !mayNeedSanitizing(data) {
		return data
	}

	// Rewrite lines in place and join them back exactly as they were split, so
	// blank lines and the final newline survive: checkpoint offsets count lines,
	// and the redaction cache only reuses content that ends in a newline.
	lines := bytes.Split(data, []byte("\n"))
	changed := false
	var s rolloutSanitizer
	for i, raw := range lines {
		lineData := bytes.TrimSpace(raw)
		if len(lineData) == 0 {
			continue
		}
		if updated := s.sanitizeLine(lineData); !bytes.Equal(updated, lineData) {
			lines[i] = updated
			changed = true
		}
	}

	// Nothing to strip: hand back the original bytes rather than paying the
	// join copy. Callers rely on this being cheap — sanitization is
	// idempotent precisely so every storage path can call it without tracking
	// whether an upstream path already did.
	if !changed {
		return data
	}
	return bytes.Join(lines, []byte("\n"))
}

// sanitizeMarkers are the substrings that gate every transformation
// sanitizeLine performs: dropping "compaction"/"compaction_summary" items,
// rewriting "compacted" lines, deleting "encrypted_content" from "reasoning"
// items, dropping "encrypted_content" parts from "agent_message" items, and
// blanking instruction text. A transcript containing none of them cannot be
// altered, so one scan lets us skip unmarshalling every line.
//
// Deliberately over-broad ("compact" covers compacted/compaction/
// compaction_summary): a false positive just falls through to the full pass, while
// a false negative would silently skip sanitization.
var sanitizeMarkers = [][]byte{
	[]byte("encrypted_content"),
	[]byte("compact"),
	[]byte("reasoning"),
	[]byte("base_instructions"),
	[]byte("agents_md"),
	[]byte("AGENTS.md"),
	[]byte("user_instructions"),
}

func mayNeedSanitizing(data []byte) bool {
	for _, marker := range sanitizeMarkers {
		if bytes.Contains(data, marker) {
			return true
		}
	}
	return false
}

// SanitizeTranscriptForStorage implements agent.TranscriptSanitizer. Codex rollouts
// embed encrypted reasoning payloads and compaction blobs that are bound to the
// originating session, so Entire strips them from its stored copy while leaving
// Codex's own rollout file untouched.
func (c *CodexAgent) SanitizeTranscriptForStorage(data []byte) []byte {
	return SanitizePortableTranscript(data)
}

// rolloutSanitizer carries what one pass over a rollout has to remember between
// lines.
type rolloutSanitizer struct {
	// baseInstructions is the text session_meta recorded before it was blanked.
	// Codex repeats it verbatim as a developer message, which has no other mark
	// telling it apart from the developer messages that must stay.
	baseInstructions string
}

func (s *rolloutSanitizer) sanitizeLine(lineData []byte) []byte {
	var line rolloutLine
	if err := json.Unmarshal(lineData, &line); err != nil {
		return lineData
	}
	switch line.Type {
	case "compacted":
		return s.sanitizeCompactedLine(line)
	case rolloutLineTypeSessionMeta:
		return s.blankBaseInstructions(lineData, line)
	case rolloutLineTypeWorldState:
		return blankAgentsMDState(lineData, line)
	case rolloutLineTypeTurnContext:
		return blankTurnUserInstructions(lineData, line)
	case rolloutLineTypeResponseItem:
	default:
		return lineData
	}

	var payload map[string]any
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return lineData
	}

	itemType, ok := payload["type"].(string)
	if !ok {
		return lineData
	}
	switch itemType {
	case "reasoning", "compaction", "compaction_summary":
		// Strip the non-replayable payload but KEEP the line. Dropping these lines
		// (as this used to) shortened the stored transcript relative to the agent's
		// rollout, while CheckpointTranscriptStart is counted on the rollout — so
		// every offset into a stored Codex transcript was off by the number of
		// dropped lines before it. Stripping in place keeps the two line numberings
		// identical, which is what the offset's five consumers assume.
		//
		// Nested compaction items inside a "compacted" line's replacement_history
		// are still removed outright (see sanitizeHistoryItems): those are array
		// elements within a single line, so removing them cannot shift line numbers.
		delete(payload, "encrypted_content")
	case itemTypeAgentMessage:
		// Multi-agent messages carry their plaintext as input_text parts and a
		// session-bound Fernet ciphertext as an "encrypted_content" part. Drop
		// only that part; the line and its readable parts stay, so line numbering
		// is unchanged. Untouched lines keep their original bytes.
		if !stripEncryptedContentParts(payload) {
			return lineData
		}
	case itemTypeMessage:
		if !s.blankInstructionParts(payload) {
			return lineData
		}
		return rewriteRolloutPayload(lineData, payload)
	default:
		return lineData
	}

	encodedPayload, err := json.Marshal(payload)
	if err != nil {
		return lineData
	}
	line.Payload = encodedPayload

	encodedLine, err := json.Marshal(line)
	if err != nil {
		return lineData
	}
	return encodedLine
}

// blankBaseInstructions empties session_meta's base_instructions text and
// remembers it for the developer message that repeats it.
func (s *rolloutSanitizer) blankBaseInstructions(lineData []byte, line rolloutLine) []byte {
	var payload map[string]any
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return lineData
	}
	base, ok := payload["base_instructions"].(map[string]any)
	if !ok {
		return lineData
	}
	text, ok := base["text"].(string)
	if !ok || text == "" {
		return lineData
	}
	s.baseInstructions = text
	base["text"] = ""
	return rewriteRolloutPayload(lineData, payload)
}

// blankTurnUserInstructions empties the user_instructions a turn_context line
// repeats. Codex 0.132 and older record there the developer's own AGENTS.md
// followed by the repository's. developer_instructions stays: it holds Codex's
// built-in desktop context, not the developer's text.
func blankTurnUserInstructions(lineData []byte, line rolloutLine) []byte {
	var payload map[string]any
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return lineData
	}
	text, ok := payload["user_instructions"].(string)
	if !ok || text == "" {
		return lineData
	}
	payload["user_instructions"] = ""
	return rewriteRolloutPayload(lineData, payload)
}

// blankAgentsMDState empties the AGENTS.md text a world_state line snapshots.
func blankAgentsMDState(lineData []byte, line rolloutLine) []byte {
	var payload map[string]any
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return lineData
	}
	state, ok := payload["state"].(map[string]any)
	if !ok {
		return lineData
	}
	agentsMD, ok := state["agents_md"].(map[string]any)
	if !ok {
		return lineData
	}
	text, ok := agentsMD["text"].(string)
	if !ok || text == "" {
		return lineData
	}
	agentsMD["text"] = ""
	return rewriteRolloutPayload(lineData, payload)
}

// blankInstructionParts empties the text parts of a message item that hold
// instruction text: an AGENTS.md dump in a user message, or the base
// instructions repeated as a developer message. The item and its other parts
// stay. It reports whether it changed anything.
func (s *rolloutSanitizer) blankInstructionParts(item map[string]any) bool {
	parts, ok := item["content"].([]any)
	if !ok {
		return false
	}
	role, ok := item["role"].(string)
	if !ok {
		return false
	}
	changed := false
	for _, part := range parts {
		partMap, ok := part.(map[string]any)
		if !ok {
			continue
		}
		text, ok := partMap["text"].(string)
		if !ok || text == "" {
			continue
		}
		repeatsBase := role == messageRoleDeveloper && s.baseInstructions != "" && text == s.baseInstructions
		if repeatsBase || (role == messageRoleUser && transcriptlib.IsInstructionFileDump(text)) {
			partMap["text"] = ""
			changed = true
		}
	}
	return changed
}

// rewriteRolloutPayload re-encodes lineData with its payload replaced, keeping
// every other top-level field and writing kept text as it was (no HTML
// escaping). It returns lineData unchanged if the line cannot be re-encoded.
func rewriteRolloutPayload(lineData []byte, payload map[string]any) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(lineData, &fields); err != nil {
		return lineData
	}
	encodedPayload, err := jsonutil.MarshalWithNoHTMLEscape(payload)
	if err != nil {
		return lineData
	}
	fields["payload"] = encodedPayload
	encodedLine, err := jsonutil.MarshalWithNoHTMLEscape(fields)
	if err != nil {
		return lineData
	}
	return encodedLine
}

func (s *rolloutSanitizer) sanitizeCompactedLine(line rolloutLine) []byte {
	var payload map[string]any
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return mustMarshalRolloutLine(line)
	}

	replacementHistory, ok := payload["replacement_history"].([]any)
	if !ok {
		return mustMarshalRolloutLine(line)
	}

	sanitizedHistory := s.sanitizeHistoryItems(replacementHistory)
	payload["replacement_history"] = sanitizedHistory

	encodedPayload, err := json.Marshal(payload)
	if err != nil {
		return mustMarshalRolloutLine(line)
	}
	line.Payload = encodedPayload

	return mustMarshalRolloutLine(line)
}

func (s *rolloutSanitizer) sanitizeHistoryItems(items []any) []any {
	sanitized := make([]any, 0, len(items))
	for _, item := range items {
		itemMap, ok := item.(map[string]any)
		if !ok {
			sanitized = append(sanitized, item)
			continue
		}

		itemType, ok := itemMap["type"].(string)
		if !ok {
			sanitized = append(sanitized, itemMap)
			continue
		}
		switch itemType {
		case "reasoning":
			delete(itemMap, "encrypted_content")
		case itemTypeAgentMessage:
			stripEncryptedContentParts(itemMap)
		case itemTypeMessage:
			s.blankInstructionParts(itemMap)
		case "compaction", "compaction_summary":
			continue
		}

		sanitized = append(sanitized, itemMap)
	}
	return sanitized
}

// stripEncryptedContentParts removes every {"type":"encrypted_content"} element
// from item's "content" array and reports whether it removed any.
func stripEncryptedContentParts(item map[string]any) bool {
	parts, ok := item["content"].([]any)
	if !ok {
		return false
	}
	kept := make([]any, 0, len(parts))
	for _, part := range parts {
		if partMap, ok := part.(map[string]any); ok && partMap["type"] == "encrypted_content" {
			continue
		}
		kept = append(kept, part)
	}
	if len(kept) == len(parts) {
		return false
	}
	item["content"] = kept
	return true
}

func mustMarshalRolloutLine(line rolloutLine) []byte {
	encodedLine, err := json.Marshal(line)
	if err != nil {
		return nil
	}
	return encodedLine
}

// splitJSONL splits JSONL bytes into individual lines, skipping empty lines.
func splitJSONL(data []byte) [][]byte {
	var lines [][]byte
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			lines = append(lines, line)
		}
	}
	return lines
}

func parseSessionStartTime(data []byte) (time.Time, error) {
	lines := splitJSONL(data)
	if len(lines) == 0 {
		return time.Time{}, errors.New("transcript is empty")
	}

	var line rolloutLine
	if err := json.Unmarshal(lines[0], &line); err != nil {
		return time.Time{}, fmt.Errorf("parse first transcript line: %w", err)
	}
	if line.Type != rolloutLineTypeSessionMeta {
		return time.Time{}, fmt.Errorf("first transcript line is %q, want session_meta", line.Type)
	}

	var meta sessionMetaPayload
	if err := json.Unmarshal(line.Payload, &meta); err != nil {
		return time.Time{}, fmt.Errorf("parse session_meta payload: %w", err)
	}
	if meta.Timestamp == "" {
		return time.Time{}, errors.New("session_meta timestamp is empty")
	}

	startTime, err := time.Parse(time.RFC3339Nano, meta.Timestamp)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse session_meta timestamp %q: %w", meta.Timestamp, err)
	}
	return startTime, nil
}
