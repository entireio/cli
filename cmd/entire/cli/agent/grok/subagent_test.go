package grok

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

const (
	testParentID = "01a2c402-adc4-7692-9c75-1efbb85c698c"
	testChildID  = "01a2c402-bf33-7c21-bd30-c45c252e9abc"
)

func writeSessionFile(t *testing.T, content string, elem ...string) {
	t.Helper()
	path := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// childMeta is a meta.json as Grok 1.0.60 writes it, cut to the IDs.
func childMeta(parentID, childID string) string {
	return `{"subagent_id":"` + childID + `","parent_session_id":"` + parentID + `","child_session_id":"` + childID +
		`","subagent_type":"general-purpose","description":"Create sub.txt with hi","status":"completed"}`
}

func TestResolveSubagentSession(t *testing.T) {
	const child, group, other = `{"session_kind":"subagent"}`, "%2Frepo", "%2Fworktree"
	for name, tt := range map[string]struct {
		summary, parentGroup, meta string
		want                       bool
	}{
		"parent in the same group":           {child, group, childMeta(testParentID, testChildID), true},
		"child in another worktree":          {child, other, childMeta(testParentID, testChildID), true},
		"ordinary session":                   {`{"session_kind":"headless"}`, group, childMeta(testParentID, testChildID), false},
		"no summary":                         {"", group, childMeta(testParentID, testChildID), false},
		"meta names another parent":          {child, group, childMeta("someone-else", testChildID), false},
		"meta names another child":           {child, group, childMeta(testParentID, "someone-else"), false},
		"meta is not JSON":                   {child, group, "{", false},
		"no session claims it as a subagent": {child, group, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("GROK_HOME", home)
			sessions := filepath.Join(home, "sessions")
			childDir := filepath.Join(sessions, group, testChildID)
			writeSessionFile(t, "", childDir, "updates.jsonl")
			if tt.summary != "" {
				writeSessionFile(t, tt.summary, childDir, "summary.json")
			}
			parentDir := filepath.Join(sessions, tt.parentGroup, testParentID)
			writeSessionFile(t, "", parentDir, "updates.jsonl")
			if tt.meta != "" {
				writeSessionFile(t, tt.meta, parentDir, "subagents", testChildID, "meta.json")
			}

			link, ok := (&GrokAgent{}).ResolveSubagentSession(filepath.Join(childDir, "updates.jsonl"))
			if ok != tt.want {
				t.Fatalf("ok = %v, want %v (link %+v)", ok, tt.want, link)
			}
			if !ok {
				return
			}
			want := agent.SubagentSessionLink{
				ParentSessionID: testParentID, ToolUseID: testChildID, SubagentType: "general-purpose",
				TaskDescription:      "Create sub.txt with hi",
				ParentTranscriptPath: filepath.Join(resolveLinks(parentDir), "updates.jsonl"),
			}
			if link != want {
				t.Errorf("link = %+v\nwant   %+v", link, want)
			}
		})
	}
}

func TestResolveSubagentSession_OutsideGrokHome(t *testing.T) {
	t.Setenv("GROK_HOME", t.TempDir())
	dir := filepath.Join(t.TempDir(), "group", testChildID)
	writeSessionFile(t, `{"session_kind":"subagent"}`, dir, "summary.json")
	for _, ref := range []string{"", "updates.jsonl", filepath.Join(dir, "updates.jsonl")} {
		if _, ok := (&GrokAgent{}).ResolveSubagentSession(ref); ok {
			t.Errorf("resolved a parent for %q", ref)
		}
	}
}
