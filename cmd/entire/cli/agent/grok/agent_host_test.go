package grok

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"
)

// A Grok 2.0.31 session that ran one subagent, wrote hello.txt and committed.
const (
	hostParentID = "0ccbb1cc-ebb0-460f-b6b3-a64d34d20570"
	hostChildID  = "5e7da794-9f06-4962-b133-db2762e56b28"
)

func hostFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "agent_host", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// hostSession lays the session out as Grok 2 does and returns GROK_HOME and the
// two transcripts.
func hostSession(t *testing.T, project string) (home, parent, child string) {
	t.Helper()
	home = t.TempDir()
	dir := filepath.Join(home, "agent-host", "projects", project, "agent-transcripts", hostParentID)
	parent = filepath.Join(dir, hostParentID+".jsonl")
	child = filepath.Join(dir, "subagents", hostChildID, hostChildID+".jsonl")
	writeSessionFile(t, string(hostFixture(t, "parent.jsonl")), parent)
	writeSessionFile(t, string(hostFixture(t, "child.jsonl")), child)
	sessions := filepath.Join(home, "agent-host", "sessions")
	writeSessionFile(t, string(hostFixture(t, "usage.json")), sessions, hostParentID, "usage.json")
	writeSessionFile(t, "grok-4.7", sessions, hostParentID, "grok-session-model")
	return home, parent, child
}

func TestAgentHost_Transcript(t *testing.T) {
	t.Parallel()
	g := &GrokAgent{}
	data := hostFixture(t, "parent.jsonl")

	prompts, err := g.ExtractPromptsFromTranscript(data, 0)
	if err != nil || len(prompts) != 1 || !strings.HasPrefix(prompts[0], "Use one subagent") || strings.Contains(prompts[0], "<") {
		t.Errorf("prompts = %q, %v", prompts, err)
	}
	files, lines := modifiedFilesFrom(data, 0)
	if !slices.Equal(files, []string{"/repo/hello.txt"}) || lines != 7 {
		t.Errorf("files = %v, lines = %d", files, lines)
	}
	if files, _ := modifiedFilesFrom(data, 4); len(files) != 0 {
		t.Errorf("files after the write = %v", files)
	}
	if got := SanitizeStoredTranscript(data); !bytes.Equal(got, data) {
		t.Error("sanitizing changed the transcript")
	}

	for _, opts := range []transcriptlib.Options{{Agent: "grok"}, {Agent: "grok", StartLine: 6}} {
		out, err := transcriptlib.Convert(data, opts)
		if err != nil || !strings.Contains(string(out), "The commit is `eeeadc3`") || !strings.Contains(string(out), `"agent":"grok"`) {
			t.Errorf("compact from %d = %s, %v", opts.StartLine, out, err)
		}
		if strings.Contains(string(out), "Use one subagent to") != (opts.StartLine == 0) {
			t.Errorf("compact from %d has the wrong slice: %s", opts.StartLine, out)
		}
	}
}

func TestAgentHost_Usage(t *testing.T) {
	t.Parallel()
	_, parent, child := hostSession(t, "repo")
	read := func(path string, cursor []byte) agent.CumulativeObservation {
		t.Helper()
		obs, ok, err := agent.ReadCumulativeUsage(t.Context(), &GrokAgent{}, agent.CumulativeTokenInput{TranscriptPath: path}, cursor)
		if err != nil || !ok {
			t.Fatalf("read usage: ok=%v err=%v", ok, err)
		}
		return obs
	}
	obs := read(parent, nil)
	for range 2 { // unchanged when read again
		want := agent.TokenUsage{InputTokens: 135029 - 118272, CacheReadTokens: 118272, OutputTokens: 1193, APICallCount: 6}
		if obs.Total == nil || *obs.Total != want {
			t.Errorf("own usage = %+v, want %+v", obs.Total, want)
		}
		wantChild := agent.TokenUsage{InputTokens: 27541 - 16256, CacheReadTokens: 16256, OutputTokens: 120, APICallCount: 2}
		if got := obs.Children[hostChildID]; len(obs.Children) != 1 || got == nil || *got != wantChild {
			t.Errorf("children = %+v, want %+v", obs.Children, wantChild)
		}
		obs = read(parent, obs.Cursor)
	}
	if obs := read(child, nil); obs.Total != nil || len(obs.Children) != 0 {
		t.Errorf("a subagent's usage is its parent's to report, got %+v", obs)
	}
}

