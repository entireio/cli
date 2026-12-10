package opencode

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// testContext is the text the fake turn-start hook emits as Entire's context.
const testContext = "ENTIRE-CONTEXT"

// testEnvelope is the turn-start stdout carrying testContext in two entries.
var testEnvelope = func() string {
	b, err := json.Marshal(map[string]any{
		"inject_context": testContext,
		"inject_entries": []map[string]string{{"key": "entire", "text": "BASE"}, {"key": "entire-session-intent", "text": "INTENT"}},
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}()

// pluginContextDriver loads the OpenCode 1 plugin under Node with a fake
// client and replays chat.message calls and events, in order. Each
// chat.message's parts, as the plugin left them, are printed as one JSON line:
// OpenCode saves those parts. parents maps the sessions the client knows to
// their parent (null for top-level, "$error" for a lookup that fails);
// noClient leaves the client out.
const pluginContextDriver = `
import { pathToFileURL } from "node:url"
import { readFileSync } from "node:fs"

const { default: EntirePlugin } = await import(pathToFileURL(process.argv[2]).href)
const { parents, steps, noClient } = JSON.parse(readFileSync(process.argv[3], "utf8"))
const client = noClient ? undefined : {
  session: {
    get: async ({ path }) => {
      if (parents[path.id] === "$error") throw new Error("lookup failed")
      return { data: path.id in parents ? { id: path.id, parentID: parents[path.id] ?? undefined } : undefined }
    },
  },
}
const handlers = await EntirePlugin({ directory: process.cwd(), client })
for (const step of steps) {
  if (step.chat) {
    const { sessionID, messageID, parts, emptyInput } = step.chat
    const output = { message: { id: messageID, sessionID, role: "user" }, parts }
    // OpenCode before 1.0.50 passes an empty input.
    await handlers["chat.message"](emptyInput ? {} : { sessionID, model: { providerID: "p", modelID: "m1" } }, output)
    console.log(JSON.stringify(output.parts))
  }
  if (step.event) await handlers.event({ event: step.event })
}
`

// runPluginContext replays steps against the OpenCode 1 plugin with a fake
// `entire` whose turn-start prints envelope. It returns the hooks fired, in
// order, and the parts of each chat.message.
func runPluginContext(t *testing.T, scenario map[string]any, envelope string) ([]v2Hook, [][]map[string]any) {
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
	scenarioJSON, err := json.Marshal(scenario)
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nbody=$(cat)\nprintf '%s\\t%s\\n' \"$3\" \"$body\" >> " + logPath + "\n" +
		"[ \"$3\" = turn-start ] && [ -n \"$INJECT\" ] && printf '%s\\n' \"$INJECT\"\nexit 0\n"
	for path, content := range map[string]string{
		pluginPath:                          renderPlugin(),
		filepath.Join(dir, "driver.mjs"):    pluginContextDriver,
		filepath.Join(dir, "scenario.json"): string(scenarioJSON),
		filepath.Join(binDir, "entire"):     script,
	} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.CommandContext(t.Context(), "node", "--experimental-strip-types",
		filepath.Join(dir, "driver.mjs"), pluginPath, filepath.Join(dir, "scenario.json"))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"), "OPENCODE=1", "INJECT="+envelope)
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
	return readHookLog(t, logPath), parts
}

func v1Scenario(parents map[string]string, steps ...map[string]any) map[string]any {
	return map[string]any{"parents": parentsJSON(parents), "steps": steps}
}

func chat(sessionID, messageID string, parts ...map[string]any) map[string]any {
	return map[string]any{"chat": map[string]any{"sessionID": sessionID, "messageID": messageID, "parts": parts}}
}

func textPart(id, text string, synthetic bool) map[string]any {
	return map[string]any{"id": id, "type": "text", "text": text, "synthetic": synthetic}
}

func v1Event(eventType string, properties map[string]any) map[string]any {
	return map[string]any{"event": map[string]any{"type": eventType, "properties": properties}}
}

// v1UserMessage is message.updated for user message msg_1 of ses_a.
func v1UserMessage() map[string]any {
	return v1Event("message.updated", map[string]any{"info": map[string]any{"id": "msg_1", "sessionID": "ses_a", "role": "user"}})
}

func hookNames(hooks []v2Hook) string {
	names := make([]string, len(hooks))
	for i, h := range hooks {
		names[i] = h.Name
	}
	return strings.Join(names, ",")
}

// openCodePartID is an OpenCode 1 part ID created at ts, with the highest
// counter and suffix that millisecond can have.
func openCodePartID(ts time.Time) string {
	return fmt.Sprintf("prt_%012x%s", uint64(ts.UnixMilli())*4096+4095, strings.Repeat("z", 14))
}

var partIDPattern = regexp.MustCompile(`^prt_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

// OpenCode 1: the turn starts from chat.message, before OpenCode saves the
// user's message, and Entire's context is added to that message as one tagged
// synthetic part, which OpenCode stores, so every later call sees it. The
// prompt sent to turn-start is the user's own text only, and the added part
// sorts after the message's own parts.
func TestPlugin_ContextIsStoredOnTheUserMessage(t *testing.T) {
	t.Parallel()
	promptPartID := openCodePartID(time.Now())
	hooks, parts := runPluginContext(t, v1Scenario(map[string]string{"ses_a": ""},
		chat("ses_a", "msg_1", textPart(promptPartID, "hi", false), textPart(promptPartID, "Called the Read tool", true)),
	), testEnvelope)

	if got := hookNames(hooks); got != "session-start,turn-start" {
		t.Fatalf("hooks = %s, want session-start,turn-start", got)
	}
	if prompt := hooks[1].Payload["prompt"]; prompt != "hi" {
		t.Errorf("turn-start prompt = %q, want the user's text only", prompt)
	}
	if _, ok := hooks[1].Payload["no_context"]; ok {
		t.Errorf("turn-start payload = %v, want no no_context", hooks[1].Payload)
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
	id, _ := added["id"].(string) //nolint:errcheck // a non-string fails the match
	if !partIDPattern.MatchString(id) || id <= promptPartID {
		t.Errorf("added part id %q: want an OpenCode 1 part ID after the prompt's %q", id, promptPartID)
	}
}

// OpenCode 1: a message starts its turn once, whether chat.message runs again
// for it or its events arrive later, and gets Entire's context once.
func TestPlugin_ContextOncePerMessage(t *testing.T) {
	t.Parallel()
	hooks, parts := runPluginContext(t, v1Scenario(map[string]string{"ses_a": ""},
		chat("ses_a", "msg_1", textPart("prt_1", "hi", false)),
		chat("ses_a", "msg_1", textPart("prt_1", "hi", false)),
		v1UserMessage(),
		v1Event("message.part.updated", map[string]any{"part": map[string]any{"messageID": "msg_1", "sessionID": "ses_a", "type": "text", "text": "hi"}}),
	), testEnvelope)
	if got := hookNames(hooks); got != "session-start,turn-start" {
		t.Errorf("hooks = %s, want one turn-start", got)
	}
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 1 {
		t.Errorf("parts = %v, want the context added the first time only", parts)
	}
}

// OpenCode 1: a subagent's prompt starts no turn and gets no context, even
// before session.created has told the plugin the session is a child.
func TestPlugin_ChildPromptGetsNoContext(t *testing.T) {
	t.Parallel()
	hooks, parts := runPluginContext(t, v1Scenario(map[string]string{"ses_a": "", "ses_child": "ses_a"},
		chat("ses_a", "msg_1", textPart("prt_1", "hi", false)),
		chat("ses_child", "msg_2", textPart("prt_2", "do the subtask", false)),
	), testEnvelope)
	for _, h := range hooks {
		if h.Payload["session_id"] == "ses_child" {
			t.Errorf("child session fired %s", h.Name)
		}
	}
	if len(parts) != 2 || len(parts[1]) != 1 {
		t.Errorf("child parts = %v, want unchanged", parts)
	}
}

// OpenCode 1: when the plugin cannot tell whether a session is a subagent's,
// chat.message does nothing and the turn starts from the message's event,
// which says it cannot take context, so Entire keeps it for a later turn.
func TestPlugin_UnknownSessionLeavesTurnToEvents(t *testing.T) {
	t.Parallel()
	for name, scenario := range map[string]map[string]any{
		"lookup fails": v1Scenario(map[string]string{"ses_a": "$error"},
			chat("ses_a", "msg_1", textPart("prt_1", "hi", false)), v1UserMessage()),
		"no client": {"parents": map[string]any{}, "noClient": true, "steps": []map[string]any{
			chat("ses_a", "msg_1", textPart("prt_1", "hi", false)), v1UserMessage(),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hooks, parts := runPluginContext(t, scenario, testEnvelope)
			if len(parts) != 1 || len(parts[0]) != 1 {
				t.Errorf("parts = %v, want unchanged", parts)
			}
			var turns []v2Hook
			for _, h := range hooks {
				if h.Name == "turn-start" {
					turns = append(turns, h)
				}
			}
			if len(turns) != 1 || turns[0].Payload["no_context"] != true {
				t.Errorf("turn-starts = %v, want one from the event, with no_context", turns)
			}
		})
	}
}

// OpenCode 1: a turn started from an event (a background task's result, or an
// OpenCode without chat.message) says it cannot take context, and a later
// chat.message for the same message changes nothing.
func TestPlugin_EventTurnTakesNoContext(t *testing.T) {
	t.Parallel()
	hooks, parts := runPluginContext(t, v1Scenario(map[string]string{"ses_a": ""},
		v1UserMessage(),
		chat("ses_a", "msg_1", textPart("prt_1", "hi", false)),
	), testEnvelope)
	var turns []v2Hook
	for _, h := range hooks {
		if h.Name == "turn-start" {
			turns = append(turns, h)
		}
	}
	if len(turns) != 1 || turns[0].Payload["no_context"] != true {
		t.Errorf("turn-starts = %v, want one, with no_context", turns)
	}
	if len(parts) != 1 || len(parts[0]) != 1 {
		t.Errorf("parts = %v, want unchanged", parts)
	}
}

// OpenCode before 1.0.50 calls chat.message with an empty input: the session
// comes from the message.
func TestPlugin_ContextWithEmptyChatInput(t *testing.T) {
	t.Parallel()
	step := map[string]any{"chat": map[string]any{"sessionID": "ses_a", "messageID": "msg_1", "parts": []map[string]any{textPart("prt_1", "hi", false)}, "emptyInput": true}}
	hooks, parts := runPluginContext(t, v1Scenario(map[string]string{"ses_a": ""}, step), testEnvelope)
	if got := hookNames(hooks); got != "session-start,turn-start" {
		t.Errorf("hooks = %s, want session-start,turn-start", got)
	}
	if len(parts) != 1 || len(parts[0]) != 2 || parts[0][1]["text"] != testContext {
		t.Errorf("parts = %v, want Entire's context added", parts)
	}
}

// v2EntriesScenario runs two turns of ses_a against the OpenCode 2 plugin
// with entryAPI as the instructions API ("" for a working one) and returns
// the hooks fired and the entries stored.
func v2EntriesScenario(t *testing.T, entryAPI string) ([]v2Hook, []map[string]any) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "entries.json")
	hooks := runPluginV2(t, map[string]any{
		"parents":    parentsJSON(map[string]string{"ses_a": ""}),
		"inject":     testEnvelope,
		"entries":    entryAPI,
		"entriesOut": out,
		"steps": []map[string]any{
			v2Prompt("ses_a", "go"),
			v2Execution("ses_a", "succeeded"),
			v2Prompt("ses_a", "again"),
			v2Execution("ses_a", "succeeded"),
		},
	})
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var stored []map[string]any
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	return hooks, stored
}

// OpenCode 2: each entry Entire emits is stored as a session instruction
// entry under its key, which OpenCode keeps through undo and compaction.
func TestPluginV2_ContextIsStoredAsInstructionEntries(t *testing.T) {
	t.Parallel()
	hooks, stored := v2EntriesScenario(t, "")
	var got []string
	for _, e := range stored {
		if e["sessionID"] != "ses_a" {
			t.Errorf("entry %v, want session ses_a", e)
		}
		got = append(got, fmt.Sprint(e["key"], "=", e["value"]))
	}
	if want := "entire=BASE,entire-session-intent=INTENT,entire=BASE,entire-session-intent=INTENT"; strings.Join(got, ",") != want {
		t.Errorf("entries = %v, want %s", got, want)
	}
	for _, h := range hooks {
		if h.Name == "turn-start" && h.Payload["no_context"] != nil {
			t.Errorf("turn-start payload = %v, want no no_context", h.Payload)
		}
	}
}

// OpenCode 2 whose plugins lack the instructions API (2.1) stores the context
// as one synthetic message per turn, delivered with the prompt and without
// starting a run.
func TestPluginV2_SyntheticFallback(t *testing.T) {
	t.Parallel()
	hooks, stored := v2EntriesScenario(t, "none")
	if len(stored) != 2 {
		t.Fatalf("stored = %v, want one synthetic message per turn", stored)
	}
	for _, s := range stored {
		msg, _ := s["synthetic"].(map[string]any) //nolint:errcheck // absent fails below
		if msg["sessionID"] != "ses_a" || msg["text"] != testContext || msg["resume"] != false || msg["delivery"] != "steer" {
			t.Errorf("synthetic = %v, want ses_a, %q, resume false, the prompt's delivery", s, testContext)
		}
	}
	for _, h := range hooks {
		if h.Name == "turn-start" && h.Payload["no_context"] != nil {
			t.Errorf("turn-start payload = %v, want no no_context", h.Payload)
		}
	}
}

// OpenCode 2 with neither API: the turn says it cannot take context, so
// Entire keeps it.
func TestPluginV2_NoContextAPI(t *testing.T) {
	t.Parallel()
	hooks, stored := v2EntriesScenario(t, "neither")
	if len(stored) != 0 {
		t.Errorf("stored = %v, want nothing", stored)
	}
	for _, h := range hooks {
		if h.Name == "turn-start" && h.Payload["no_context"] != true {
			t.Errorf("turn-start payload = %v, want no_context", h.Payload)
		}
	}
}

// OpenCode 2: an entry that cannot be stored goes into a synthetic message,
// the other entries are still stored, and the turn goes on.
func TestPluginV2_EntryFailureFallsBackToSynthetic(t *testing.T) {
	t.Parallel()
	hooks, stored := v2EntriesScenario(t, "throw")
	if got := hookNames(hooks); !strings.HasPrefix(got, "session-start,turn-start,turn-end,turn-start,turn-end") {
		t.Errorf("hooks = %s, want both turns started and ended", got)
	}
	var got []string
	for _, s := range stored {
		if msg, ok := s["synthetic"].(map[string]any); ok {
			got = append(got, fmt.Sprint("synthetic=", msg["text"]))
		} else {
			got = append(got, fmt.Sprint(s["key"], "=", s["value"]))
		}
	}
	if want := "entire=BASE,synthetic=INTENT,entire=BASE,synthetic=INTENT"; strings.Join(got, ",") != want {
		t.Errorf("stored = %v, want %s", got, want)
	}
}

// OpenCode 1: compaction drops the context Entire added to a user message, so
// the plugin tells Entire, which sends it again on the next turn.
func TestPlugin_CompactionReportsContextDropped(t *testing.T) {
	t.Parallel()
	hooks, _ := runPluginContext(t, v1Scenario(map[string]string{"ses_a": ""},
		chat("ses_a", "msg_1", textPart("prt_1", "hi", false)),
		v1Event("session.compacted", map[string]any{"sessionID": "ses_a"}),
	), testEnvelope)
	var compactions []v2Hook
	for _, h := range hooks {
		if h.Name == "compaction" {
			compactions = append(compactions, h)
		}
	}
	if len(compactions) != 1 || compactions[0].Payload["context_dropped"] != true {
		t.Errorf("compaction hooks = %v, want one with context_dropped", compactions)
	}
}
