package transcript

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Turn anchors tie a turn in an agent's own session log to Entire's session
// state. The CLI injects the anchor text into the agent's context at the start
// of every turn, as the first line of the injected text, and the agent stores
// that text in its session log right after the turn's user message. Converting
// a session log turns each stored anchor into an anchor line (TypeAnchor),
// placed where the agent stored it.

// TurnAnchorVersion is the version written into every turn anchor's text.
// Bump it only for a change a v1 parser would misread; old anchors stay in
// stored session logs forever, so parsers accept every version written.
const TurnAnchorVersion = 1

// TypeAnchor is the type of an anchor line, and BlockAnchor the type of the
// one content block that line holds.
const (
	TypeAnchor  = "anchor"
	BlockAnchor = "anchor"
)

// TurnAnchor is a parsed turn anchor. Session is
// "<agent name>:<agent session ID>", and Turn is the TurnID the CLI generated
// for the turn that the anchor starts (checkpoint metadata's turn_id).
type TurnAnchor struct {
	Session string `json:"session"`
	Turn    string `json:"turn"`
}

// turnAnchorPattern matches a v1 anchor's text exactly. Every value is a
// token as isTurnAnchorToken accepts it, so the text needs no escaping.
var turnAnchorPattern = regexp.MustCompile(fmt.Sprintf(
	`^<entire-anchor v="1" session="(%[1]s:%[1]s)" turn="(%[1]s)"/>$`,
	fmt.Sprintf(`[A-Za-z0-9._-]{1,%d}`, MaxTurnAnchorTokenLen)))

// FormatTurnAnchor renders the anchor text the CLI injects:
//
//	<entire-anchor v="1" session="claude-code:6f1d0c2e-…" turn="a1b2c3d4e5f6"/>
//
// It is a single line with a fixed attribute order and no escaping, so
// ParseTurnAnchor matches it exactly. Values that would need escaping are
// refused instead, and the caller injects no anchor for that turn.
func FormatTurnAnchor(agentName, agentSessionID, turnID string) (string, error) {
	if !isTurnAnchorToken(agentName) {
		return "", fmt.Errorf("agent name %q cannot be used in a turn anchor", agentName)
	}
	if !isTurnAnchorToken(agentSessionID) {
		return "", errors.New("agent session ID cannot be used in a turn anchor")
	}
	if !isTurnAnchorToken(turnID) {
		return "", errors.New("turn ID cannot be used in a turn anchor")
	}
	return fmt.Sprintf(`<entire-anchor v="%d" session="%s:%s" turn="%s"/>`,
		TurnAnchorVersion, agentName, agentSessionID, turnID), nil
}

// ParseTurnAnchor reads the turn anchor that starts text, the context the CLI
// injected for a turn. Only the first line counts, and it must be the anchor
// exactly, so an anchor quoted further down (in a prompt, a file, or another
// hook's output) is not taken for one. False when text does not start with a
// v1 anchor.
func ParseTurnAnchor(text string) (TurnAnchor, bool) {
	first, _, _ := strings.Cut(text, "\n")
	m := turnAnchorPattern.FindStringSubmatch(strings.TrimSuffix(first, "\r"))
	if m == nil {
		return TurnAnchor{}, false
	}
	return TurnAnchor{Session: m[1], Turn: m[2]}, true
}

// MaxTurnAnchorTokenLen caps each anchor value (agent name, agent session ID,
// turn ID). Real values are far shorter; the cap is fixed with v1 because
// tightening it later would reject anchors already stored in session logs.
const MaxTurnAnchorTokenLen = 128

// isTurnAnchorToken reports whether s is 1 to MaxTurnAnchorTokenLen characters,
// all of which need no escaping inside a double-quoted attribute and cannot
// end the anchor's line: ASCII letters, digits, '.', '_' and '-'.
func isTurnAnchorToken(s string) bool {
	if s == "" || len(s) > MaxTurnAnchorTokenLen {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// validTurnAnchor reports whether a can be written as an anchor: Session is
// two tokens joined by ':' and Turn is one token, as ParseTurnAnchor returns.
func validTurnAnchor(a TurnAnchor) bool {
	agentName, agentSessionID, ok := strings.Cut(a.Session, ":")
	return ok && isTurnAnchorToken(agentName) && isTurnAnchorToken(agentSessionID) && isTurnAnchorToken(a.Turn)
}

// anchorBlock is the one content block of an anchor line.
type anchorBlock struct {
	Type    string `json:"type"`
	Session string `json:"session"`
	Turn    string `json:"turn"`
}

// anchorContent is an anchor line's content: one BlockAnchor block.
func anchorContent(a TurnAnchor) json.RawMessage {
	return mustJSON([]anchorBlock{{Type: BlockAnchor, Session: a.Session, Turn: a.Turn}})
}

// anchorRecord is the OpAnchor record for an anchor the agent stored under
// sourceID (empty when the agent gave it none), keyed by key.
func anchorRecord(key, sourceID string, ts json.RawMessage, a TurnAnchor) Record {
	return Record{Op: OpAnchor, ID: key, SourceID: sourceID, TS: ts, Anchor: &a}
}

// Anchor returns the turn anchor an anchor line carries. False for any other
// line, and for an anchor line whose block does not hold a valid anchor.
func (l Line) Anchor() (TurnAnchor, bool) {
	if l.Type != TypeAnchor {
		return TurnAnchor{}, false
	}
	for _, b := range l.Blocks {
		if b.Type != BlockAnchor {
			continue
		}
		var a TurnAnchor
		if json.Unmarshal(b.Raw, &a) != nil || !validTurnAnchor(a) {
			return TurnAnchor{}, false
		}
		return a, true
	}
	return TurnAnchor{}, false
}
