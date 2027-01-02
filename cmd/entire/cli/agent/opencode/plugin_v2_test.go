package opencode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// pluginV2Driver loads the plugin's OpenCode 2 entry point under Node with a
// fake setup context and replays a scenario of hook calls and events, in
// order. Delivery to the subscription and processing in the session queue
// are separate, so tests can also let hooks overtake events.
const pluginV2Driver = `
import { pathToFileURL } from "node:url"
import { existsSync, readFileSync } from "node:fs"
import { deepStrictEqual } from "node:assert"
import { mock } from "node:test"

// advanceMs steps move this clock forward.
// wallMs steps move only the wall clock, as a system clock correction does.
const realNow = Date.now.bind(Date)
const realPerfNow = performance.now.bind(performance)
let skew = 0
let wallSkew = 0
Date.now = () => realNow() + skew + wallSkew
performance.now = () => realPerfNow() + skew

const { default: plugin } = await import(pathToFileURL(process.argv[2]).href)
const { parents, steps, reduced, checkDeletion } = JSON.parse(readFileSync(process.argv[3], "utf8"))
const hooks = {}
const pending = []
let waiting = null
let handled = null
const ctx = {
  location: { directory: process.cwd() },
  session: {
    hook: async (name, fn) => { hooks["session." + name] = fn },
    get: async ({ sessionID }) => (sessionID in parents ? { id: sessionID, parentID: parents[sessionID] ?? undefined } : undefined),
  },
  tool: { hook: async (name, fn) => { hooks["tool." + name] = fn } },
  event: {
    subscribe: () => ({
      [Symbol.asyncIterator]() {
        return {
          next: () => new Promise((resolve) => {
            if (handled) { handled(); handled = null }
            if (pending.length) resolve({ value: pending.shift(), done: false })
            else waiting = resolve
          }),
        }
      },
    }),
  },
}
if (reduced) {
  // OpenCode 1 calls setup too, without the OpenCode 2 APIs.
  const out = await plugin.setup({ directory: process.cwd() })
  if (out !== undefined) throw new Error("setup on a reduced context returned " + typeof out)
  process.exit(0)
}
let cleanup = await plugin.setup(ctx)
let pendingContext
let pendingTool
function deliver(event) {
  return new Promise((resolve) => {
    handled = resolve
    if (waiting) { const w = waiting; waiting = null; w({ value: event, done: false }) }
    else pending.push(event)
  })
}
// A normal top-level prompt is admitted, starts an execution and is
// delivered. Tests of other orderings and child runs send their own events.
async function executePrompt(step) {
  const { sessionID, messageID: inboxID, prompt, delivery } = step.prompt
  if (step.promptOnly || parents[sessionID] !== null) return
  const item = { type: "user", payload: prompt, delivery }
  await deliver({type: "session.inbox.enqueued", data: {sessionID, inboxID, item}})
  await deliver({type: "session.execution.started", data: {sessionID}})
  await deliver({type: "session.inbox.delivered", data: {sessionID, inboxID}})
  // Wait for the start without consuming any pending system injection.
  await hooks["session.context"]({sessionID})
}
for (const step of steps) {
  if (step.advanceMs) skew += step.advanceMs
  if (step.wallMs) wallSkew += step.wallMs
  if (step.disposeDuringPrompt) {
    const ran = hooks["session.prompt"](step.prompt).then(() => executePrompt(step))
    const deadline = realNow() + 20_000
    // Run the queued prompt even if the preceding turn-end already started.
    await new Promise(resolve => setImmediate(resolve))
    while (!existsSync(process.env.HOOK_LOG + ".starting")) {
      if (realNow() >= deadline) throw new Error("hook did not start before disposal")
      await new Promise(resolve => setTimeout(resolve, 10))
    }
    await cleanup()
    cleanup = undefined
    await ran
  } else if (step.expirePromptWait) {
    // Advance only the new prompt's deadline. The earlier subagent hook
    // is already running with a real timer and must still finish in order.
    mock.timers.enable({ apis: ["setTimeout"] })
    try {
      const ran = hooks["session.prompt"](step.prompt)
      mock.timers.tick(60_000)
      await Promise.race([ran, new Promise((_, reject) => {
        setImmediate(() => reject(new Error("prompt still blocked after 60 seconds")))
      })])
    } finally {
      mock.timers.reset()
    }
  } else if (step.prompt) await hooks["session.prompt"](step.prompt)
  if (step.prompt && !step.disposeDuringPrompt) await executePrompt(step)
  if (step.missingAdmission) {
    const sessionID = step.missingAdmission
    const calls = Promise.all([
      hooks["session.context"]({sessionID, system: []}),
      hooks["tool.execute.before"]({sessionID, tool: "shell", id: "commit"}),
    ])
    await Promise.race([calls, new Promise((_, reject) => {
      setTimeout(() => reject(new Error("a rejected prompt stalled the active turn")), 2500).unref()
    })])
  }
  if (step.contextNoWait) {
    const input = step.contextNoWait
    pendingContext = hooks["session.context"](input).then(() => structuredClone(input.system))
    // The subscriber has not seen the inbox or execution start yet.
    await new Promise(resolve => setImmediate(resolve))
  }
  if (step.delayedTool) {
    // Cross the short grace period for a rejected mid-turn prompt while
    // the subscriber still has neither admission nor a new execution.
    await new Promise(resolve => setTimeout(resolve, 750))
    pendingTool = hooks["tool.execute.before"](step.delayedTool).then(() =>
      readFileSync(process.env.HOOK_LOG, "utf8").trimEnd().split("\n").map(line => line.split("\t")[0]))
    await new Promise(resolve => setImmediate(resolve))
  }
  if (step.wantPendingTool) deepStrictEqual(await pendingTool, step.wantPendingTool)
  if (step.wantPendingContext) deepStrictEqual(await pendingContext, step.wantPendingContext)
  if (step.context) await hooks["session.context"](step.context)
  if (step.wantSystem) deepStrictEqual(step.context.system, step.wantSystem)
  if (step.before) await hooks["tool.execute.before"](step.before)
  if (step.wantHookNames) {
    // Check at the awaited boundary, before the next step or plugin cleanup.
    const log = readFileSync(process.env.HOOK_LOG, "utf8").trimEnd()
    deepStrictEqual(log.split("\n").map(line => line.split("\t")[0]), step.wantHookNames)
  }
  if (step.after) {
    // noWait: OpenCode keeps delivering events while this hook runs.
    const ran = hooks["tool.execute.after"](step.after)
    if (step.noWait) await new Promise((resolve) => setTimeout(resolve, 10))
    else await ran
  }
  if (step.event?.location?.directory === "$CWD") step.event.location.directory = process.cwd()
  if (step.event) {
    const delivered = deliver(step.event)
    // progressNoWait: OpenCode does not wait for a plugin to take an event,
    // so the next step may overlap it. Otherwise the plugin, which queues
    // events and handles them asynchronously, gets time to handle it first.
    if (step.progressNoWait) await new Promise((resolve) => setTimeout(resolve, 10))
    else {
      await delivered
      await new Promise((resolve) => setTimeout(resolve, 250))
    }
  }
  if (step.waitForSessionEnd) {
    // Observe deletion in a live service before the driver calls cleanup.
    const deadline = realNow() + 20_000
    while (!readFileSync(process.env.HOOK_LOG, "utf8").includes("session-end\t")) {
      if (realNow() >= deadline) throw new Error("session-end missing after deletion")
      await new Promise(resolve => setTimeout(resolve, 50))
    }
  }
}
if (cleanup) await cleanup()
if (checkDeletion) {
  const log = readFileSync(process.env.HOOK_LOG, "utf8")
  if (!log.includes("session-end\t")) throw new Error("cleanup returned before session-end: " + log)
}
`

