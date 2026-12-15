package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/entireio/cli/internal/transcript/pijsonl"
)

// PiAccountingOptions supplies finite limits and an ordered input-selection policy.
// Lines must be shorter than MaxLineBytes (including CR, excluding newline).
// MaxLineBytes cannot exceed the native 10 MiB ceiling. Nonempty ToolInputKeys
// requires a positive MaxToolInputBytes; empty keys select no input.
type PiAccountingOptions struct {
	MaxLineBytes      int
	MaxEntries        int
	MaxChargedBytes   int64
	ToolInputKeys     []string
	MaxToolInputBytes int
}

// PiAccounting is final active-branch accounting, without display bodies.
// ChargedBytes is cumulative logical retained-state charging, not heap usage.
type PiAccounting struct {
	Messages     []PiAccountingMessage
	Lines        int
	Entries      int
	ChargedBytes int64
}

// PiAccountingMessage describes a visible user or assistant message.
// Usage distinguishes absent reporting (nil) from reported zero counts.
type PiAccountingMessage struct {
	ID, Role, Timestamp string
	Usage               *CallUsage
	Tools               []PiAccountingTool
}

// PiAccountingTool contains only call identity and caller-selected input.
type PiAccountingTool struct {
	ID, Name, Input string
	InputTruncated  bool
}

// PiAccountingLimitError rejects input rather than returning partial accounting.
// Observed is a lower bound when scanning stops at the line limit or an
// arithmetic overflow would exceed int64 (reported as math.MaxInt64).
type PiAccountingLimitError struct {
	Resource        string
	Line            int
	Limit, Observed int64
}

func (e *PiAccountingLimitError) Error() string {
	return fmt.Sprintf("pi accounting %s limit at line %d: limit %d, observed %d", e.Resource, e.Line, e.Limit, e.Observed)
}

type piAccountingReader struct {
	opts     PiAccountingOptions
	result   PiAccounting
	parent   map[string]string
	hasTree  bool
	tip      string
	order    []string
	messages map[string]*PiAccountingMessage // nil preserves an invisible entry's position
}

// ReadPiAccounting reads a complete native Pi session without closing r. Empty
// input succeeds; otherwise the first nonblank line must be a valid session
// header. All failures return a nil result. Bounds apply before JSON decoding
// (lines) and before retaining topology or projected accounting state.
func ReadPiAccounting(r io.Reader, opts PiAccountingOptions) (*PiAccounting, error) {
	if opts.MaxLineBytes <= 0 || opts.MaxLineBytes > pijsonl.MaxScannerLine || opts.MaxEntries <= 0 || opts.MaxChargedBytes <= 0 || (len(opts.ToolInputKeys) > 0 && opts.MaxToolInputBytes <= 0) {
		return nil, errors.New("pi accounting requires positive finite limits within the native line ceiling")
	}
	a := piAccountingReader{opts: opts, parent: map[string]string{}, messages: map[string]*PiAccountingMessage{}}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, min(4096, opts.MaxLineBytes+1)), opts.MaxLineBytes+1)
	scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
		n := bytes.IndexByte(data, '\n')
		if n < 0 {
			n = len(data)
		}
		if n >= opts.MaxLineBytes {
			return 0, nil, &PiAccountingLimitError{Resource: "line_bytes", Line: a.result.Lines + 1, Limit: int64(opts.MaxLineBytes), Observed: int64(opts.MaxLineBytes)}
		}
		if n < len(data) {
			return n + 1, data[:n], nil
		}
		if eof && n > 0 {
			return n, data, nil
		}
		return 0, nil, nil
	})
	header := false
	for scanner.Scan() {
		a.result.Lines++
		line := scanner.Bytes()
		if !header {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			if !piValidSessionHeader(line) {
				return nil, fmt.Errorf("invalid pi session header at line %d", a.result.Lines)
			}
			header = true
		}
		if err := a.consume(line); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read pi accounting: %w", err)
	}
	active := piActiveBranch(a.parent, a.hasTree, a.tip)
	for _, id := range a.order {
		if m := a.messages[id]; m != nil && (active == nil || active[id]) {
			a.result.Messages = append(a.result.Messages, *m)
		}
	}
	return &a.result, nil
}

