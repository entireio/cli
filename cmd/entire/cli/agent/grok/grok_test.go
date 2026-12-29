package grok

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

func TestAgentIdentity(t *testing.T) {
	t.Parallel()

	g := NewGrokAgent()
	if got := string(g.Name()); got != "grok" {
		t.Errorf("Name = %q, want grok", got)
	}
	if got := string(g.Type()); got != "Grok Build" {
		t.Errorf("Type = %q, want Grok Build", got)
	}
	if g.Description() == "" {
		t.Error("Description is empty")
	}
	if got := g.ProtectedDirs(); len(got) != 1 || got[0] != ".grok" {
		t.Errorf("ProtectedDirs = %v, want [.grok]", got)
	}
}

func TestRegisteredInGlobalRegistry(t *testing.T) {
	t.Parallel()

	got, err := agent.Get(agent.AgentNameGrok)
	if err != nil {
		t.Fatalf("agent.Get(grok): %v", err)
	}
	if got.Type() != agent.AgentTypeGrok {
		t.Errorf("registered agent Type = %q, want %q", got.Type(), agent.AgentTypeGrok)
	}
}

func TestFormatResumeCommand(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	if got, want := g.FormatResumeCommand("abc-123"), "grok --resume abc-123"; got != want {
		t.Errorf("FormatResumeCommand = %q, want %q", got, want)
	}
}

// TestGetSessionDir_EncodesTheWorkingDirectory pins the encoding Grok uses to
// name a session group: the absolute path percent-encoded with separators
// escaped too. Getting this wrong means every transcript lookup misses.
func TestGetSessionDir_EncodesTheWorkingDirectory(t *testing.T) {
	t.Setenv("GROK_HOME", filepath.Join("/tmp", "grokhome"))

	g := &GrokAgent{}
	dir, err := g.GetSessionDir("/repo/project")
	if err != nil {
		t.Fatalf("GetSessionDir: %v", err)
	}

	group := filepath.Base(dir)
	if group != "%2Frepo%2Fproject" {
		t.Errorf("group = %q, want %%2Frepo%%2Fproject", group)
	}
	if strings.Contains(group, "/") {
		t.Errorf("group %q still contains a path separator", group)
	}
	if want := filepath.Join("/tmp", "grokhome", "sessions"); filepath.Dir(dir) != want {
		t.Errorf("parent = %q, want %q", filepath.Dir(dir), want)
	}
}

func TestEncodeCWD(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"simple", "/a/b", "%2Fa%2Fb"},
		{"space", "/a b", "%2Fa%20b"},
		{"non-ascii", "/a/’b", "%2Fa%2F%E2%80%99b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := encodeCWD(tt.in); got != tt.want {
				t.Errorf("encodeCWD(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestResolveSessionFile(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	got := g.ResolveSessionFile("/base/group", "sess-1")
	want := filepath.Join("/base/group", "sess-1", "updates.jsonl")
	if got != want {
		t.Errorf("ResolveSessionFile = %q, want %q", got, want)
	}
}

// TestGetSessionDir_HonorsGrokHome matters for the E2E runner, which isolates
// every run behind its own GROK_HOME.
func TestGetSessionDir_HonorsGrokHome(t *testing.T) {
	t.Setenv("GROK_HOME", "/custom/home")

	g := &GrokAgent{}
	dir, err := g.GetSessionDir("/repo")
	if err != nil {
		t.Fatalf("GetSessionDir: %v", err)
	}
	if !strings.HasPrefix(dir, filepath.Join("/custom/home", "sessions")) {
		t.Errorf("dir = %q, want it under /custom/home/sessions", dir)
	}

	base, err := g.GetSessionBaseDir()
	if err != nil {
		t.Fatalf("GetSessionBaseDir: %v", err)
	}
	if base != filepath.Join("/custom/home", "sessions") {
		t.Errorf("base = %q, want /custom/home/sessions", base)
	}
}

func TestWriteSessionRejectsForeignAgent(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	err := g.WriteSession(t.Context(), &agent.AgentSession{
		AgentName:  agent.AgentNameClaudeCode,
		SessionRef: filepath.Join(t.TempDir(), "updates.jsonl"),
		NativeData: []byte("{}\n"),
	})
	if err == nil {
		t.Fatal("expected an error writing a Claude Code session through the Grok agent")
	}
}

// Both transcript formats restore to the file Grok keeps that format in, with
// the summary Grok needs to list the session.
func TestRestoreSession(t *testing.T) {
	for name, tt := range map[string]struct{ data, file string }{
		"updates": {string(realTranscript(t)), "updates.jsonl"},
		"history written by the external plugin": {
			`{"type":"user","content":[{"type":"text","text":"hi"}],"prompt_index":0}` + "\n" +
				`{"type":"assistant","content":"hello","model_id":"grok-4.6"}` + "\n", "chat_history.jsonl",
		},
	} {
		t.Run(name, func(t *testing.T) {
			home, repo := t.TempDir(), t.TempDir()
			t.Setenv("GROK_HOME", home)
			g := &GrokAgent{}
			dir, err := g.GetSessionDir(repo)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := g.ResolveRestoredSessionFile(dir, "session-1", []byte(tt.data))
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(dir, "session-1", tt.file); ref != want {
				t.Fatalf("restored to %s, want %s", ref, want)
			}
			session := &agent.AgentSession{
				SessionID: "session-1", AgentName: agent.AgentNameGrok, RepoPath: repo, SessionRef: ref, NativeData: []byte(tt.data),
			}
			if err := g.WriteSession(t.Context(), session); err != nil {
				t.Fatal(err)
			}
			got, err := g.ReadTranscript(ref)
			if err != nil || string(got) != tt.data {
				t.Fatalf("restored transcript differs (err %v)", err)
			}
			summaryPath := filepath.Join(filepath.Dir(ref), "summary.json")
			var summary struct {
				Info struct {
					ID  string `json:"id"`
					CWD string `json:"cwd"`
				} `json:"info"`
				Model string `json:"current_model_id"`
			}
			data, err := os.ReadFile(summaryPath)
			if err != nil || json.Unmarshal(data, &summary) != nil {
				t.Fatalf("summary.json: %v", err)
			}
			if summary.Info.ID != "session-1" || summary.Info.CWD != resolveLinks(repo) || summary.Model != "grok-4.6" {
				t.Errorf("summary = %+v", summary)
			}

			// A session Grok already has keeps its own summary.
			if err := os.WriteFile(summaryPath, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := g.WriteSession(t.Context(), session); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(summaryPath); err != nil || string(data) != "{}" {
				t.Errorf("summary.json was overwritten: %s (err %v)", data, err)
			}
		})
	}
}

// Past 255 bytes Grok shortens the group's name and records the path in .cwd.
func TestGetSessionDir_LongPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	cwd := "/" + strings.Repeat("deep-directory/", 20) + "repo"
	group := filepath.Join(home, "sessions", "repo-0123456789abcdef")
	if err := os.MkdirAll(group, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(group, ".cwd"), []byte(cwd+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := (&GrokAgent{}).GetSessionDir(cwd)
	if err != nil || got != group {
		t.Errorf("GetSessionDir = %q, %v; want %q", got, err, group)
	}
}

func TestReadSessionRequiresRef(t *testing.T) {
	t.Parallel()

	g := &GrokAgent{}
	if _, err := g.ReadSession(&agent.HookInput{SessionID: "s1"}); err == nil {
		t.Error("expected an error when SessionRef is empty")
	}
}
