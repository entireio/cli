package opencode

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// testContext is the text the fake turn-start hook emits as Entire's context.
const testContext = "ENTIRE-CONTEXT"

// pluginContextDriver loads the OpenCode 1 plugin under Node with a fake
// client and replays chat.message calls and events, in order. Each
// chat.message's parts, as the plugin left them, are printed as one JSON line:
// OpenCode saves those parts.
const pluginContextDriver = `
import { pathToFileURL } from "node:url"
import { readFileSync } from "node:fs"

const { default: EntirePlugin } = await import(pathToFileURL(process.argv[2]).href)
const { parents, steps } = JSON.parse(readFileSync(process.argv[3], "utf8"))
const client = {
  session: {
    get: async ({ path }) => ({ data: path.id in parents ? { id: path.id, parentID: parents[path.id] ?? undefined } : undefined }),
  },
}
const handlers = await EntirePlugin({ directory: process.cwd(), client })
for (const step of steps) {
  if (step.chat) {
    const output = { message: { id: step.chat.messageID, sessionID: step.chat.sessionID, role: "user" }, parts: step.chat.parts }
    await handlers["chat.message"]({ sessionID: step.chat.sessionID, model: { providerID: "p", modelID: "m1" } }, output)
    console.log(JSON.stringify(output.parts))
  }
  if (step.event) await handlers.event({ event: step.event })
}
`

type pluginHook struct {
	Name    string
	Payload map[string]any
}

// runPluginContext replays steps against the OpenCode 1 plugin with a fake
// `entire` whose turn-start emits inject (none when empty). It returns the
// hooks fired, in order, and the parts of each chat.message.
func runPluginContext(t *testing.T, parents map[string]string, steps []map[string]any, inject string) ([]pluginHook, [][]map[string]any) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "entire.ts")
	logPath := filepath.Join(dir, "hooks.log")
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scenario, err := json.Marshal(map[string]any{"parents": parentsJSON(parents), "steps": steps})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		pluginPath:                          renderPlugin(),
		filepath.Join(dir, "driver.mjs"):    pluginContextDriver,
		filepath.Join(dir, "scenario.json"): string(scenario),
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\nbody=$(cat)\nprintf '%s\\t%s\\n' \"$3\" \"$body\" >> " + logPath + "\n" +
		"[ \"$3\" = turn-start ] && [ -n \"$INJECT\" ] && printf '{\"inject_context\":\"%s\"}\\n' \"$INJECT\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "entire"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "node", "--experimental-strip-types",
		filepath.Join(dir, "driver.mjs"), pluginPath, filepath.Join(dir, "scenario.json"))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"), "OPENCODE=1", "INJECT="+inject)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node driver failed: %v\n%s", err, out)
	}
	var parts [][]map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var p []map[string]any
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			t.Fatalf("bad parts line %q: %v", line, err)
		}
		parts = append(parts, p)
	}
	return readPluginHooks(t, logPath), parts
}