type v2Hook struct {
	Name    string
	Payload map[string]any
}

func (h v2Hook) String() string {
	s := h.Name + ":" + fmt.Sprint(h.Payload["session_id"])
	if call, ok := h.Payload["tool_use_id"]; ok {
		s += ":" + fmt.Sprint(call)
	}
	return s
}

// runPluginV2Scenario replays steps against the OpenCode 2 entry point and
// returns the hooks it fired, in the order they ran. parents maps each session
// OpenCode knows to its parent ("" for a top-level session). Detached hooks
// can outlive the driver, so the log is read until it stops growing.
func runPluginV2Scenario(t *testing.T, parents map[string]string, steps []map[string]any) []v2Hook {
	t.Helper()
	return runPluginV2(t, map[string]any{"parents": parentsJSON(parents), "steps": steps})
}

func parentsJSON(parents map[string]string) map[string]any {
	out := make(map[string]any, len(parents))
	for id, parent := range parents {
		if parent == "" {
			out[id] = nil
		} else {
			out[id] = parent
		}
	}
	return out
}

func runPluginV2(t *testing.T, scenario map[string]any) []v2Hook {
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
	for path, content := range map[string]string{
		pluginPath:                          renderPlugin(),
		filepath.Join(dir, "driver.mjs"):    pluginV2Driver,
		filepath.Join(dir, "scenario.json"): string(scenarioJSON),
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// One line per hook: name, tab, payload. A short sleep makes ordering
	// races between detached hooks visible.
	script := "#!/bin/sh\nbody=$(cat)\n" +
		"if [ \"$3\" = \"$DISPOSE_DURING\" ]; then : > \"$HOOK_LOG.starting\"; sleep 0.8; fi\n" +
		"[ \"$3\" = subagent-start ] && [ -n \"$SLOW_SUBAGENT_START\" ] && sleep \"$SLOW_SUBAGENT_START\"\n" +
		"[ \"$3\" = turn-end ] && [ -n \"$SLOW_TURN_END\" ] && sleep 0.6\n" +
		"sleep 0.05\nprintf '%s\\t%s\\n' \"$3\" \"$body\" >> \"$HOOK_LOG\"\n" +
		`case "$3:$body" in
  turn-start:*'"prompt":"with context"'*|turn-start:*'"prompt":""'*) echo '{"inject_context":"once"}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "entire"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "node", "--experimental-strip-types",
		filepath.Join(dir, "driver.mjs"), pluginPath, filepath.Join(dir, "scenario.json"))
	cmd.Dir = dir
	// OpenCode 2 does not set OPENCODE; a test run from inside OpenCode 1
	// would inherit it and load the OpenCode 1 plugin instead.
	cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"), "OPENCODE=", "HOOK_LOG="+logPath)
	if seconds, ok := scenario["subagentStartSeconds"].(int); ok {
		cmd.Env = append(cmd.Env, fmt.Sprintf("SLOW_SUBAGENT_START=%d", seconds))
	}
	if stage, ok := scenario["disposeDuring"].(string); ok {
		cmd.Env = append(cmd.Env, "DISPOSE_DURING="+stage)
	}
	if slow, _ := scenario["slowTurnEnd"].(bool); slow { //nolint:errcheck // absent means false
		cmd.Env = append(cmd.Env, "SLOW_TURN_END=1")
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node driver failed: %v\n%s", err, out)
	}

	var size int64 = -1
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		info, err := os.Stat(logPath)
		if err != nil {
			if os.IsNotExist(err) && size == -1 {
				size = 0
				continue
			}
			break
		}
		if info.Size() == size {
			break
		}
		size = info.Size()
	}
	f, err := os.Open(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var hooks []v2Hook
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
		hooks = append(hooks, v2Hook{name, payload})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return hooks
}

func hookStrings(hooks []v2Hook) []string {
	out := make([]string, len(hooks))
	for i, h := range hooks {
		out[i] = h.String()
	}
	return out
}

func v2Prompt(sessionID, text string) map[string]any {
	return map[string]any{"prompt": map[string]any{"sessionID": sessionID, "messageID": "msg_" + text, "delivery": "steer", "prompt": map[string]any{"text": text}}}
}

func v2PromptOnly(sessionID, text string) map[string]any {
	step := v2Prompt(sessionID, text)
	step["promptOnly"] = true
	return step
}

func v2Event(eventType string, data map[string]any) map[string]any {
	return map[string]any{"event": map[string]any{"type": eventType, "data": data}}
}

func v2Execution(sessionID, outcome string) map[string]any {
	return v2Event("session.execution."+outcome, map[string]any{"sessionID": sessionID})
}

func v2Inbox(action, text string) map[string]any {
	data := map[string]any{"sessionID": "ses_a", "inboxID": "msg_" + text}
	if action == "enqueued" {
		data["item"] = map[string]any{"type": "user", "delivery": "steer", "payload": map[string]any{"text": text}}
	}
	return v2Event("session.inbox."+action, data)
}

// v2Shutdown is location.shutdown for dir; "$CWD" is the plugin's own
// directory.
func v2Shutdown(dir string) map[string]any {
	return map[string]any{"event": map[string]any{"type": "location.shutdown", "data": map[string]any{}, "location": map[string]any{"directory": dir}}}
}

func v2SubagentBefore(callID string, background bool) map[string]any {
	return map[string]any{"before": map[string]any{"tool": "subagent", "sessionID": "ses_a", "id": callID,
		"input": map[string]any{"agent": "general", "description": "child work", "background": background}}}
}

func v2SubagentProgress(callID string) map[string]any {
	return v2Event("session.tool.progress", map[string]any{"sessionID": "ses_a", "id": callID,
		"metadata": map[string]any{"sessionID": "ses_child", "status": "running"}})
}

func v2SubagentAfter(callID, status string) map[string]any {
	return map[string]any{"after": map[string]any{"tool": "subagent", "sessionID": "ses_a", "id": callID, "status": "completed",
		"input":  map[string]any{"agent": "general", "description": "child work"},
		"result": map[string]any{"output": map[string]any{"sessionID": "ses_child", "status": status}}}}
}

// A turn: session-start and turn-start (with the prompt) before the
// execution runs, turn-end when it ends, session-end at shutdown, in that
// order even though turn-end and session-end run detached.
func TestPluginV2_TurnLifecycle(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "make it red"),
		{"context": map[string]any{"sessionID": "ses_a", "model": map[string]any{"id": "m1", "providerID": "p"}, "system": []any{}}},
		v2Execution("ses_a", "succeeded"),
		v2Shutdown("$CWD"),
		v2Prompt("ses_a", "after shutdown"),
	})
	// The shutdown ends the session; nothing ends it a second time at cleanup.
	want := []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a",
		"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
	if hooks[1].Payload["prompt"] != "make it red" {
		t.Errorf("turn-start prompt = %v", hooks[1].Payload["prompt"])
	}
	if hooks[2].Payload["model"] != "m1" {
		t.Errorf("turn-end model = %v, want the context hook's model", hooks[2].Payload["model"])
	}
}

// Entire's one-time session guidance can arrive before the first model
// call. An interruption must not discard it, but closing the session must.
func TestPluginV2_ContextOnlyOnceWithinSession(t *testing.T) {
	t.Parallel()
	system := func(want []map[string]string) map[string]any {
		return map[string]any{"context": map[string]any{"sessionID": "ses_a", "system": []any{}}, "wantSystem": want}
	}
	empty := []map[string]string{}
	injected := []map[string]string{{"type": "text", "text": "once"}}
	runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "with context"), v2Execution("ses_a", "interrupted"),
		v2Prompt("ses_a", "plain"), system(injected), system(empty),
		v2Execution("ses_a", "succeeded"),
		v2Prompt("ses_a", "with context"), v2Event("session.deleted", map[string]any{"sessionID": "ses_a"}),
		v2Prompt("ses_a", "plain"), system(empty),
	})
}

// Cleanup can interrupt a new execution while it waits for a previous turn-end
// or either start hook. Only turns already sent need a matching end.
func TestPluginV2_CleanupDuringStart(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"session-start", "turn-start", "turn-end"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			var steps []map[string]any
			if stage == "turn-end" {
				steps = append(steps, v2Prompt("ses_a", "previous"), v2Execution("ses_a", "succeeded"))
			}
			next := v2Prompt("ses_a", "next")
			next["disposeDuringPrompt"] = true
			hooks := runPluginV2(t, map[string]any{
				"parents":       parentsJSON(map[string]string{"ses_a": ""}),
				"steps":         append(steps, next),
				"disposeDuring": stage,
			})
			want := []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
			if stage == "session-start" {
				want = []string{"session-start:ses_a", "session-end:ses_a"}
			}
			if got := hookStrings(hooks); !slices.Equal(got, want) {
				t.Fatalf("hooks = %v, want %v", got, want)
			}
		})
	}
}

// Include Windows in the name so the Windows CI job exercises the real
// Git Bash and PowerShell combination. Cleanup launches both hooks before
// the first can finish, and the second must still receive its own stdin.
func TestPluginV2_DetachedHookOrderOnUnixAndWindows(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on PATH")
	}
	hooks := runPluginV2(t, map[string]any{
		"parents":     parentsJSON(map[string]string{"ses_a": ""}),
		"slowTurnEnd": true,
		"steps":       []map[string]any{v2Prompt("ses_a", "work")},
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// A prompt sent while the session's execution runs joins it: one turn.
func TestPluginV2_PromptDuringTurnJoinsIt(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "first"),
		v2PromptOnly("ses_a", "steer"), v2Inbox("enqueued", "steer"), v2Inbox("delivered", "steer"),
		v2Execution("ses_a", "succeeded"),
		v2Prompt("ses_a", "next"),
		v2Execution("ses_a", "failed"),
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// A bad attachment fails after the prompt hook. No admission or execution
// follows. It must neither claim the next turn nor stall one in progress.
func TestPluginV2_RejectedPrompt(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"first", "active"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			steps := []map[string]any{v2PromptOnly("ses_a", "rejected"), v2Prompt("ses_a", "accepted")}
			if phase == "active" {
				steps = []map[string]any{v2Prompt("ses_a", "accepted"), v2PromptOnly("ses_a", "rejected"),
					{"missingAdmission": "ses_a"}}
			}
			// A session with only rejected input has no lifecycle at cleanup.
			steps = append(steps, v2PromptOnly("ses_b", "never ran"))
			hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_b": ""}, steps)
			want := []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
			if got := hookStrings(hooks); !slices.Equal(got, want) || hooks[1].Payload["prompt"] != "accepted" {
				t.Fatalf("hooks = %v, want one turn with the accepted prompt", got)
			}
		})
	}
}

// The prompt hook runs before admission. The subscriber can still be waiting
// for the previous execution's terminal event when the hook runs.
func TestPluginV2_PromptOvertakesExecutionEnd(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "first"),
		v2PromptOnly("ses_a", "second"), v2Execution("ses_a", "succeeded"),
		v2Inbox("enqueued", "second"), v2Execution("ses_a", "started"),
		v2Inbox("delivered", "second"),
		// Neither input consumed by this execution nor cancelled input
		// should become the prompt of a later background-result execution.
		v2PromptOnly("ses_a", "steer"), v2Inbox("enqueued", "steer"), v2Inbox("delivered", "steer"),
		v2PromptOnly("ses_a", "cancel"), v2Inbox("enqueued", "cancel"), v2Inbox("cancelled", "cancel"),
		v2Execution("ses_a", "succeeded"), v2Execution("ses_a", "started"), v2Execution("ses_a", "succeeded"),
	})
	var prompts []any
	for _, h := range hooks {
		if h.Name == "turn-start" {
			prompts = append(prompts, h.Payload["prompt"])
		}
	}
	if !slices.Equal(prompts, []any{"first", "second", ""}) {
		t.Fatalf("turn-start prompts = %q, want first, second and an empty wake-up", prompts)
	}
}

// A prompt can overtake the old end, then its first context hook can
// overtake both inbox admission and execution start on the event stream.
func TestPluginV2_ContextOvertakesPromptAdmission(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"end before context", "end after context"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			end := v2Execution("ses_a", "succeeded")
			context := map[string]any{"contextNoWait": map[string]any{"sessionID": "ses_a", "system": []any{}}}
			first, second := end, context
			if order == "end after context" {
				first, second = context, end
			}
			hooks := runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
				v2Prompt("ses_a", "first"),
				v2PromptOnly("ses_a", "with context"), first, second,
				v2Inbox("enqueued", "with context"), v2Execution("ses_a", "started"),
				v2Inbox("delivered", "with context"),
				{"wantPendingContext": []map[string]string{{"type": "text", "text": "once"}}},
				v2Execution("ses_a", "succeeded"),
			})
			if len(hooks) != 6 || hooks[3].Payload["prompt"] != "with context" {
				t.Fatalf("expected a single second turn with the accepted prompt, got %+v", hooks)
			}
		})
	}
}

// A second awaited hook must not mistake an unconfirmed prompt for a
// promptless execution after the active-turn grace period expires.
func TestPluginV2_ToolOvertakesDelayedAdmission(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "first"), v2PromptOnly("ses_a", "with context"),
		{"contextNoWait": map[string]any{"sessionID": "ses_a", "system": []any{}}},
		v2Execution("ses_a", "succeeded"),
		{"delayedTool": map[string]any{"sessionID": "ses_a", "tool": "shell", "id": "commit"}},
		v2Inbox("enqueued", "with context"), v2Execution("ses_a", "started"),
		v2Inbox("delivered", "with context"),
		{"wantPendingTool": []string{"session-start", "turn-start", "turn-end", "turn-start"},
			"wantPendingContext": []map[string]string{{"type": "text", "text": "once"}}},
		v2Execution("ses_a", "succeeded"),
	})
	if len(hooks) != 6 || hooks[3].Payload["prompt"] != "with context" {
		t.Fatalf("expected one second turn with the admitted text, got %v", hookStrings(hooks))
	}
}

// If the prompt was never admitted, deletion must release a waiting hook
// without starting a new turn or leaking session guidance.
func TestPluginV2_DeleteDuringPromptAdmission(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "first"), v2PromptOnly("ses_a", "unconfirmed"), v2Execution("ses_a", "succeeded"),
		{"contextNoWait": map[string]any{"sessionID": "ses_a", "system": []any{}}},
		v2Event("session.deleted", map[string]any{"sessionID": "ses_a"}),
		{"wantPendingContext": []any{}},
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// Events reach every repository's plugin in the shared service; a session this
// instance never saw in its prompt hook is someone else's.
func TestPluginV2_IgnoresOtherSessions(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_other": ""}, []map[string]any{
		v2Event("session.execution.started", map[string]any{"sessionID": "ses_other"}),
		v2Execution("ses_other", "succeeded"),
		v2Event("session.compaction.ended", map[string]any{"sessionID": "ses_other"}),
		v2Shutdown("/elsewhere"),
	})
	if len(hooks) != 0 {
		t.Fatalf("hooks fired for a session this instance does not own: %v", hookStrings(hooks))
	}
}

// A subagent's child session never gets lifecycle hooks of its own; the call
// is reported on the parent as one subagent-start and one subagent-stop.
func TestPluginV2_ForegroundSubagent(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "delegate"),
		v2SubagentBefore("call_1", false),
		v2Prompt("ses_child", "You are a subagent"),
		v2SubagentProgress("call_1"),
		v2SubagentProgress("call_1"),
		v2Event("session.execution.started", map[string]any{"sessionID": "ses_child"}),
		v2Execution("ses_child", "succeeded"),
		v2SubagentAfter("call_1", "completed"),
		v2Execution("ses_a", "succeeded"),
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call_1", "subagent-stop:ses_a:call_1", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
	start := hooks[2].Payload
	if start["subagent_id"] != "ses_child" || start["subagent_type"] != "general" || start["task_description"] != "child work" {
		t.Errorf("subagent-start payload = %v", start)
	}
	if started, ok := start["started_at"].(float64); !ok || started <= 0 {
		t.Errorf("started_at = %v, want the before hook's clock", start["started_at"])
	}
}

// An interrupt may skip execute.after. OpenCode still publishes a tool
// failure on the calling session. An after hook or repeated failure for that
// call cannot stop it twice.
func TestPluginV2_InterruptedForegroundSubagent(t *testing.T) {
	t.Parallel()
	failed := v2Event("session.tool.failed", map[string]any{"sessionID": "ses_a", "id": "call",
		"error": map[string]any{"type": "aborted"}})
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "delegate"), v2SubagentBefore("call", false), v2SubagentProgress("call"),
		v2Execution("ses_child", "interrupted"), failed, failed,
		v2Execution("ses_a", "interrupted"),
		v2Prompt("ses_a", "again"), v2SubagentBefore("call", false), v2SubagentProgress("call"),
		{"after": map[string]any{"tool": "subagent", "sessionID": "ses_a", "id": "call", "status": "error"}},
		failed, v2Execution("ses_a", "failed"),
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call",
		"subagent-stop:ses_a:call", "turn-end:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call",
		"subagent-stop:ses_a:call", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// Standalone cleanup can start while the stop is being sent, or before the
// failure event has made it past a slow subagent-start.
func TestPluginV2_ShutdownDuringForegroundStop(t *testing.T) {
	t.Parallel()
	failed := v2Event("session.tool.failed", map[string]any{"sessionID": "ses_a", "id": "call"})
	failed["progressNoWait"] = true
	for _, tc := range []struct {
		name       string
		last       map[string]any
		delayStart int
	}{
		{"after", map[string]any{"noWait": true, "after": v2SubagentAfter("call", "completed")["after"]}, 0},
		{"failed", failed, 0},
		{"queued failure", failed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hooks := runPluginV2(t, map[string]any{
				"disposeDuring": "subagent-stop", "subagentStartSeconds": tc.delayStart,
				"parents": parentsJSON(map[string]string{"ses_a": "", "ses_child": "ses_a"}),
				"steps": []map[string]any{
					v2Prompt("ses_a", "launch"), v2SubagentBefore("call", false), v2SubagentProgress("call"), tc.last,
				},
			})
			want := []string{"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call",
				"subagent-stop:ses_a:call", "turn-end:ses_a", "session-end:ses_a"}
			if got := hookStrings(hooks); !slices.Equal(got, want) {
				t.Fatalf("hooks = %v, want %v", got, want)
			}
		})
	}
}

// Some providers reuse a call ID. Delayed progress and failure for the
// preceding assistant message must leave the new call alone.
func TestPluginV2_ReusedIDIgnoresOldToolEvents(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": ""}, []map[string]any{
		v2Prompt("ses_a", "delegate"),
		{"before": map[string]any{"tool": "subagent", "sessionID": "ses_a", "id": "call", "messageID": "new"}},
		v2Event("session.tool.progress", map[string]any{"sessionID": "ses_a", "id": "call", "assistantMessageID": "old",
			"metadata": map[string]any{"sessionID": "old_child", "status": "running"}}),
		v2Event("session.tool.failed", map[string]any{"sessionID": "ses_a", "id": "call", "assistantMessageID": "old"}),
		v2SubagentProgress("call"),
		v2Event("session.tool.failed", map[string]any{"sessionID": "ses_a", "id": "call", "assistantMessageID": "new"}),
		v2Execution("ses_a", "failed"),
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call",
		"subagent-stop:ses_a:call", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
	if hooks[2].Payload["subagent_id"] != "ses_child" || hooks[3].Payload["subagent_id"] != "ses_child" {
		t.Fatalf("wrong subagent: %v", hooks)
	}
}

// A background call returns at launch, before its first progress update; the
// stop is held until the child's execution ends, and the result's delivery to
// the parent is a turn with no prompt.
func TestPluginV2_BackgroundSubagent(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "launch"),
		v2SubagentBefore("call_bg", true),
		v2Prompt("ses_child", "You are a subagent"),
		v2SubagentAfter("call_bg", "running"),
		v2SubagentProgress("call_bg"),
		v2Event("session.execution.started", map[string]any{"sessionID": "ses_child"}),
		v2Execution("ses_a", "succeeded"),
		v2Execution("ses_child", "succeeded"),
		v2Event("session.execution.started", map[string]any{"sessionID": "ses_a"}),
		v2Execution("ses_a", "succeeded"),
	})
	want := []string{
		"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call_bg", "turn-end:ses_a",
		"subagent-stop:ses_a:call_bg", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a",
	}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
	if hooks[5].Payload["prompt"] != "" {
		t.Errorf("wake-up turn-start prompt = %v, want none", hooks[5].Payload["prompt"])
	}
}

// A result can wake a session without a prompt. Its first model or tool
// call must wait for the turn, even with a detached turn-end still running.
func TestPluginV2_AwaitBackgroundStart(t *testing.T) {
	t.Parallel()
	context := map[string]any{"context": map[string]any{"sessionID": "ses_a", "system": []any{}},
		"wantSystem": []map[string]string{{"type": "text", "text": "once"}}}
	tool := map[string]any{"before": map[string]any{"sessionID": "ses_a", "tool": "shell", "id": "commit"}}
	started := v2Execution("ses_a", "started")
	started["progressNoWait"] = true
	check := map[string]any{"wantHookNames": []string{"session-start", "turn-start", "turn-end", "turn-start"}}
	for _, tc := range []struct {
		name  string
		steps []map[string]any
	}{
		{"context", []map[string]any{started, context, check}},
		{"tool", []map[string]any{started, tool, check}},
		{"context before event", []map[string]any{context, check, started}},
		{"tool before event", []map[string]any{tool, check, started}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := []map[string]any{v2Prompt("ses_a", "first"), v2Execution("ses_a", "succeeded")}
			steps = append(steps, tc.steps...)
			hooks := runPluginV2(t, map[string]any{
				"parents": parentsJSON(map[string]string{"ses_a": ""}), "slowTurnEnd": true,
				"steps": append(steps, v2Execution("ses_a", "succeeded")),
			})
			if len(hooks) != 6 || hooks[3].Payload["prompt"] != "" {
				t.Fatalf("expected exactly one promptless wake-up, got %v", hookStrings(hooks))
			}
		})
	}
}

// A nested launcher can be interrupted after a background launch but
// before the grandchild runs. No execution end need follow for it.
func TestPluginV2_InterruptedChildReleasesGrandchild(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"root": "", "ses_a": "root", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("root", "delegate"), v2Prompt("ses_a", "launch"), v2Execution("ses_a", "started"),
		v2SubagentBefore("nested", true), v2SubagentAfter("nested", "running"),
		v2Execution("ses_a", "interrupted"), v2Execution("root", "succeeded"),
		v2Prompt("root", "again"),
	})
	want := []string{"session-start:root", "turn-start:root", "subagent-start:root:nested", "subagent-stop:root:nested",
		"turn-end:root", "turn-start:root", "turn-end:root", "session-end:root"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// Interrupting the launcher ends a busy background child's held call when
// the child's execution ends, even if it ends successfully.
func TestPluginV2_InterruptedLauncherDrainsBackgroundCalls(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "launch"),
		v2SubagentBefore("call_1", true),
		v2Prompt("ses_child", "You are a subagent"),
		v2SubagentAfter("call_1", "running"),
		v2SubagentBefore("call_2", true),
		v2SubagentAfter("call_2", "running"),
		v2Event("session.execution.started", map[string]any{"sessionID": "ses_child"}),
		v2Execution("ses_a", "interrupted"),
		v2Execution("ses_child", "succeeded"),
	})
	var stops []string
	for _, h := range hooks {
		if h.Name == "subagent-stop" {
			stops = append(stops, h.String())
		}
	}
	slices.Sort(stops)
	if want := []string{"subagent-stop:ses_a:call_1", "subagent-stop:ses_a:call_2"}; !slices.Equal(stops, want) {
		t.Fatalf("stops = %v, want both held calls ended", stops)
	}
}

// OpenCode 1 calls setup with a reduced context; the OpenCode 2 entry point
// must leave it to the OpenCode 1 plugin.
func TestPluginV2_SetupIgnoresOpenCode1Context(t *testing.T) {
	t.Parallel()
	if hooks := runPluginV2(t, map[string]any{"parents": map[string]any{}, "steps": []any{}, "reduced": true}); len(hooks) != 0 {
		t.Fatalf("hooks = %v", hookStrings(hooks))
	}
}

// A background child can finish before its launch result reaches the plugin;
// its held stop must still fire, after its start.
func TestPluginV2_BackgroundChildEndsBeforeLaunchResult(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "launch"),
		v2SubagentBefore("call_bg", true),
		v2Prompt("ses_child", "You are a subagent"),
		v2Event("session.execution.started", map[string]any{"sessionID": "ses_child"}),
		v2Execution("ses_child", "succeeded"),
		v2SubagentAfter("call_bg", "running"),
		v2Execution("ses_a", "succeeded"),
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call_bg", "subagent-stop:ses_a:call_bg", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// A foreground call whose child finishes at once: the stop arrives while the
// start hook still runs, and must land after it. A late progress update does
// not announce the call again.
func TestPluginV2_FastForegroundSubagentStartsBeforeItStops(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "delegate"),
		v2SubagentBefore("call_1", false),
		v2Prompt("ses_child", "You are a subagent"),
		{"progressNoWait": true, "event": v2SubagentProgress("call_1")["event"]},
		v2SubagentAfter("call_1", "completed"),
		v2SubagentProgress("call_1"),
		v2Execution("ses_a", "succeeded"),
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call_1", "subagent-stop:ses_a:call_1", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// The next prompt arrives while the interrupted execution's end is queued
// behind a subagent start that outlasts the standalone cleanup budget.
func TestPluginV2_PromptWaitsForQueuedTurnEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		delay  int
		expire bool
	}{
		{"past cleanup budget", 3, false},
		{"past prompt deadline", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkV2QueuedPrompt(t, tc.delay, tc.expire)
		})
	}
}

func checkV2QueuedPrompt(t *testing.T, delay int, expire bool) {
	t.Helper()
	failed := v2Event("session.tool.failed", map[string]any{"sessionID": "ses_a", "id": "call"})
	next := v2Prompt("ses_a", "next prompt")
	next["expirePromptWait"] = expire
	hooks := runPluginV2(t, map[string]any{
		"subagentStartSeconds": delay,
		"parents":              parentsJSON(map[string]string{"ses_a": "", "ses_child": "ses_a"}),
		"steps": []map[string]any{
			v2Prompt("ses_a", "delegate"), v2SubagentBefore("call", false),
			{"progressNoWait": true, "event": v2SubagentProgress("call")["event"]},
			{"progressNoWait": true, "event": failed["event"]},
			{"progressNoWait": true, "event": v2Execution("ses_a", "interrupted")["event"]},
			next,
			// This prompt joins the new turn and waits for the queue to drain.
			v2PromptOnly("ses_a", "additional context"), v2Execution("ses_a", "succeeded"),
		},
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "subagent-start:ses_a:call",
		"subagent-stop:ses_a:call", "turn-end:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
	if prompt := hooks[5].Payload["prompt"]; prompt != "next prompt" {
		t.Fatalf("turn-start prompt = %q, want next prompt", prompt)
	}
}

// One session's slow hook must not hold up another session's events: B's
// turn end has to be handled before B's next prompt, or that prompt would
// find B's turn still active and skip its turn-start.
func TestPluginV2_SlowHookDoesNotBlockOtherSessions(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2(t, map[string]any{
		"subagentStartSeconds": 1,
		"parents":              parentsJSON(map[string]string{"ses_a": "", "ses_b": "", "ses_child": "ses_a"}),
		"steps": []map[string]any{
			v2Prompt("ses_a", "delegate"),
			v2Prompt("ses_b", "first"),
			v2SubagentBefore("call_1", false),
			v2Prompt("ses_child", "You are a subagent"),
			{"progressNoWait": true, "event": v2SubagentProgress("call_1")["event"]},
			{"progressNoWait": true, "event": v2Execution("ses_b", "succeeded")["event"]},
			v2Prompt("ses_b", "second"),
		},
	})
	var b []string
	for _, h := range hooks {
		if h.Payload["session_id"] == "ses_b" {
			b = append(b, h.Name)
		}
	}
	want := []string{"session-start", "turn-start", "turn-end", "turn-start"}
	if !slices.Equal(b[:min(len(b), len(want))], want) {
		t.Fatalf("ses_b hooks = %v, want %v first", b, want)
	}
}

// A held stop released while its call's subagent-start is still running
// lands before session-end at shutdown.
func TestPluginV2_ShutdownWaitsForHeldStopsBehindTheirStart(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2(t, map[string]any{
		"subagentStartSeconds": 1,
		"parents":              parentsJSON(map[string]string{"ses_a": "", "ses_child": "ses_a"}),
		"steps": []map[string]any{
			v2Prompt("ses_a", "launch"),
			v2SubagentBefore("call_bg", true),
			v2Prompt("ses_child", "You are a subagent"),
			{"noWait": true, "after": v2SubagentAfter("call_bg", "running")["after"]},
			v2Event("session.execution.started", map[string]any{"sessionID": "ses_child"}),
			v2Execution("ses_child", "succeeded"),
			v2Execution("ses_a", "succeeded"),
			v2Shutdown("$CWD"),
		},
	})
	got := hookStrings(hooks)
	stop, end := slices.Index(got, "subagent-stop:ses_a:call_bg"), slices.Index(got, "session-end:ses_a")
	if stop < 0 || end < 0 || stop > end {
		t.Fatalf("hooks = %v; want the held subagent-stop before session-end", got)
	}
}

// Deletion can arrive during execute.after, while the background call's
// subagent-start is still running. Its stop must land before session-end
// even when that start takes longer than the standalone cleanup budget.
func TestPluginV2_DeletionWaitsForHeldStopOnUnixAndWindows(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on PATH")
	}
	hooks := runPluginV2(t, map[string]any{
		"subagentStartSeconds": 3,
		"parents":              parentsJSON(map[string]string{"ses_a": "", "ses_child": "ses_a"}),
		"steps": []map[string]any{
			v2Prompt("ses_a", "launch"), v2SubagentBefore("call_bg", true),
			{"noWait": true, "after": v2SubagentAfter("call_bg", "running")["after"]},
			v2Event("session.deleted", map[string]any{"sessionID": "ses_a"}),
			{"waitForSessionEnd": true},
		},
	})
	got := hookStrings(hooks)
	start := slices.Index(got, "subagent-start:ses_a:call_bg")
	stop := slices.Index(got, "subagent-stop:ses_a:call_bg")
	end := slices.Index(got, "session-end:ses_a")
	if len(got) != 6 || start < 0 || stop <= start || end <= stop {
		t.Fatalf("hooks = %v; want one background start and stop before session-end", got)
	}
}

// A background child whose end arrives before the plugin tracked it leaves
// its call held; ending the session releases it before session-end.
func TestPluginV2_SessionEndReleasesUntrackedChildsCall(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"ses_a": "", "ses_child": "ses_a"}, []map[string]any{
		v2Prompt("ses_a", "launch"),
		v2SubagentBefore("call_bg", true),
		v2Execution("ses_child", "succeeded"), // not tracked yet: dropped
		v2SubagentAfter("call_bg", "running"),
		v2Execution("ses_a", "succeeded"),
		v2Shutdown("$CWD"),
	})
	got := hookStrings(hooks)
	stop, end := slices.Index(got, "subagent-stop:ses_a:call_bg"), slices.Index(got, "session-end:ses_a")
	if stop < 0 || end < 0 || stop > end {
		t.Fatalf("hooks = %v; want the held call stopped before session-end", got)
	}
}

// Session deletion runs on the event queue. Cleanup must include the hook it
// started even after the session leaves the set of sessions still to end.
func TestPluginV2_DeletedSessionCompletesBeforeCleanup(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2(t, map[string]any{
		"parents":       parentsJSON(map[string]string{"ses_a": ""}),
		"checkDeletion": true,
		"steps": []map[string]any{
			v2Prompt("ses_a", "first"),
			{"progressNoWait": true, "event": v2Event("session.deleted", map[string]any{"sessionID": "ses_a"})["event"]},
		},
	})
	want := []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}

// A child can be classified before its parent's prompt hook runs. Resolve
// the top-level owner using all the parent links learned by the tool call.
func TestPluginV2_NestedChildArrivesBeforeParent(t *testing.T) {
	t.Parallel()
	hooks := runPluginV2Scenario(t, map[string]string{"root": "", "parent": "root", "ses_a": "parent"}, []map[string]any{
		v2Prompt("root", "delegate"),
		v2Prompt("ses_a", "nested"),
		v2Prompt("parent", "child"),
		v2SubagentBefore("task", false),
		v2SubagentProgress("task"),
		v2SubagentAfter("task", "completed"),
	})
	want := []string{"session-start:root", "turn-start:root", "subagent-start:root:task", "subagent-stop:root:task", "turn-end:root", "session-end:root"}
	if got := hookStrings(hooks); !slices.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
}