func TestAgentHost_SubagentLink(t *testing.T) {
	t.Parallel()
	_, parent, child := hostSession(t, "repo")
	g := &GrokAgent{}
	link, ok := g.ResolveSubagentSession(child)
	want := agent.SubagentSessionLink{ParentSessionID: hostParentID, ToolUseID: hostChildID, ParentTranscriptPath: parent}
	if !ok || link != want {
		t.Errorf("link = %+v, %v; want %+v", link, ok, want)
	}
	if link, ok := g.ResolveSubagentSession(parent); ok {
		t.Errorf("a session of its own resolved to a parent: %+v", link)
	}
}

func TestAgentHost_EarlyHooks(t *testing.T) {
	home, parent, _ := hostSession(t, "a-name-Grok-shortened")
	t.Setenv("GROK_HOME", home)
	cwd := filepath.Join(t.TempDir(), ".worktrees", "my_repo")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	start := func(id, fields string) *agent.Event {
		t.Helper()
		ev, err := (&GrokAgent{}).ParseHookEvent(context.Background(), HookNameUserPromptSubmit,
			strings.NewReader(`{"sessionId":"`+id+`","cwd":`+strconvQuote(cwd)+`,"prompt":"hi"`+fields+`}`))
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}

	t.Setenv(agentHostEnv, "")
	if ev := start("new", ""); filepath.Base(ev.SessionRef) != transcriptFileName || ev.Model != "" {
		t.Errorf("Grok 1 session: %q, model %q", ev.SessionRef, ev.Model)
	}

	t.Setenv(agentHostEnv, "1")
	if ev := start(hostParentID, ""); ev.SessionRef != parent || ev.Model != "grok-4.7" {
		t.Errorf("resumed session: %q, model %q; want %q", ev.SessionRef, ev.Model, parent)
	}
	ref := start("new", "").SessionRef
	project := strings.TrimPrefix(ref, filepath.Join(home, "agent-host", "projects")+string(filepath.Separator))
	if !strings.HasSuffix(project, filepath.Join("-worktrees-my-repo", "agent-transcripts", "new", "new.jsonl")) ||
		strings.HasPrefix(project, "-") || strings.Contains(project, "--") {
		t.Errorf("new session: %q", ref)
	}
	if ev := start(hostChildID, `,"subagentType":"general-purpose"`); ev.SessionRef != "" {
		t.Errorf("a subagent's transcript cannot be known yet, got %q", ev.SessionRef)
	}
	for _, id := range []string{"../../escape", "a/b"} {
		if ev := start(id, ""); ev.SessionRef != "" {
			t.Errorf("session ID %q resolved to %q", id, ev.SessionRef)
		}
	}
}

func TestAgentHost_FindAndRestore(t *testing.T) {
	home, parent, _ := hostSession(t, "repo")
	t.Setenv("GROK_HOME", home)
	g := &GrokAgent{}
	group := filepath.Join(home, "sessions", "group")
	if got := g.ResolveSessionFileCandidates(group, hostParentID); !slices.Contains(got, parent) {
		t.Errorf("candidates = %v, want %s among them", got, parent)
	}
	if got := g.ResolveSessionFile(filepath.Join(home, "agent-host", "projects", "repo"), hostParentID); got != parent {
		t.Errorf("project directory resolves to %s", got)
	}
	if !g.HomeLayout().Holds(home, parent) {
		t.Error("home layout does not hold the transcript")
	}

	session := &agent.AgentSession{SessionID: hostParentID, SessionRef: filepath.Join(group, hostParentID, "updates.jsonl"), NativeData: hostFixture(t, "parent.jsonl")}
	if err := g.WriteSession(t.Context(), session); err != nil {
		t.Errorf("session still on this machine: %v", err)
	}
	session.SessionID = "elsewhere"
	if err := g.WriteSession(t.Context(), session); err == nil || !strings.Contains(err.Error(), "machine that ran it") {
		t.Errorf("session of another machine: %v", err)
	}
	if _, err := os.Stat(group); err == nil {
		t.Error("wrote a transcript Grok cannot resume from")
	}
}

func TestAgentHost_TranscriptMoved(t *testing.T) {
	t.Parallel()
	one, two := "/h/sessions/g/id/updates.jsonl", "/h/agent-host/projects/p/agent-transcripts/id/id.jsonl"
	for _, tt := range []struct {
		from, to string
		want     bool
	}{{one, two, true}, {two, one, true}, {two, two, false}, {"", two, false}, {one, one, false}} {
		if got := (&GrokAgent{}).TranscriptMoved(tt.from, tt.to); got != tt.want {
			t.Errorf("TranscriptMoved(%q, %q) = %v", tt.from, tt.to, got)
		}
	}
}