// Fixed private charges bound event/tool cardinality, including replacements
// and empty tools. Scalar bytes are added separately; nothing is refunded.
func (a *piAccountingReader) charge(n int64) error {
	if n > a.opts.MaxChargedBytes-a.result.ChargedBytes {
		observed := int64(math.MaxInt64)
		if n <= math.MaxInt64-a.result.ChargedBytes {
			observed = a.result.ChargedBytes + n
		}
		return &PiAccountingLimitError{Resource: "charged_bytes", Line: a.result.Lines, Limit: a.opts.MaxChargedBytes, Observed: observed}
	}
	a.result.ChargedBytes += n
	return nil
}

func (a *piAccountingReader) consume(line []byte) error {
	var n piNode
	if json.Unmarshal(line, &n) != nil || n.ID == "" {
		return nil //nolint:nilerr // Invalid topology is omitted, matching PiAdapter.
	}
	if a.result.Entries >= a.opts.MaxEntries {
		observed := int64(a.result.Entries)
		if observed < math.MaxInt64 {
			observed++
		}
		return &PiAccountingLimitError{Resource: "entries", Line: a.result.Lines, Limit: int64(a.opts.MaxEntries), Observed: observed}
	}
	charge := int64(256) + int64(len(n.ID))
	if n.ParentID != nil {
		charge += int64(len(*n.ParentID))
	}
	if err := a.charge(charge); err != nil {
		return err
	}
	a.result.Entries++
	if n.ParentID != nil {
		a.parent[n.ID] = *n.ParentID
		a.hasTree = a.hasTree || *n.ParentID != ""
	}
	if n.Type != pijsonl.EntryTypeMessage {
		return nil
	}
	a.tip = n.ID
	e, ok := piDecodeEntry(line)
	if !ok {
		return nil
	}
	e.ID = n.ID // topology and projection share the charged ID allocation
	m, err := a.project(e)
	if err != nil {
		return err
	}
	if _, seen := a.messages[n.ID]; !seen {
		a.order = append(a.order, n.ID)
	}
	a.messages[n.ID] = m
	return nil
}

func (a *piAccountingReader) project(e pijsonl.Entry) (*PiAccountingMessage, error) {
	var usage *CallUsage
	visible := false
	switch e.Message.Role {
	case pijsonl.RoleUser:
		visible = pijsonl.DecodeStringContent(e.Message.Content) != ""
		if !visible {
			items, _ := piContentItems(e.Message.Content)
			for _, item := range items {
				visible = visible || piUserItemVisible(item)
			}
		}
	case pijsonl.RoleAssistant:
		_, visible = piAssistantCalls(e.Message.Content)
		usage = piCallUsage(e.Message)
		visible = visible || piUsageHasCounts(usage)
	}
	if !visible {
		return nil, nil //nolint:nilnil // A valid invisible replacement clears the old projection; it is not an error.
	}
	charge := int64(len(e.Message.Role)) + int64(len(e.Timestamp))
	if usage != nil {
		charge += int64(len(usage.Model))
	}
	if err := a.charge(charge); err != nil {
		return nil, err
	}
	m := &PiAccountingMessage{ID: e.ID, Role: e.Message.Role, Timestamp: e.Timestamp, Usage: usage}
	if e.Message.Role == pijsonl.RoleAssistant {
		items, _ := piContentItems(e.Message.Content)
		for _, item := range items {
			if item.Type != piContentTypeToolCall {
				continue
			}
			tool := PiAccountingTool{ID: item.ID, Name: piNormalizeToolName(item.Name)}
			tool.Input, tool.InputTruncated = a.toolInput(item.Arguments)
			charge := int64(128) + int64(len(tool.ID)) + int64(len(tool.Name)) + int64(len(tool.Input))
			if err := a.charge(charge); err != nil {
				return nil, err
			}
			m.Tools = append(m.Tools, tool)
		}
	}
	return m, nil
}

func (a *piAccountingReader) toolInput(raw json.RawMessage) (string, bool) {
	if len(a.opts.ToolInputKeys) == 0 {
		return "", false
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) != nil {
		return "", false
	}
	for _, key := range a.opts.ToolInputKeys {
		var value string
		if json.Unmarshal(args[key], &value) != nil || value == "" {
			continue
		}
		truncated := len(value) > a.opts.MaxToolInputBytes
		if truncated {
			end := a.opts.MaxToolInputBytes
			for end > 0 && !utf8.RuneStart(value[end]) {
				end--
			}
			value = value[:end]
		}
		// A short substring must not retain the full decoded argument string.
		return strings.Clone(value), truncated
	}
	return "", false
}