func readPluginHooks(t *testing.T, logPath string) []pluginHook {
	t.Helper()
	f, err := os.Open(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var hooks []pluginHook
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, body, ok := strings.Cut(sc.Text(), "\t")
		if !ok {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatalf("bad %s payload %q: %v", name, body, err)
		}
		hooks = append(hooks, pluginHook{name, payload})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return hooks
}

func chat(sessionID, messageID string, parts ...map[string]any) map[string]any {
	return map[string]any{"chat": map[string]any{"sessionID": sessionID, "messageID": messageID, "parts": parts}}
}

func textPart(text string, synthetic bool) map[string]any {
	return map[string]any{"id": "prt_000000000001AAAAAAAAAAAAAA", "type": "text", "text": text, "synthetic": synthetic}
}

func hookNames(hooks []pluginHook) []string {
	names := make([]string, len(hooks))
	for i, h := range hooks {
		names[i] = h.Name
	}
	return names
}

var partIDPattern = regexp.MustCompile(`^prt_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

// OpenCode 1: the turn starts from chat.message, before OpenCode saves the
// user's message, and Entire's context is added to that message as one tagged
// synthetic part, which OpenCode stores, so every later call sees it. The
// prompt sent to turn-start is the user's own text only.
func TestPlugin_ContextIsStoredOnTheUserMessage(t *testing.T) {
	t.Parallel()
	hooks, parts := runPluginContext(t, map[string]string{"ses_a": ""}, []map[string]any{
		chat("ses_a", "msg_1", textPart("hi", false), textPart("Called the Read tool", true)),
	}, testContext)

	if got := strings.Join(hookNames(hooks), ","); got != "session-start,turn-start" {
		t.Fatalf("hooks = %s, want session-start,turn-start", got)
	}
	if prompt := hooks[1].Payload["prompt"]; prompt != "hi" {
		t.Errorf("turn-start prompt = %q, want the user's text only", prompt)
	}
	if len(parts) != 1 || len(parts[0]) != 3 {
		t.Fatalf("parts = %v, want the two original parts plus Entire's", parts)
	}
	added := parts[0][2]
	if added["text"] != testContext || added["synthetic"] != true || added["type"] != "text" {
		t.Errorf("added part = %v, want synthetic text %q", added, testContext)
	}
	if meta, _ := added["metadata"].(map[string]any); meta["entire"] != "context" { //nolint:errcheck // absent fails below
		t.Errorf("added part metadata = %v, want {entire: context}", added["metadata"])
	}
	if added["sessionID"] != "ses_a" || added["messageID"] != "msg_1" {
		t.Errorf("added part belongs to %v/%v, want ses_a/msg_1", added["sessionID"], added["messageID"])
	}
	if id, _ := added["id"].(string); !partIDPattern.MatchString(id) { //nolint:errcheck // a non-string fails the match
		t.Errorf("added part id %q is not an OpenCode 1 part ID", added["id"])
	}
}

// OpenCode 1: the message's later events do not start the turn again, and a
// turn for which Entire emits nothing leaves the message as it was.
func TestPlugin_ContextOncePerMessage(t *testing.T) {
	t.Parallel()
	hooks, parts := runPluginContext(t, map[string]string{"ses_a": ""}, []map[string]any{
		chat("ses_a", "msg_1", textPart("hi", false)),
		v1Event("message.updated", map[string]any{"info": map[string]any{"id": "msg_1", "sessionID": "ses_a", "role": "user"}}),
		v1Event("message.part.updated", map[string]any{"part": map[string]any{"messageID": "msg_1", "sessionID": "ses_a", "type": "text", "text": "hi"}}),
	}, "")
	if got := strings.Join(hookNames(hooks), ","); got != "session-start,turn-start" {
		t.Errorf("hooks = %s, want one turn-start", got)
	}
	if len(parts) != 1 || len(parts[0]) != 1 {
		t.Errorf("parts = %v, want the message unchanged", parts)
	}
}

// OpenCode 1: a subagent's prompt starts no turn and gets no context, even
// before session.created has told the plugin the session is a child.
func TestPlugin_ChildPromptGetsNoContext(t *testing.T) {
	t.Parallel()
	hooks, parts := runPluginContext(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		chat("ses_a", "msg_1", textPart("hi", false)),
		chat("ses_child", "msg_2", textPart("do the subtask", false)),
	}, testContext)
	for _, h := range hooks {
		if h.Payload["session_id"] == "ses_child" {
			t.Errorf("child session fired %s", h.Name)
		}
	}
	if len(parts) != 2 || len(parts[1]) != 1 {
		t.Errorf("child parts = %v, want unchanged", parts)
	}
}

func v1Event(eventType string, properties map[string]any) map[string]any {
	return map[string]any{"event": map[string]any{"type": eventType, "properties": properties}}
}

// OpenCode 2: Entire's context is stored as one synthetic message, without
// starting a run, and the context hook no longer adds it to the system
// prompt.
func TestPluginV2_ContextIsStoredAsSyntheticMessage(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "synthetic.json")
	runPluginV2(t, map[string]any{
		"parents":      parentsJSON(map[string]string{"ses_a": ""}),
		"inject":       testContext,
		"syntheticOut": out,
		"steps": []map[string]any{
			v2Prompt("ses_a", "go"),
			{"context": map[string]any{"sessionID": "ses_a", "model": map[string]any{"id": "m1", "providerID": "p"}, "system": []any{}}},
			v2Execution("ses_a", "succeeded"),
			v2Prompt("ses_a", "again"),
		},
	})
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var calls []map[string]any
	if err := json.Unmarshal(data, &calls); err != nil {
		t.Fatal(err)
	}
	// One per turn-start that emitted context: the fake hook emits on both.
	if len(calls) != 2 {
		t.Fatalf("synthetic calls = %v, want one per turn", calls)
	}
	for _, c := range calls {
		if c["sessionID"] != "ses_a" || c["text"] != testContext || c["resume"] != false {
			t.Errorf("synthetic call = %v, want ses_a, %q, resume false", c, testContext)
		}
		if meta, _ := c["metadata"].(map[string]any); meta["entire"] != "context" { //nolint:errcheck // absent fails
			t.Errorf("synthetic metadata = %v, want {entire: context}", c["metadata"])
		}
	}
}
