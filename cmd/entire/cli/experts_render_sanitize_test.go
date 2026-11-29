package cli

import (
	"bytes"
	"strings"
	"testing"
)

// The provenance fields aggregated into expert responses (agent labels,
// session IDs, branches, skills, MCP server names) are derived from
// checkpoint metadata that an attacker with push access can craft — the
// GHSA-ccf9-h2wr-2rj3 threat model. Every renderer of that data must strip
// terminal control sequences, OSC payloads and bidi controls.

func expertsStrPtr(s string) *string { return &s }

// hostileExpertsResponse builds the response struct directly so every field
// class the renderers print carries a hostile payload: OSC 52 (clipboard
// overwrite), OSC 8 (phishing links), CSI (screen forgery), C1 controls and
// bidi overrides.
func hostileExpertsResponse() expertsResponse {
	agent := "codex\x1b[6n"
	model := "sonnet-4\u009B2K"
	return expertsResponse{
		RepoFullName: "acme/\x1b]52;c;QVRUQUNL\x07",
		Scopes:       []string{"src/\x1b[2Kmain.go"},
		Query:        expertsStrPtr("fix\x1b[3g bug"),
		Branch:       "main\x1b[2J\x1b[1;1HINJECTED",
		Source:       "db",
		Profiles: []expertsProfile{{
			AgentID:      "codex\x1b[6n",
			AgentLabel:   "claude\x1b[2JFORGED",
			RawAgents:    []string{"codex\x1b]8;;http://evil\x07"},
			Models:       []string{"sonnet-4\u202Eevil\u202C"},
			Labels:       []expertsFacetCount{{Name: "label\x1b[K", Count: 1}},
			Skills:       []expertsFacetCount{{Name: "skill\x1b]8;;http://phish\x07", Count: 1}},
			ToolMix:      []expertsFacetCount{{Name: "shell\u202Eevil\u202C", Count: 2}},
			MCPServers:   []expertsFacetCount{{Name: "mcp\u009B2K", Count: 1}},
			SessionCount: 1,
			MatchedFiles: []string{"src/main\x1b[1;5H.go"},
			Sessions: []expertsEvidenceItem{{
				SessionID:    "sess\x1b]8;;http://phish\x07",
				DisplayName:  "session\u202Ereversed",
				Agent:        &agent,
				Model:        &model,
				MatchedFiles: []string{"src/x\x1b[2J.go"},
			}},
		}},
	}
}

// hostileExpertsBody is the JSON encoding of hostileExpertsResponse for the
// API-fake path. Raw control bytes are illegal inside JSON strings, so every
// escape is encoded as a JSON \u escape exactly as the real server (or an
// attacker-crafted checkpoints ref) would round-trip them.
func hostileExpertsBody() string {
	return `{
  "repo_full_name": "acme/` + `\u001b]52;c;QVRUQUNL\u0007",
  "scopes": ["src/\u001b[2Kmain.go"],
  "query": "fix\u001b[3g bug",
  "branch": "main\u001b[2J\u001b[1;1HINJECTED",
  "source": "db",
  "profiles": [{
    "agent_id": "codex\u001b[6n",
    "agent_label": "claude\u001b[2JFORGED",
    "raw_agents": ["codex\u001b]8;;http://evil\u0007"],
    "models": ["sonnet-4\u202eevil\u202c"],
    "labels": [{"name": "label\u001b[K", "count": 1}],
    "skills": [{"name": "skill\u001b]8;;http://phish\u0007", "count": 1}],
    "tool_mix": [{"name": "shell\u202eevil\u202c", "count": 2}],
    "mcp_servers": [{"name": "mcp\u009b2K", "count": 1}],
    "session_count": 1,
    "checkpoint_count": 0,
    "step_count": 0,
    "matched_files": ["src/main\u001b[1;5H.go"],
    "sessions": [{
      "session_id": "sess\u001b]8;;http://phish\u0007",
      "display_name": "session\u202ereversed",
      "agent": "codex\u001b[6n",
      "model": "sonnet-4\u009b2K",
      "checkpoint_count": 0,
      "step_count": 0,
      "matched_files": ["src/x\u001b[2J.go"]
    }]
  }]
}`
}

func assertExpertsRenderClean(t *testing.T, out string) {
	t.Helper()
	for _, hostile := range []struct {
		name string
		rune rune
	}{
		{"ANSI escape", '\x1b'},
		{"C1 CSI introducer", '\u009B'},
		{"OSC string terminator", '\x07'},
		{"bidi override", '\u202E'},
	} {
		if strings.ContainsRune(out, hostile.rune) {
			t.Fatalf("%s reached the renderer output:\n%q", hostile.name, out)
		}
	}
}

// TestExpertsTextRenderer_SanitizesProvenance drives the text renderer
// directly with a hostile struct: nothing that sanitizeExpertsForTerminal is
// responsible for may survive into the rendered output.
func TestExpertsTextRenderer_SanitizesProvenance(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	renderExperts(&buf, hostileExpertsResponse())
	assertExpertsRenderClean(t, buf.String())

	// Provenance must still render — sanitization strips sequences, not data.
	if !strings.Contains(buf.String(), "claudeFORGED") {
		t.Fatalf("sanitized agent label missing from output:\n%q", buf.String())
	}
}

// TestExpertsTUIModel_SanitizesProvenance verifies the TUI model sanitizes
// hostile provenance at its constructor boundary, and that the composed view
// (renderHeader + renderBody + renderFooter, what View displays) is clean.
func TestExpertsTUIModel_SanitizesProvenance(t *testing.T) {
	t.Parallel()

	m := newExpertsTUIModel(hostileExpertsResponse(), false)

	// The constructor is the render boundary: whatever the model stores must
	// already be sanitized, so any current or future render path is covered.
	for _, field := range []string{
		m.resp.RepoFullName, m.resp.Branch, m.resp.Scopes[0], *m.resp.Query,
		m.resp.Profiles[0].AgentLabel, m.resp.Profiles[0].Sessions[0].SessionID,
	} {
		if strings.ContainsRune(field, '\x1b') || strings.ContainsRune(field, '\u202E') {
			t.Fatalf("hostile provenance stored unsanitized in TUI model: %q", field)
		}
	}

	m.width = 200
	m.height = 60
	m = m.layout()
	out := m.renderHeader() + "\n\n" + m.renderBody() + "\n" + m.renderFooter()
	assertExpertsRenderClean(t, out)
}

// TestExpertsTextOutput_SanitizesProvenance drives the full production path:
// cobra command with a faked API client returning a hostile provenance body,
// text output (no --json), then asserts the terminal got no escape, control
// or bidi characters. --json deliberately keeps raw values (the encoder
// escapes controls itself, matching the tokens fix contract).
func TestExpertsTextOutput_SanitizesProvenance(t *testing.T) {
	fake := &fakeExpertsClient{body: hostileExpertsBody()}
	withExpertsFakeClient(t, fake)

	root := NewRootCmd()
	var out strings.Builder
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"experts", "anything", "--repo", "acme/widget"})

	if err := root.Execute(); err != nil {
		t.Fatalf("execute experts: %v", err)
	}

	assertExpertsRenderClean(t, out.String())
}
