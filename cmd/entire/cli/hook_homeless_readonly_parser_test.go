package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
)

// readOnlyParserSamples holds, for every agent that declares
// agent.ReadOnlyHookParser, a hook payload its parser accepts. {{T}} is a
// transcript outside the repository and {{R}} the repository.
var readOnlyParserSamples = map[types.AgentName]string{
	agent.AgentNameClaudeCode:  `{"session_id":"ro-claude","transcript_path":"{{T}}","prompt":"hi","cwd":"{{R}}"}`,
	agent.AgentNameCodex:       `{"session_id":"ro-codex","turn_id":"turn-1","transcript_path":"{{T}}","cwd":"{{R}}","hook_event_name":"Stop","model":"m","source":"startup","prompt":"hi"}`,
	agent.AgentNameCopilotCLI:  `{"sessionId":"ro-copilot","timestamp":1,"cwd":"{{R}}","prompt":"hi","transcriptPath":"{{T}}"}`,
	agent.AgentNameCursor:      `{"conversation_id":"ro-cursor","generation_id":"g1","transcript_path":"{{T}}","prompt":"hi","workspace_roots":["{{R}}"]}`,
	agent.AgentNameAntigravity: `{"conversationId":"ro-agy","transcriptPath":"{{T}}","fullyIdle":true,"invocationNum":0}`,
}

// readOnlyParserControl is an agent whose parser does write in the
// repository (Pi stages its transcript in .entire/tmp/pi): the probe must see
// that, or it proves nothing about the agents above.
const (
	readOnlyParserControl       = agent.AgentNamePi
	readOnlyParserControlHook   = "agent_end"
	readOnlyParserControlSample = `{"type":"agent_end","session_id":"ro-pi","session_file":"{{T}}"}`
)

// An agent that declares agent.ReadOnlyHookParser is parsed in a repository
// that records nothing (syncHomelessEndFromSkippedRepo), so its
// ParseHookEvent must leave that repository untouched for every hook it
// supports. The marker is a promise each agent makes; this holds it to it.
// Uses t.Chdir and t.Setenv — do NOT add t.Parallel().
func TestReadOnlyHookParsers_WriteNothingInTheRepository(t *testing.T) {
	gitenv.IsolateRepository(t)
	isolateAgentStores(t)

	t.Run("control", func(t *testing.T) {
		repo, sample := readOnlyProbeRepo(t, readOnlyParserControlSample)
		ag, err := agent.Get(readOnlyParserControl)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := agent.AsReadOnlyHookParser(ag); ok {
			t.Fatalf("%s declares ReadOnlyHookParser: choose another control agent", readOnlyParserControl)
		}
		changed, _ := probeHookParse(t, ag, repo, readOnlyParserControlHook, sample)
		if len(changed) == 0 {
			t.Fatalf("%s %s wrote nothing in the repository: the probe cannot detect a writing parser", readOnlyParserControl, readOnlyParserControlHook)
		}
	})

	covered := 0
	for _, name := range agent.List() {
		ag, err := agent.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := agent.AsReadOnlyHookParser(ag); !ok {
			continue
		}
		covered++
		t.Run(string(name), func(t *testing.T) {
			payload, ok := readOnlyParserSamples[name]
			if !ok {
				t.Fatalf("%s declares ReadOnlyHookParser: add a payload sample to readOnlyParserSamples", name)
			}
			handler, ok := agent.AsHookSupport(ag)
			if !ok {
				t.Fatalf("%s declares ReadOnlyHookParser but has no hooks", name)
			}
			seen := map[agent.EventType]bool{}
			for _, hook := range handler.HookNames() {
				repo, sample := readOnlyProbeRepo(t, payload)
				changed, event := probeHookParse(t, ag, repo, hook, sample)
				if len(changed) > 0 {
					t.Errorf("%s %s wrote in the repository: %s", name, hook, strings.Join(changed, ", "))
				}
				if event != nil {
					seen[event.Type] = true
				}
			}
			// The skipped-repository path acts on turn ends and session ends,
			// so the sample must carry the parser all the way to those events:
			// a payload it rejects early would pass without reaching a write.
			if !seen[agent.TurnEnd] {
				t.Errorf("no %s hook produced a turn end from its sample: fix the payload in readOnlyParserSamples", name)
			}
			if slices.Contains(handler.HookNames(), "session-end") && !seen[agent.SessionEnd] {
				t.Errorf("%s session-end produced no session end from its sample: fix the payload in readOnlyParserSamples", name)
			}
		})
	}
	if covered != len(readOnlyParserSamples) {
		t.Errorf("%d agents declare ReadOnlyHookParser but readOnlyParserSamples has %d: remove the sample of an agent that no longer declares it", covered, len(readOnlyParserSamples))
	}
}

// isolateAgentStores points every agent's home and session store at empty
// directories outside any repository.
func isolateAgentStores(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	for _, env := range []string{
		"HOME", "ENTIRE_CONFIG_DIR", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"ENTIRE_TEST_ANTIGRAVITY_BRAIN_DIR", "ENTIRE_TEST_CLAUDE_PROJECT_DIR", "ENTIRE_TEST_CODEX_SESSION_DIR",
		"ENTIRE_TEST_COPILOT_SESSION_DIR", "ENTIRE_TEST_CURSOR_CHATS_DIR", "ENTIRE_TEST_CURSOR_PROJECT_DIR",
	} {
		dir := filepath.Join(base, strings.ToLower(env))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(env, dir)
	}
}

// readOnlyProbeRepo creates a repository with one commit and a transcript
// outside it, and returns the repository and sample with both filled in.
func readOnlyProbeRepo(t *testing.T, sample string) (repo, filled string) {
	t.Helper()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testutil.InitRepo(t, repo)
	testutil.WriteFile(t, repo, "README.md", "probe\n")
	testutil.GitAdd(t, repo, "README.md")
	testutil.GitCommit(t, repo, "init")
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"session","id":"probe"}`+"\n"+`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, strings.NewReplacer("{{T}}", jsonStringBody(t, transcript), "{{R}}", jsonStringBody(t, repo)).Replace(sample)
}

// probeHookParse runs ag's ParseHookEvent for hook from inside repo and
// returns what it created, removed or rewrote there, and the event.
func probeHookParse(t *testing.T, ag agent.Agent, repo, hook, sample string) ([]string, *agent.Event) {
	t.Helper()
	handler, ok := agent.AsHookSupport(ag)
	if !ok {
		t.Fatalf("%s has no hooks", ag.Name())
	}
	before := snapshotTree(t, repo)
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	event, _ := handler.ParseHookEvent(context.Background(), hook, strings.NewReader(sample)) //nolint:errcheck // only the writes matter; an error is not one
	after := snapshotTree(t, repo)
	var changed []string
	for p, sig := range after {
		if was, ok := before[p]; !ok {
			changed = append(changed, "created "+p)
		} else if was != sig {
			changed = append(changed, "rewrote "+p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			changed = append(changed, "removed "+p)
		}
	}
	return changed, event
}

// snapshotTree records every path under dir with its mode, size and
// modification time.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		size := info.Size()
		if info.IsDir() {
			size = 0 // a directory's size changes with its entries, which are listed themselves
		}
		tree[rel] = fmt.Sprintf("%v %d %d", info.Mode(), size, info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// jsonStringBody is s escaped for use inside a JSON string (a Windows path's
// backslashes).
func jsonStringBody(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b[1 : len(b)-1])
}
