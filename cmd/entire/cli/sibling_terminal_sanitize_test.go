package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// These tests encode the terminal-safety contract for every renderer that
// prints checkpoint metadata or session state outside the tokens reports
// (which are covered by tokens_sanitize_test.go). The values below are what
// an attacker who can push the checkpoints ref (or a steered agent) can
// author; none of them may reach the terminal as escape sequences or bidi
// controls.

func assertTerminalClean(t *testing.T, out string) {
	t.Helper()
	if strings.ContainsRune(out, '\x1b') {
		t.Fatalf("raw ANSI escape sequence reached the terminal:\n%q", out)
	}
	if strings.ContainsRune(out, '\u202E') {
		t.Fatalf("bidi format rune reached the terminal:\n%q", out)
	}
	if strings.Contains(out, "\nINJECTED") || strings.Contains(out, "\nForged") {
		t.Fatalf("metadata value forged a new output line:\n%q", out)
	}
}

func TestAttributionRendersSanitizedMetadata(t *testing.T) {
	t.Parallel()

	line := attributionLine{
		Status:    lineStatusCheckpoint,
		Agent:     "claude\x1b[2J\x1b[1;1HINJECTED", // CSI: clear screen + forge text
		Model:     "sonnet-4\u202Eevil\u202C",       // bidi: visual reversal
		SessionID: "sess\x1b]52;c;QVRUQUNL\x07",     // OSC 52: clipboard overwrite
		CommitSHA: "abc123",
	}

	var buf bytes.Buffer
	renderAttributionLineWhy(&buf, "main.go", line)
	assertTerminalClean(t, buf.String())
}

func TestSessionInfoRendersSanitizedMetadata(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID: "sess\x1b]8;;http://evil.example\x07click\x1b]8;;\x07", // OSC 8: phishing link
		AgentType: types.AgentType("claude\x1b[2JForged"),
		ModelName: "sonnet-4\u202Eevil\u202C",
	}

	var buf bytes.Buffer
	if err := writeSessionInfoText(&buf, state, "active", strategy.ResolutionNone); err != nil {
		t.Fatalf("render failed: %v", err)
	}
	assertTerminalClean(t, buf.String())
}

func TestDisplayRestoredSessionsSanitizesSessionID(t *testing.T) {
	t.Parallel()

	// The single-session path prints the restored session ID before any agent
	// resolution, so the hostile ID reaches the writer even if the agent type
	// does not resolve.
	restored := []strategy.RestoredSession{{
		SessionID: "sess\x1b]52;c;QVRUQUNL\x07\nForged resume line",
		Agent:     types.AgentType("claude-code"),
	}}

	var buf bytes.Buffer
	_ = displayRestoredSessions(&buf, restored) // agent resolution errors are not the subject here
	assertTerminalClean(t, buf.String())
}
